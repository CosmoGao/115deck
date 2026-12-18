package cookie

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
)

const (
	m115KeyLen         = 16
	m115PKCS1Overhead  = 11
	maxM115CipherBytes = 16 * 1024 * 1024
)

var (
	// 115 M115 协议公开的 1024-bit RSA 服务端模数（公开协议常量，非用户密钥或私钥材料）。
	m115DefaultModulusHex = "8686980c0f5a24c4b9d43020cd2c22703ff3f450756529058b1cf88f09b86021" +
		"36477198a6e2683149659bd122c33592fdb5ad47944ad1ea4d36c6b172aad633" +
		"8c3bb6ac6227502d010993ac967d1aef00f0c8e038de2e4d3bc2ec368af2e9f1" +
		"0a6f1eda4f7262f136420c07c331b871bf139f74f3010e3c4fe57df3afb71683"
	m115DefaultExponent = 0x10001

	// 115 M115 协议 144 字节对称密钥派生查找表（公开协议常量）。
	m115XORSeedTable = [144]byte{
		0xf0, 0xe5, 0x69, 0xae, 0xbf, 0xdc, 0xbf, 0x8a,
		0x1a, 0x45, 0xe8, 0xbe, 0x7d, 0xa6, 0x73, 0xb8,
		0xde, 0x8f, 0xe7, 0xc4, 0x45, 0xda, 0x86, 0xc4,
		0x9b, 0x64, 0x8b, 0x14, 0x6a, 0xb4, 0xf1, 0xaa,
		0x38, 0x01, 0x35, 0x9e, 0x26, 0x69, 0x2c, 0x86,
		0x00, 0x6b, 0x4f, 0xa5, 0x36, 0x34, 0x62, 0xa6,
		0x2a, 0x96, 0x68, 0x18, 0xf2, 0x4a, 0xfd, 0xbd,
		0x6b, 0x97, 0x8f, 0x4d, 0x8f, 0x89, 0x13, 0xb7,
		0x6c, 0x8e, 0x93, 0xed, 0x0e, 0x0d, 0x48, 0x3e,
		0xd7, 0x2f, 0x88, 0xd8, 0xfe, 0xfe, 0x7e, 0x86,
		0x50, 0x95, 0x4f, 0xd1, 0xeb, 0x83, 0x26, 0x34,
		0xdb, 0x66, 0x7b, 0x9c, 0x7e, 0x9d, 0x7a, 0x81,
		0x32, 0xea, 0xb6, 0x33, 0xde, 0x3a, 0xa9, 0x59,
		0x34, 0x66, 0x3b, 0xaa, 0xba, 0x81, 0x60, 0x48,
		0xb9, 0xd5, 0x81, 0x9c, 0xf8, 0x6c, 0x84, 0x77,
		0xff, 0x54, 0x78, 0x26, 0x5f, 0xbe, 0xe8, 0x1e,
		0x36, 0x9f, 0x34, 0x80, 0x5c, 0x45, 0x2c, 0x9b,
		0x76, 0xd5, 0x1b, 0x8f, 0xcc, 0xc3, 0xb8, 0xf5,
	}

	// 115 M115 协议 12 字节客户端固定 XOR 混淆密钥（公开协议常量）。
	m115ClientXORKey = [12]byte{
		0x78, 0x06, 0xad, 0x4c, 0x33, 0x86, 0x5d, 0x18,
		0x4c, 0x01, 0x3f, 0x46,
	}

	errInvalidM115Payload = errors.New("invalid encrypted m115 payload")
)

// M115Key 表示单次 M115 请求使用的 16 字节随机会话密钥。
type M115Key [m115KeyLen]byte

// GenerateM115Key 使用密码学安全随机源生成 16 字节 M115 会话密钥。
func GenerateM115Key() (M115Key, error) {
	var key M115Key
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return M115Key{}, fmt.Errorf("generate m115 session key: %w", err)
	}
	return key, nil
}

// M115Cipher 基于 Go 标准库净室实现 proapi.115.com/app/chrome/downurl 所需的 M115 RSA/XOR 编解码。
type M115Cipher struct {
	pub       *rsa.PublicKey
	expBig    *big.Int
	blockSize int
}

// DefaultM115Cipher 使用 115 公开协议 RSA 公钥初始化默认 M115 编解码器。
func DefaultM115Cipher() (*M115Cipher, error) {
	mod, ok := new(big.Int).SetString(m115DefaultModulusHex, 16)
	if !ok {
		return nil, errors.New("failed to parse default m115 rsa modulus")
	}
	return NewM115Cipher(&rsa.PublicKey{
		N: mod,
		E: m115DefaultExponent,
	})
}

// NewM115Cipher 使用指定 RSA 公钥构造 M115 编解码器，便于单元测试注入确定性密钥对。
func NewM115Cipher(pub *rsa.PublicKey) (*M115Cipher, error) {
	if pub == nil || pub.N == nil || pub.E <= 1 {
		return nil, errors.New("invalid rsa public key for m115 cipher")
	}
	blockSize := pub.Size()
	if blockSize <= m115PKCS1Overhead+m115KeyLen {
		return nil, fmt.Errorf("rsa key size %d bytes too small for m115 cipher", blockSize)
	}
	return &M115Cipher{
		pub:       pub,
		expBig:    big.NewInt(int64(pub.E)),
		blockSize: blockSize,
	}, nil
}

// Encode 将请求明文与 16 字节会话密钥执行 M115 XOR 变换、PKCS#1 v1.5 RSA 分块加密并输出 Base64 字符串。
// 全流程不修改调用方传入的 plain 切片。
func (c *M115Cipher) Encode(plain []byte, key M115Key) (string, error) {
	buf := make([]byte, m115KeyLen+len(plain))
	copy(buf[:m115KeyLen], key[:])
	copy(buf[m115KeyLen:], plain)

	body := buf[m115KeyLen:]
	applyM115XOR(body, deriveM115XORKey(key[:], 4))
	reverseSlice(body)
	applyM115XOR(body, m115ClientXORKey[:])

	chunkCap := c.blockSize - m115PKCS1Overhead
	var out bytes.Buffer
	for offset := 0; offset < len(buf); offset += chunkCap {
		end := offset + chunkCap
		if end > len(buf) {
			end = len(buf)
		}
		encBlock, err := rsa.EncryptPKCS1v15(rand.Reader, c.pub, buf[offset:end])
		if err != nil {
			return "", fmt.Errorf("m115 rsa encrypt block: %w", err)
		}
		out.Write(encBlock)
	}

	return base64.StdEncoding.EncodeToString(out.Bytes()), nil
}

// Decode 对服务端返回的 Base64 M115 密文执行公钥模幂解块、边界安全 PKCS#1 去填充与双层 XOR 还原。
// 对任意畸形、截断或越界密文均安全返回错误，绝不 panic。
func (c *M115Cipher) Decode(encoded string, key M115Key) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty encoded payload", errInvalidM115Payload)
	}
	raw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: base64 decode: %v", errInvalidM115Payload, err)
	}
	if len(raw) == 0 || len(raw) > maxM115CipherBytes {
		return nil, fmt.Errorf("%w: invalid ciphertext length %d", errInvalidM115Payload, len(raw))
	}
	if len(raw)%c.blockSize != 0 {
		return nil, fmt.Errorf("%w: ciphertext length %d not aligned to %d-byte rsa block", errInvalidM115Payload, len(raw), c.blockSize)
	}

	var plainBuf bytes.Buffer
	padded := make([]byte, c.blockSize)
	for offset := 0; offset < len(raw); offset += c.blockSize {
		blkInt := new(big.Int).SetBytes(raw[offset : offset+c.blockSize])
		if blkInt.Cmp(c.pub.N) >= 0 {
			return nil, fmt.Errorf("%w: rsa block exceeds modulus", errInvalidM115Payload)
		}
		decInt := new(big.Int).Exp(blkInt, c.expBig, c.pub.N)
		clear(padded)
		decInt.FillBytes(padded)

		if padded[0] != 0x00 || (padded[1] != 0x01 && padded[1] != 0x02) {
			return nil, fmt.Errorf("%w: invalid pkcs1 block header", errInvalidM115Payload)
		}
		sep := bytes.IndexByte(padded[2:], 0x00)
		if sep < 0 {
			return nil, fmt.Errorf("%w: missing pkcs1 padding separator", errInvalidM115Payload)
		}
		plainBuf.Write(padded[2+sep+1:])
	}

	assembled := plainBuf.Bytes()
	if len(assembled) < m115KeyLen {
		return nil, fmt.Errorf("%w: decrypted payload shorter than %d-byte seed", errInvalidM115Payload, m115KeyLen)
	}

	serverSeed := assembled[:m115KeyLen]
	out := append([]byte(nil), assembled[m115KeyLen:]...)
	applyM115XOR(out, deriveM115XORKey(serverSeed, 12))
	reverseSlice(out)
	applyM115XOR(out, deriveM115XORKey(key[:], 4))
	return out, nil
}

func deriveM115XORKey(seed []byte, size int) []byte {
	key := make([]byte, size)
	for i := 0; i < size; i++ {
		v := byte((int(seed[i]) + int(m115XORSeedTable[size*i])) & 0xff)
		key[i] = v ^ m115XORSeedTable[size*(size-1-i)]
	}
	return key
}

func applyM115XOR(data, key []byte) {
	n := len(data)
	kLen := len(key)
	if n == 0 || kLen == 0 {
		return
	}
	head := n % 4
	for i := 0; i < head; i++ {
		data[i] ^= key[i%kLen]
	}
	for i := head; i < n; i++ {
		data[i] ^= key[(i-head)%kLen]
	}
}

func reverseSlice(data []byte) {
	for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
		data[i], data[j] = data[j], data[i]
	}
}
