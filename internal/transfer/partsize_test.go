package transfer

import (
	"errors"
	"testing"
)

func TestCalculatePartSizeAdaptive(t *testing.T) {
	cases := []struct {
		name         string
		fileSize     int64
		wantPartSize int64
	}{
		{name: "zero_bytes", fileSize: 0, wantPartSize: 10 * MiB},
		{name: "small_5mib", fileSize: 5 * MiB, wantPartSize: 10 * MiB},
		{name: "regular_500mib", fileSize: 500 * MiB, wantPartSize: 10 * MiB},
		{name: "boundary_80gib", fileSize: 80 * GiB, wantPartSize: 10 * MiB},
		{name: "just_over_80gib", fileSize: 80*GiB + 1, wantPartSize: 11 * MiB},
		{name: "large_200gib", fileSize: 200 * GiB, wantPartSize: 26 * MiB},
		{name: "huge_1tib", fileSize: 1 * TiB, wantPartSize: 132 * MiB},
		{name: "huge_10tib", fileSize: 10 * TiB, wantPartSize: 1311 * MiB},
		{name: "near_limit_40tib", fileSize: 40 * TiB, wantPartSize: 5 * GiB},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			partSize, err := CalculatePartSize(tc.fileSize)
			if err != nil {
				t.Fatalf("CalculatePartSize(%d) failed: %v", tc.fileSize, err)
			}
			if partSize != tc.wantPartSize {
				t.Fatalf("CalculatePartSize(%d): want %d (%d MiB), got %d (%d MiB)",
					tc.fileSize, tc.wantPartSize, tc.wantPartSize/MiB, partSize, partSize/MiB)
			}
			if partSize%MiB != 0 {
				t.Fatalf("part size %d is not aligned to MiB", partSize)
			}
			if partSize < DefaultPartSize || partSize > MaxOSSPartSize {
				t.Fatalf("part size %d out of bounds [%d, %d]", partSize, DefaultPartSize, MaxOSSPartSize)
			}

			partCount, err := CalculatePartCount(tc.fileSize, partSize)
			if err != nil {
				t.Fatalf("CalculatePartCount(%d, %d) failed: %v", tc.fileSize, partSize, err)
			}
			if int64(partCount) > MaxOSSParts {
				t.Fatalf("part count %d exceeds OSS max %d", partCount, MaxOSSParts)
			}
		})
	}

	// 负数与超过 OSS 最大容量（5 GiB * 10000 = 50000 GiB）必须报错。
	if _, err := CalculatePartSize(-1); !errors.Is(err, ErrInvalidFileSize) {
		t.Fatalf("expected ErrInvalidFileSize for negative size, got %v", err)
	}
	if _, err := CalculatePartSize(MaxOSSParts*MaxOSSPartSize + 1); !errors.Is(err, ErrInvalidFileSize) {
		t.Fatalf("expected ErrInvalidFileSize for size exceeding OSS max, got %v", err)
	}
}
