package cookie

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"testing"
)

// decodeClientRequestForTest 使用测试 RSA 私钥还原 M115Cipher.Encode 产出的密文，仅用于单元测试。
func decodeClientRequestForTest(t *testing.T, priv *rsa.PrivateKey, encoded string) ([]byte, M115Key) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64 decode request: %v", err)
	}
	blockSize := priv.Size()
	if len(raw) == 0 || len(raw)%blockSize != 0 {
		t.Fatalf("unexpected request ciphertext length %d", len(raw))
	}
	var assembled bytes.Buffer
	for off := 0; off < len(raw); off += blockSize {
		part, err := rsa.DecryptPKCS1v15(rand.Reader, priv, raw[off:off+blockSize])
		if err != nil {
			t.Fatalf("rsa decrypt request block: %v", err)
		}
		assembled.Write(part)
	}
	plain := assembled.Bytes()
	if len(plain) < m115KeyLen {
		t.Fatalf("decrypted request too short: %d", len(plain))
	}
	var key M115Key
	copy(key[:], plain[:m115KeyLen])
	body := append([]byte(nil), plain[m115KeyLen:]...)
	applyM115XOR(body, m115ClientXORKey[:])
	reverseSlice(body)
	applyM115XOR(body, deriveM115XORKey(key[:], 4))
	return body, key
}

// encodeServerResponseForTest 模拟 115 服务端使用私钥对 M115 响应执行 XOR + PKCS#1 RSA 签名式加密，仅用于单元测试。
func encodeServerResponseForTest(t *testing.T, priv *rsa.PrivateKey, plain []byte, clientKey M115Key) string {
	t.Helper()
	serverSeed, err := GenerateM115Key()
	if err != nil {
		t.Fatalf("generate server seed: %v", err)
	}

	buf := make([]byte, m115KeyLen+len(plain))
	copy(buf[:m115KeyLen], serverSeed[:])
	copy(buf[m115KeyLen:], plain)

	body := buf[m115KeyLen:]
	applyM115XOR(body, deriveM115XORKey(clientKey[:], 4))
	reverseSlice(body)
	applyM115XOR(body, deriveM115XORKey(serverSeed[:], 12))

	blockSize := priv.Size()
	chunkCap := blockSize - m115PKCS1Overhead
	var out bytes.Buffer
	padded := make([]byte, blockSize)
	for off := 0; off < len(buf); off += chunkCap {
		end := off + chunkCap
		if end > len(buf) {
			end = len(buf)
		}
		chunk := buf[off:end]
		padLen := blockSize - len(chunk) - 3
		padded[0] = 0x00
		padded[1] = 0x01
		for i := 0; i < padLen; i++ {
			padded[2+i] = 0xFF
		}
		padded[2+padLen] = 0x00
		copy(padded[3+padLen:], chunk)

		m := new(big.Int).SetBytes(padded)
		c := new(big.Int).Exp(m, priv.D, priv.N)
		blk := make([]byte, blockSize)
		c.FillBytes(blk)
		out.Write(blk)
	}
	return base64.StdEncoding.EncodeToString(out.Bytes())
}

func TestM115Cipher_RoundTripSingleAndMultiBlock(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	cipher, err := NewM115Cipher(&priv.PublicKey)
	if err != nil {
		t.Fatalf("NewM115Cipher: %v", err)
	}
	key, err := GenerateM115Key()
	if err != nil {
		t.Fatalf("GenerateM115Key: %v", err)
	}

	// 1. 单块短请求编码与服务端还原，验证不修改调用方入参切片。
	reqPlain := []byte(`{"pickcode":"pc123456789"}`)
	reqCopy := append([]byte(nil), reqPlain...)
	encodedReq, err := cipher.Encode(reqPlain, key)
	if err != nil {
		t.Fatalf("Encode short request failed: %v", err)
	}
	if !bytes.Equal(reqPlain, reqCopy) {
		t.Fatalf("Encode mutated caller plaintext slice")
	}
	gotReq, gotKey := decodeClientRequestForTest(t, priv, encodedReq)
	if !bytes.Equal(gotReq, reqPlain) || gotKey != key {
		t.Fatalf("request round-trip mismatch: got=%q want=%q", string(gotReq), string(reqPlain))
	}

	// 2. 多块长响应（> 3 个 RSA 块，覆盖 len%4 != 0 边界）服务端加密与客户端还原。
	for _, respPlain := range [][]byte{
		[]byte(`{"1":{"url":{"url":"https://cdn.example.com/a.bin?t=1780000000"}}}`),
		bytes.Repeat([]byte(`{"file_name":"sample_video.mkv","file_size":1048576}`), 7),
		[]byte("123"), // len%4 == 3
		[]byte("1"),   // len%4 == 1
	} {
		encResp := encodeServerResponseForTest(t, priv, respPlain, key)
		decResp, err := cipher.Decode(encResp, key)
		if err != nil {
			t.Fatalf("Decode response (len=%d) failed: %v", len(respPlain), err)
		}
		if !bytes.Equal(decResp, respPlain) {
			t.Fatalf("response mismatch (len=%d): got %q want %q", len(respPlain), string(decResp), string(respPlain))
		}
	}
}

func TestM115Cipher_DefaultKeyAndMalformedSafety(t *testing.T) {
	defCipher, err := DefaultM115Cipher()
	if err != nil {
		t.Fatalf("DefaultM115Cipher: %v", err)
	}
	key, err := GenerateM115Key()
	if err != nil {
		t.Fatalf("GenerateM115Key: %v", err)
	}
	enc, err := defCipher.Encode([]byte(`{"pickcode":"pc-default"}`), key)
	if err != nil {
		t.Fatalf("default Encode failed: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil || len(raw) != 128 {
		t.Fatalf("expected 128-byte RSA block for short default payload, got len=%d err=%v", len(raw), err)
	}

	// 各类畸形、截断、非法 Base64 或非法填充密文必须安全返回错误且零 panic。
	badInputs := []string{
		"",
		"   ",
		"not-valid-base64!!!",
		base64.StdEncoding.EncodeToString([]byte("too-short")),
		base64.StdEncoding.EncodeToString(make([]byte, 127)),
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xFF}, 128)), // > N
		base64.StdEncoding.EncodeToString(make([]byte, 128)),               // decrypts to all-zero (invalid PKCS#1 header)
	}
	for i, bad := range badInputs {
		if _, err := defCipher.Decode(bad, key); err == nil {
			t.Fatalf("malformed sample %d expected error, got nil", i)
		}
	}
}
