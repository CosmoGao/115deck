package transfer

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sha1UpperHex(data []byte) string {
	sum := sha1.Sum(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func makeDeterministicData(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i*31 + 17) & 0xff)
	}
	return out
}

func TestHashFileSinglePass(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string
		size int
	}{
		{name: "zero_bytes", size: 0},
		{name: "less_than_128kib", size: 65535},
		{name: "exact_128kib", size: int(PreHashSize)},
		{name: "one_mib_plus", size: int(MiB) + 12345},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := makeDeterministicData(tc.size)
			filePath := filepath.Join(t.TempDir(), tc.name+".bin")
			if err := os.WriteFile(filePath, data, 0o444); err != nil {
				t.Fatalf("write fixture file: %v", err)
			}

			got, err := HashFileSinglePass(ctx, filePath)
			if err != nil {
				t.Fatalf("HashFileSinglePass failed: %v", err)
			}

			if got.Size != int64(tc.size) {
				t.Fatalf("expected size %d, got %d", tc.size, got.Size)
			}

			wantFull := sha1UpperHex(data)
			preLen := tc.size
			if int64(preLen) > PreHashSize {
				preLen = int(PreHashSize)
			}
			wantPre := sha1UpperHex(data[:preLen])

			if got.FullSHA1 != wantFull {
				t.Fatalf("FullSHA1 mismatch: want %s, got %s", wantFull, got.FullSHA1)
			}
			if got.PreSHA1 != wantPre {
				t.Fatalf("PreSHA1 mismatch: want %s, got %s", wantPre, got.PreSHA1)
			}
			if tc.size <= int(PreHashSize) && got.PreSHA1 != got.FullSHA1 {
				t.Fatalf("expected PreSHA1 == FullSHA1 for size %d", tc.size)
			}
			if tc.size > int(PreHashSize) && got.PreSHA1 == got.FullSHA1 {
				t.Fatalf("expected PreSHA1 != FullSHA1 for deterministic file size %d", tc.size)
			}
		})
	}
}

func TestHashFileSinglePassReadOnlyDirAndErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ro-source")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	data := makeDeterministicData(200 * 1024)
	filePath := filepath.Join(dir, "readonly.dat")
	if err := os.WriteFile(filePath, data, 0o444); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod ro dir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	// 严格只读：在 0555 目录中读取 0444 文件必须成功。
	got, err := HashFileSinglePass(context.Background(), filePath)
	if err != nil {
		t.Fatalf("HashFileSinglePass on read-only file failed: %v", err)
	}
	if got.FullSHA1 != sha1UpperHex(data) {
		t.Fatalf("unexpected FullSHA1: %s", got.FullSHA1)
	}

	// 目录输入应报错。
	if _, err := HashFileSinglePass(context.Background(), dir); err == nil {
		t.Fatalf("expected error when hashing directory")
	}

	// 已取消的 ctx 应立即中止。
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := HashFileSinglePass(cancelCtx, filePath); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestHashRangeAndValidation(t *testing.T) {
	ctx := context.Background()
	data := makeDeterministicData(int(MiB) + 4096)
	filePath := filepath.Join(t.TempDir(), "sample.bin")
	if err := os.WriteFile(filePath, data, 0o444); err != nil {
		t.Fatalf("write fixture file: %v", err)
	}

	lastIdx := len(data) - 1
	validRanges := []struct {
		name      string
		signCheck string
		start     int
		end       int
	}{
		{name: "single_first_byte", signCheck: "0-0", start: 0, end: 0},
		{name: "head_interval", signCheck: "0-1023", start: 0, end: 1023},
		{name: "middle_interval", signCheck: "131072-262143", start: 131072, end: 262143},
		{name: "tail_interval", signCheck: "1048576-1052671", start: 1048576, end: lastIdx},
		{name: "single_last_byte", signCheck: "1052671-1052671", start: lastIdx, end: lastIdx},
	}

	for _, tc := range validRanges {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HashRange(ctx, filePath, tc.signCheck)
			if err != nil {
				t.Fatalf("HashRange(%q) failed: %v", tc.signCheck, err)
			}
			want := sha1UpperHex(data[tc.start : tc.end+1])
			if got != want {
				t.Fatalf("HashRange(%q) mismatch: want %s, got %s", tc.signCheck, want, got)
			}
		})
	}

	invalidRanges := []string{
		"",
		"0",
		"10-5",
		"-1-10",
		"0--10",
		"+0-10",
		"0-10-20",
		"abc-10",
		"0-xyz",
		" 0-10",
		"0-10 ",
		"0-1052672",       // end == fileSize (越界)
		"1052672-1052672", // start == fileSize (越界)
		"2000000-2000010", // 远超文件长度
	}
	for _, expr := range invalidRanges {
		t.Run("invalid_"+expr, func(t *testing.T) {
			if _, err := HashRange(ctx, filePath, expr); !errors.Is(err, ErrInvalidSignCheck) {
				t.Fatalf("HashRange(%q): expected ErrInvalidSignCheck, got %v", expr, err)
			}
		})
	}

	// 0 字节文件任何闭区间均应报越界错误。
	emptyPath := filepath.Join(t.TempDir(), "empty.bin")
	if err := os.WriteFile(emptyPath, nil, 0o444); err != nil {
		t.Fatalf("write empty file: %v", err)
	}
	if _, err := HashRange(ctx, emptyPath, "0-0"); !errors.Is(err, ErrInvalidSignCheck) {
		t.Fatalf("HashRange on 0B file: expected ErrInvalidSignCheck, got %v", err)
	}

	// ctx 取消应立即返回 context.Canceled。
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := HashRange(cancelCtx, filePath, "0-1023"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
