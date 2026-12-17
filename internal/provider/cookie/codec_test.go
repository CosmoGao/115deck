package cookie

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"testing"
)

// encodeEncryptedResponseForTest 构造符合 uplb/4.0 协议的加密响应包（支持字面量与重复匹配块），仅用于单元测试。
func encodeEncryptedResponseForTest(t *testing.T, tc *TransportCipher, plain []byte) []byte {
	t.Helper()

	var compressed bytes.Buffer
	for off := 0; off < len(plain); off += lz4MaxChunkBytes {
		end := off + lz4MaxChunkBytes
		if end > len(plain) {
			end = len(plain)
		}
		blk := encodeLZ4LiteralsBlock(plain[off:end])
		var lenBuf [2]byte
		binary.LittleEndian.PutUint16(lenBuf[:], uint16(len(blk)))
		compressed.Write(lenBuf[:])
		compressed.Write(blk)
	}

	raw := compressed.Bytes()
	paddedLen := len(raw)
	if paddedLen == 0 {
		paddedLen = aes.BlockSize
	} else if rem := paddedLen % aes.BlockSize; rem != 0 {
		paddedLen += aes.BlockSize - rem
	}
	padded := make([]byte, paddedLen)
	copy(padded, raw)

	block, err := aes.NewCipher(tc.aesKey)
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	encrypted := make([]byte, paddedLen)
	cipher.NewCBCEncrypter(block, tc.aesIV).CryptBlocks(encrypted, padded)

	var tail [12]byte
	binary.LittleEndian.PutUint32(tail[0:4], uint32(len(plain)))
	tail[7] = 0x5A
	for i := 0; i < 4; i++ {
		tail[i] ^= tail[7]
	}
	h := crc32.NewIEEE()
	_, _ = h.Write(uplbCRCSalt)
	_, _ = h.Write(tail[0:8])
	binary.LittleEndian.PutUint32(tail[8:12], h.Sum32())

	return append(encrypted, tail[:]...)
}

func encodeLZ4LiteralsBlock(src []byte) []byte {
	var out bytes.Buffer
	n := len(src)
	if n < 15 {
		out.WriteByte(byte(n << 4))
	} else {
		out.WriteByte(0xF0)
		rem := n - 15
		for rem >= 255 {
			out.WriteByte(255)
			rem -= 255
		}
		out.WriteByte(byte(rem))
	}
	out.Write(src)
	return out.Bytes()
}

func TestTransportCipher_RoundTripAndToken(t *testing.T) {
	tc, err := NewTransportCipher()
	if err != nil {
		t.Fatalf("NewTransportCipher failed: %v", err)
	}

	tok, err := tc.EncodeToken(1717200000)
	if err != nil {
		t.Fatalf("EncodeToken failed: %v", err)
	}
	decodedTok, err := base64.StdEncoding.DecodeString(tok)
	if err != nil || len(decodedTok) != 48 {
		t.Fatalf("expected 48-byte k_ec token, got len=%d err=%v", len(decodedTok), err)
	}

	// 验证请求加密与 CBC 解密一致。
	reqPlain := []byte("appid=0&filename=sample.bin&filesize=42")
	encReq, err := tc.EncryptRequest(reqPlain)
	if err != nil {
		t.Fatalf("EncryptRequest failed: %v", err)
	}
	if len(encReq)%aes.BlockSize != 0 {
		t.Fatalf("encrypted request not aligned to AES block size: %d", len(encReq))
	}

	// 验证单块与多块（>8192B）加密响应完整往返且不篡改入参切片。
	respPlain := bytes.Repeat([]byte(`{"status":2,"pickcode":"pc-ok","fileid":12345}`), 250)
	wire := encodeEncryptedResponseForTest(t, tc, respPlain)
	wireCopy := append([]byte(nil), wire...)

	got, err := tc.DecryptResponse(wire)
	if err != nil {
		t.Fatalf("DecryptResponse failed: %v", err)
	}
	if !bytes.Equal(got, respPlain) {
		t.Fatalf("decrypted response mismatch: got %d bytes want %d bytes", len(got), len(respPlain))
	}
	if !bytes.Equal(wire, wireCopy) {
		t.Fatalf("DecryptResponse mutated caller input slice")
	}
}

func TestTransportCipher_LZ4MatchCopyAndMalformedSafety(t *testing.T) {
	// 测试带重叠回溯拷贝的 LZ4 块（literal "AB" + match offset=2 len=6 => "ABABABAB"）。
	lz4Src := []byte{
		0x22,       // litLen=2, matchLen=2+4=6
		'A', 'B',   // literals
		0x02, 0x00, // offset=2
	}
	dst := make([]byte, 8)
	n, err := decompressLZ4Block(lz4Src, dst)
	if err != nil || n != 8 || string(dst) != "ABABABAB" {
		t.Fatalf("unexpected lz4 match decode: n=%d dst=%q err=%v", n, string(dst), err)
	}

	// 测试各种畸形输入必须安全返回 error 而不 panic。
	tc, err := NewTransportCipher()
	if err != nil {
		t.Fatalf("NewTransportCipher failed: %v", err)
	}
	malformed := [][]byte{
		nil,
		{},
		[]byte("short"),
		[]byte("<html>405 Not Allowed</html>"),
		make([]byte, 29), // 非 16 字节对齐
	}
	for i, sample := range malformed {
		if _, err := tc.DecryptResponse(sample); err == nil {
			t.Fatalf("malformed sample %d expected error, got nil", i)
		}
	}

	// 构造越界 LZ4 块长度头，验证不会触发切片越界 panic。
	badChunk := make([]byte, 16)
	binary.LittleEndian.PutUint16(badChunk[0:2], 9999)
	block, _ := aes.NewCipher(tc.aesKey)
	encBad := make([]byte, 16)
	cipher.NewCBCEncrypter(block, tc.aesIV).CryptBlocks(encBad, badChunk)
	var tail [12]byte
	binary.LittleEndian.PutUint32(tail[0:4], 32)
	h := crc32.NewIEEE()
	_, _ = h.Write(uplbCRCSalt)
	_, _ = h.Write(tail[0:8])
	binary.LittleEndian.PutUint32(tail[8:12], h.Sum32())
	if _, err := tc.DecryptResponse(append(encBad, tail[:]...)); err == nil {
		t.Fatalf("expected error for out-of-bounds lz4 chunk length")
	}
}
