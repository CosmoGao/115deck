package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVaultEncryptDecryptAndTamperDetection(t *testing.T) {
	key := make([]byte, KeySize)
	for i := range key {
		key[i] = byte(i + 1)
	}

	vault, err := NewVault(key)
	if err != nil {
		t.Fatalf("NewVault failed: %v", err)
	}

	secret := []byte(`{"access_token":"sample-tok","refresh_token":"sample-ref"}`)
	c1, err := vault.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #1 failed: %v", err)
	}
	c2, err := vault.Encrypt(secret)
	if err != nil {
		t.Fatalf("Encrypt #2 failed: %v", err)
	}
	if !strings.HasPrefix(c1, CiphertextPrefix) {
		t.Fatalf("expected prefix %q, got %q", CiphertextPrefix, c1)
	}
	if c1 == c2 {
		t.Fatalf("expected random nonce to produce distinct ciphertexts")
	}

	plain, err := vault.Decrypt(c1)
	if err != nil {
		t.Fatalf("Decrypt failed: %v", err)
	}
	if !bytes.Equal(plain, secret) {
		t.Fatalf("decrypted plaintext mismatch: got %q", string(plain))
	}

	// 篡改密文字节必须导致认证失败。
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(c1, CiphertextPrefix))
	if err != nil {
		t.Fatalf("decode ciphertext failed: %v", err)
	}
	raw[len(raw)-1] ^= 0xFF
	tampered := CiphertextPrefix + base64.StdEncoding.EncodeToString(raw)
	if _, err := vault.Decrypt(tampered); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed on tampered ciphertext, got: %v", err)
	}

	// 错误版本前缀必须报错。
	if _, err := vault.Decrypt("v2:" + strings.TrimPrefix(c1, CiphertextPrefix)); !errors.Is(err, ErrInvalidCiphertext) {
		t.Fatalf("expected ErrInvalidCiphertext on wrong prefix, got: %v", err)
	}

	// 错误密钥必须无法解密。
	wrongKey := make([]byte, KeySize)
	wrongVault, _ := NewVault(wrongKey)
	if _, err := wrongVault.Decrypt(c1); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("expected ErrDecryptFailed with wrong key, got: %v", err)
	}
}

func TestLoadOrGenerateMasterKey(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, ".master.key")

	// 自动生成并校验 0600 权限。
	k1, err := LoadOrGenerateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("auto-generate master key failed: %v", err)
	}
	if len(k1) != KeySize {
		t.Fatalf("expected %d bytes, got %d", KeySize, len(k1))
	}

	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat .master.key failed: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected .master.key permission 0600, got %04o", perm)
	}

	// 再次加载应返回同一个密钥。
	k2, err := LoadOrGenerateMasterKey("", keyPath)
	if err != nil {
		t.Fatalf("reload master key failed: %v", err)
	}
	if !bytes.Equal(k1, k2) {
		t.Fatalf("reloaded master key does not match generated key")
	}

	// 通过 hex / base64 环境变量提供密钥时应直接解析而不覆盖文件。
	hexKey := hex.EncodeToString(k1)
	kHex, err := LoadOrGenerateMasterKey(hexKey, filepath.Join(dir, "unused.key"))
	if err != nil || !bytes.Equal(kHex, k1) {
		t.Fatalf("hex env key parse failed: err=%v", err)
	}
	b64Key := base64.StdEncoding.EncodeToString(k1)
	kB64, err := LoadOrGenerateMasterKey(b64Key, filepath.Join(dir, "unused.key"))
	if err != nil || !bytes.Equal(kB64, k1) {
		t.Fatalf("base64 env key parse failed: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unused.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unused key file not to be created when env key provided")
	}

	// 非法长度密钥应返回错误。
	if _, err := ParseKey("short-key"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("expected ErrInvalidKey for invalid input, got: %v", err)
	}

	// JSON 加解密往返测试。
	vault, err := NewVault(k1)
	if err != nil {
		t.Fatalf("NewVault failed: %v", err)
	}
	type cred struct {
		UID  string `json:"uid"`
		Ver  int    `json:"ver"`
	}
	enc, err := vault.EncryptJSON(cred{UID: "u-1", Ver: 3})
	if err != nil {
		t.Fatalf("EncryptJSON failed: %v", err)
	}
	var out cred
	if err := vault.DecryptJSON(enc, &out); err != nil {
		t.Fatalf("DecryptJSON failed: %v", err)
	}
	if out.UID != "u-1" || out.Ver != 3 {
		t.Fatalf("unexpected decrypted struct: %+v", out)
	}
}
