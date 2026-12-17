package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// KeySize 为 AES-256 所需的 32 字节密钥长度。
	KeySize = 32
	// CiphertextPrefix 标识密文格式版本，便于未来无痛轮换算法或密钥方案。
	CiphertextPrefix = "v1:"
)

var (
	ErrInvalidKey        = errors.New("master key must decode to exactly 32 bytes (hex or base64)")
	ErrInvalidCiphertext = errors.New("invalid ciphertext format")
	ErrDecryptFailed     = errors.New("ciphertext authentication failed")
)

// Vault 提供基于 AES-256-GCM 的凭据加解密能力。
type Vault struct {
	aead cipher.AEAD
}

// ParseKey 解析 32 字节主密钥（支持 64 位 hex 或标准/URL Base64）。
func ParseKey(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ErrInvalidKey
	}

	if len(trimmed) == KeySize*2 {
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) == KeySize {
			return b, nil
		}
	}

	decoders := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range decoders {
		if b, err := enc.DecodeString(trimmed); err == nil && len(b) == KeySize {
			return b, nil
		}
	}

	return nil, ErrInvalidKey
}

// LoadOrGenerateMasterKey 优先解析环境变量传入的密钥；若未提供，则读取或原子创建 0600 权限的密钥文件。
func LoadOrGenerateMasterKey(envKey, keyFilePath string) ([]byte, error) {
	if strings.TrimSpace(envKey) != "" {
		return ParseKey(envKey)
	}
	if strings.TrimSpace(keyFilePath) == "" {
		return nil, errors.New("master key file path must not be empty when DECK_MASTER_KEY is unset")
	}

	if data, err := os.ReadFile(keyFilePath); err == nil {
		key, parseErr := ParseKey(string(data))
		if parseErr != nil {
			return nil, fmt.Errorf("parse master key file %s: %w", keyFilePath, parseErr)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read master key file %s: %w", keyFilePath, err)
	}

	key := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		return nil, fmt.Errorf("generate random master key: %w", err)
	}
	encoded := []byte(hex.EncodeToString(key) + "\n")
	if err := AtomicWriteFile(keyFilePath, encoded, 0o600); err != nil {
		return nil, fmt.Errorf("write master key file %s: %w", keyFilePath, err)
	}
	return key, nil
}

// AtomicWriteFile 通过同目录临时文件 + fsync + Chmod + Rename 原子落盘文件。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create parent directory %s: %w", dir, err)
	}

	suffix := make([]byte, 8)
	if _, err := io.ReadFull(rand.Reader, suffix); err != nil {
		return fmt.Errorf("generate temp suffix: %w", err)
	}
	tmpPath := fmt.Sprintf("%s.%s.tmp", path, hex.EncodeToString(suffix))

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return fmt.Errorf("create temp file %s: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync temp file %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanup = false

	// 尽最大努力同步父目录元数据，增强断电一致性。
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// NewVault 使用 32 字节密钥构造 AES-256-GCM 加密库。
func NewVault(key []byte) (*Vault, error) {
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("create gcm aead: %w", err)
	}
	return &Vault{aead: aead}, nil
}

// Encrypt 使用随机 nonce 加密明文并输出带版本前缀的 Base64 密文。
func (v *Vault) Encrypt(plaintext []byte) (string, error) {
	if v == nil || v.aead == nil {
		return "", errors.New("vault is not initialized")
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("generate gcm nonce: %w", err)
	}
	sealed := v.aead.Seal(nonce, nonce, plaintext, []byte(CiphertextPrefix))
	return CiphertextPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt 验证版本前缀与 GCM 认证标签后还原明文。
func (v *Vault) Decrypt(encoded string) ([]byte, error) {
	if v == nil || v.aead == nil {
		return nil, errors.New("vault is not initialized")
	}
	if !strings.HasPrefix(encoded, CiphertextPrefix) {
		return nil, ErrInvalidCiphertext
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, CiphertextPrefix))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCiphertext, err)
	}
	nonceSize := v.aead.NonceSize()
	if len(raw) < nonceSize+v.aead.Overhead() {
		return nil, ErrInvalidCiphertext
	}
	nonce := raw[:nonceSize]
	ciphertext := raw[nonceSize:]
	plaintext, err := v.aead.Open(nil, nonce, ciphertext, []byte(CiphertextPrefix))
	if err != nil {
		return nil, ErrDecryptFailed
	}
	return plaintext, nil
}

// EncryptJSON 序列化对象并加密为密文字符串。
func (v *Vault) EncryptJSON(val any) (string, error) {
	data, err := json.Marshal(val)
	if err != nil {
		return "", fmt.Errorf("marshal json payload: %w", err)
	}
	return v.Encrypt(data)
}

// DecryptJSON 解密密文并反序列化至目标对象。
func (v *Vault) DecryptJSON(encoded string, dst any) error {
	data, err := v.Decrypt(encoded)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("unmarshal decrypted json: %w", err)
	}
	return nil
}
