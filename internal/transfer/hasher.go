package transfer

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

const (
	// hashReadBufferSize 使用 256 KiB 顺序读缓冲以降低 NAS 机械硬盘 I/O 抖动。
	hashReadBufferSize = 256 * 1024
	// rangeReadBufferSize 用于 sign_check 区间读取。
	rangeReadBufferSize = 64 * 1024
)

// HashFileSinglePass 以严格只读方式单遍顺序扫描本地文件，一次 I/O 同时输出：
//   - PreSHA1：前 128 KiB（不足 128 KiB 时为全文件）的大写十六进制 SHA-1；
//   - FullSHA1：全量文件的大写十六进制 SHA-1；
//   - Size：实际读取字节数。
//
// 本函数支持 0 字节文件、大文件与 ctx 取消中断，绝不对源文件执行任何写入操作。
func HashFileSinglePass(ctx context.Context, path string) (FileHashResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FileHashResult{}, err
	}

	f, err := os.Open(path)
	if err != nil {
		return FileHashResult{}, fmt.Errorf("open file read-only: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return FileHashResult{}, fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return FileHashResult{}, fmt.Errorf("cannot hash directory %q", path)
	}

	preHasher := sha1.New()
	fullHasher := sha1.New()
	buf := make([]byte, hashReadBufferSize)

	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return FileHashResult{}, err
		}

		n, readErr := f.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = fullHasher.Write(chunk)
			if remaining := PreHashSize - total; remaining > 0 {
				take := int64(n)
				if take > remaining {
					take = remaining
				}
				_, _ = preHasher.Write(chunk[:take])
			}
			total += int64(n)
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return FileHashResult{}, fmt.Errorf("read file for hashing: %w", readErr)
		}
	}

	return FileHashResult{
		PreSHA1:  strings.ToUpper(hex.EncodeToString(preHasher.Sum(nil))),
		FullSHA1: strings.ToUpper(hex.EncodeToString(fullHasher.Sum(nil))),
		Size:     total,
	}, nil
}

// ParseSignCheckRange 解析并严格校验 115 秒传二次校验返回的字节闭区间格式 "start-end"。
// 要求 start >= 0、end >= start、且在文件有效字节范围 [0, fileSize-1] 内。
func ParseSignCheckRange(signCheck string, fileSize int64) (start, end int64, err error) {
	if fileSize < 0 {
		return 0, 0, fmt.Errorf("%w: negative file size %d", ErrInvalidSignCheck, fileSize)
	}
	if signCheck == "" {
		return 0, 0, fmt.Errorf("%w: empty range", ErrInvalidSignCheck)
	}

	parts := strings.Split(signCheck, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("%w: malformed range %q (expected \"start-end\")", ErrInvalidSignCheck, signCheck)
	}
	if !isASCIIUnsignedInt(parts[0]) || !isASCIIUnsignedInt(parts[1]) {
		return 0, 0, fmt.Errorf("%w: non-numeric or negative bounds in %q", ErrInvalidSignCheck, signCheck)
	}

	start, err = strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid start offset in %q: %v", ErrInvalidSignCheck, signCheck, err)
	}
	end, err = strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: invalid end offset in %q: %v", ErrInvalidSignCheck, signCheck, err)
	}
	if start < 0 || end < start {
		return 0, 0, fmt.Errorf("%w: start %d must be <= end %d", ErrInvalidSignCheck, start, end)
	}
	if fileSize == 0 || end >= fileSize {
		return 0, 0, fmt.Errorf("%w: range %d-%d exceeds file size %d", ErrInvalidSignCheck, start, end, fileSize)
	}
	return start, end, nil
}

// HashRange 以严格只读方式按 115 sign_check 闭区间 "start-end" 精准读取文件片段，
// 返回对应字节区间的大写十六进制 SHA-1。
func HashRange(ctx context.Context, path string, signCheck string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open file read-only: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot hash range of directory %q", path)
	}

	start, end, err := ParseSignCheckRange(signCheck, info.Size())
	if err != nil {
		return "", err
	}

	expectedLen := end - start + 1
	sr := io.NewSectionReader(f, start, expectedLen)
	hasher := sha1.New()

	bufSize := rangeReadBufferSize
	if expectedLen < int64(bufSize) {
		bufSize = int(expectedLen)
	}
	buf := make([]byte, bufSize)

	var totalRead int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := sr.Read(buf)
		if n > 0 {
			_, _ = hasher.Write(buf[:n])
			totalRead += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return "", fmt.Errorf("read file range %d-%d: %w", start, end, readErr)
		}
	}

	if totalRead != expectedLen {
		return "", fmt.Errorf("short read for range %d-%d: expected %d bytes, read %d bytes", start, end, expectedLen, totalRead)
	}
	return strings.ToUpper(hex.EncodeToString(hasher.Sum(nil))), nil
}

func isASCIIUnsignedInt(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
