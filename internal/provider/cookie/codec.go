package cookie

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"filippo.io/nistec"
)

const (
	maxDecompressedResponseBytes = 16 * 1024 * 1024
	lz4MaxChunkBytes             = 8192
)

var (
	// 115 uplb v4.0 服务端公开的 NIST P-224 非压缩公钥（公开协议常量，非用户凭据）。
	uplbServerPubKey = []byte{
		0x04, 0x57, 0xa2, 0x92, 0x57, 0xcd, 0x23, 0x20,
		0xe5, 0xd6, 0xd1, 0x43, 0x32, 0x2f, 0xa4, 0xbb,
		0x8a, 0x3c, 0xf9, 0xd3, 0xcc, 0x62, 0x3e, 0xf5,
		0xed, 0xac, 0x62, 0xb7, 0x67, 0x8a, 0x89, 0xc9,
		0x1a, 0x83, 0xba, 0x80, 0x0d, 0x61, 0x29, 0xf5,
		0x22, 0xd0, 0x34, 0xc8, 0x95, 0xdd, 0x24, 0x65,
		0x24, 0x3a, 0xdd, 0xc2, 0x50, 0x95, 0x3b, 0xee,
		0xba,
	}
	uplbCRCSalt = []byte("^j>WD3Kr?J2gLFjD4W2y@")

	errInvalidCipherPayload = errors.New("invalid encrypted 115 upload payload")
)

// TransportCipher 实现 115 uplb v4.0 上传初始化接口的 P-224 ECDH + AES-128-CBC + LZ4 传输编解码。
type TransportCipher struct {
	pubKeyEnvelope []byte // 30 字节：1 字节长度前缀 (29) + 29 字节压缩公钥
	aesKey         []byte // 16 字节
	aesIV          []byte // 16 字节
}

// NewTransportCipher 生成临时 P-224 密钥对并与 115 服务端公钥协商 AES-128-CBC 会话密钥。
func NewTransportCipher() (*TransportCipher, error) {
	curve := elliptic.P224()
	priv, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate p224 key: %w", err)
	}
	scalar := make([]byte, 28)
	priv.D.FillBytes(scalar)

	localPoint, err := nistec.NewP224Point().ScalarBaseMult(scalar)
	if err != nil {
		return nil, fmt.Errorf("derive p224 public point: %w", err)
	}
	compressedPub, err := compressP224Point(localPoint.Bytes())
	if err != nil {
		return nil, err
	}

	remotePoint, err := nistec.NewP224Point().SetBytes(uplbServerPubKey)
	if err != nil {
		return nil, fmt.Errorf("parse remote p224 key: %w", err)
	}
	sharedPoint, err := nistec.NewP224Point().ScalarMult(remotePoint, scalar)
	if err != nil {
		return nil, fmt.Errorf("p224 ecdh scalar mult: %w", err)
	}
	sharedX, err := sharedPoint.BytesX()
	if err != nil {
		return nil, fmt.Errorf("extract shared x coordinate: %w", err)
	}
	if len(sharedX) < 16 {
		return nil, errors.New("unexpected p224 shared secret length")
	}

	envelope := make([]byte, 1+len(compressedPub))
	envelope[0] = byte(len(compressedPub))
	copy(envelope[1:], compressedPub)

	key := make([]byte, 16)
	iv := make([]byte, 16)
	copy(key, sharedX[:16])
	copy(iv, sharedX[len(sharedX)-16:])

	return &TransportCipher{
		pubKeyEnvelope: envelope,
		aesKey:         key,
		aesIV:          iv,
	}, nil
}

func newTransportCipherWithParams(pubEnvelope, key, iv []byte) (*TransportCipher, error) {
	if len(pubEnvelope) != 30 || len(key) != 16 || len(iv) != 16 {
		return nil, errors.New("invalid transport cipher parameters")
	}
	return &TransportCipher{
		pubKeyEnvelope: append([]byte(nil), pubEnvelope...),
		aesKey:         append([]byte(nil), key...),
		aesIV:          append([]byte(nil), iv...),
	}, nil
}

// EncodeToken 生成 uplb/4.0/initupload.php 所需的 k_ec 查询参数。
func (c *TransportCipher) EncodeToken(timestamp int64) (string, error) {
	var buf [48]byte
	copy(buf[0:15], c.pubKeyEnvelope[0:15])
	buf[16] = 115
	binary.LittleEndian.PutUint32(buf[20:24], uint32(timestamp))
	copy(buf[24:39], c.pubKeyEnvelope[15:30])
	buf[40] = 1

	var masks [2]byte
	if _, err := rand.Read(masks[:]); err != nil {
		return "", fmt.Errorf("generate k_ec mask: %w", err)
	}
	for i := 0; i < 24; i++ {
		buf[i] ^= masks[0]
	}
	for i := 24; i < 44; i++ {
		buf[i] ^= masks[1]
	}

	h := crc32.NewIEEE()
	_, _ = h.Write(uplbCRCSalt)
	_, _ = h.Write(buf[:44])
	binary.LittleEndian.PutUint32(buf[44:48], h.Sum32())

	return base64.StdEncoding.EncodeToString(buf[:]), nil
}

// EncryptRequest 使用零填充 + AES-128-CBC 加密表单请求体（不修改输入切片）。
func (c *TransportCipher) EncryptRequest(plaintext []byte) ([]byte, error) {
	paddedLen := len(plaintext)
	if paddedLen == 0 {
		paddedLen = aes.BlockSize
	} else if rem := paddedLen % aes.BlockSize; rem != 0 {
		paddedLen += aes.BlockSize - rem
	}

	padded := make([]byte, paddedLen)
	copy(padded, plaintext)

	block, err := aes.NewCipher(c.aesKey)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	out := make([]byte, paddedLen)
	cipher.NewCBCEncrypter(block, c.aesIV).CryptBlocks(out, padded)
	return out, nil
}

// DecryptResponse 校验 CRC32 尾块，AES-128-CBC 解密并执行严格边界校验的 LZ4 分块解压。
// 全流程不修改调用方传入切片，且对任意畸形或截断输入均返回错误而非 panic。
func (c *TransportCipher) DecryptResponse(input []byte) ([]byte, error) {
	if len(input) < 12+aes.BlockSize {
		return nil, fmt.Errorf("%w: response too short (%d bytes)", errInvalidCipherPayload, len(input))
	}
	cryptoLen := len(input) - 12
	if cryptoLen%aes.BlockSize != 0 {
		return nil, fmt.Errorf("%w: ciphertext length %d is not aligned to AES block size", errInvalidCipherPayload, cryptoLen)
	}

	var tail [12]byte
	copy(tail[:], input[cryptoLen:])

	h := crc32.NewIEEE()
	_, _ = h.Write(uplbCRCSalt)
	_, _ = h.Write(tail[0:8])
	if h.Sum32() != binary.LittleEndian.Uint32(tail[8:12]) {
		return nil, fmt.Errorf("%w: crc32 checksum mismatch", errInvalidCipherPayload)
	}

	for i := 0; i < 4; i++ {
		tail[i] ^= tail[7]
	}
	outSize := binary.LittleEndian.Uint32(tail[0:4])
	if outSize == 0 {
		return []byte{}, nil
	}
	if outSize > maxDecompressedResponseBytes {
		return nil, fmt.Errorf("%w: declared output size %d exceeds limit", errInvalidCipherPayload, outSize)
	}

	block, err := aes.NewCipher(c.aesKey)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	decrypted := make([]byte, cryptoLen)
	cipher.NewCBCDecrypter(block, c.aesIV).CryptBlocks(decrypted, input[:cryptoLen])

	output := make([]byte, outSize)
	cursor := decrypted
	written := uint32(0)

	for written < outSize {
		if len(cursor) < 2 {
			return nil, fmt.Errorf("%w: truncated lz4 chunk length header", errInvalidCipherPayload)
		}
		srcLen := int(binary.LittleEndian.Uint16(cursor[0:2]))
		cursor = cursor[2:]
		if srcLen <= 0 || srcLen > len(cursor) {
			return nil, fmt.Errorf("%w: invalid lz4 chunk length %d (available %d)", errInvalidCipherPayload, srcLen, len(cursor))
		}

		chunkCap := outSize - written
		if chunkCap > lz4MaxChunkBytes {
			chunkCap = lz4MaxChunkBytes
		}
		n, err := decompressLZ4Block(cursor[:srcLen], output[written:written+chunkCap])
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errInvalidCipherPayload, err)
		}
		if uint32(n) != chunkCap {
			return nil, fmt.Errorf("%w: decompressed chunk size %d != expected %d", errInvalidCipherPayload, n, chunkCap)
		}
		cursor = cursor[srcLen:]
		written += uint32(n)
	}

	return output, nil
}

func compressP224Point(uncompressed []byte) ([]byte, error) {
	if len(uncompressed) != 57 || uncompressed[0] != 0x04 {
		return nil, errors.New("unexpected uncompressed p224 point format")
	}
	out := make([]byte, 29)
	if uncompressed[56]&1 == 1 {
		out[0] = 0x03
	} else {
		out[0] = 0x02
	}
	copy(out[1:], uncompressed[1:29])
	return out, nil
}

// decompressLZ4Block 按标准 LZ4 Raw Block 格式解压，所有游标与偏移均严格检查边界。
func decompressLZ4Block(src, dst []byte) (int, error) {
	si, di := 0, 0
	sLen, dLen := len(src), len(dst)

	for si < sLen {
		token := src[si]
		si++

		litLen := int(token >> 4)
		if litLen == 15 {
			for {
				if si >= sLen {
					return 0, errors.New("lz4 truncated literal length")
				}
				b := src[si]
				si++
				litLen += int(b)
				if litLen > dLen-di {
					return 0, errors.New("lz4 literal length exceeds destination")
				}
				if b != 255 {
					break
				}
			}
		}

		if litLen > sLen-si || litLen > dLen-di {
			return 0, errors.New("lz4 literal copy out of bounds")
		}
		copy(dst[di:di+litLen], src[si:si+litLen])
		si += litLen
		di += litLen

		if si >= sLen {
			break
		}

		if sLen-si < 2 {
			return 0, errors.New("lz4 truncated match offset")
		}
		offset := int(binary.LittleEndian.Uint16(src[si : si+2]))
		si += 2
		if offset == 0 || offset > di {
			return 0, errors.New("lz4 invalid match offset")
		}

		matchLen := int(token&0x0F) + 4
		if (token & 0x0F) == 15 {
			for {
				if si >= sLen {
					return 0, errors.New("lz4 truncated match length")
				}
				b := src[si]
				si++
				matchLen += int(b)
				if matchLen > dLen-di {
					return 0, errors.New("lz4 match length exceeds destination")
				}
				if b != 255 {
					break
				}
			}
		}

		if matchLen > dLen-di {
			return 0, errors.New("lz4 match copy exceeds destination")
		}
		// 逐字节复制以正确处理 offset < matchLen 的重叠拷贝语义。
		matchPos := di - offset
		for i := 0; i < matchLen; i++ {
			dst[di] = dst[matchPos+i]
			di++
		}
	}

	return di, nil
}
