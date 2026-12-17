package syncmod

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/CosmoGao/115deck/internal/db"
)

func TestParseMountInfoROAndRW(t *testing.T) {
	sample := strings.Join([]string{
		`22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw,errors=remount-ro`,
		`35 22 8:2 /data /data rw,nosuid,nodev shared:10 - ext4 /dev/sdb1 rw`,
		`41 22 8:3 /nas/photos /sources/photos ro,nosuid,nodev,relatime shared:11 - ext4 /dev/sdc1 rw`,
		`42 22 8:3 /nas/videos /sources/videos rw,relatime shared:12 - ext4 /dev/sdc1 rw`,
		`43 22 8:3 /nas/archive /sources/stacked rw,relatime shared:13 - ext4 /dev/sdc1 rw`,
		`44 43 8:3 /nas/archive /sources/stacked ro,relatime shared:14 - ext4 /dev/sdc1 rw`,
		`45 22 8:3 /nas/space /sources/My\040Media ro,relatime shared:15 - ext4 /dev/sdc1 rw`,
		`46 22 8:4 /iso /sources/iso rw,relatime shared:16 - iso9660 /dev/sr0 ro`,
	}, "\n")

	cases := []struct {
		name            string
		path            string
		wantStatus      string
		wantReadOnly    bool
		wantWritableWrn bool
		wantMountPoint  string
	}{
		{
			name:            "docker bind mount ro with rw superblock",
			path:            "/sources/photos/2026/trip",
			wantStatus:      "ro",
			wantReadOnly:    true,
			wantWritableWrn: false,
			wantMountPoint:  "/sources/photos",
		},
		{
			name:            "writable mount triggers warning",
			path:            "/sources/videos/clips",
			wantStatus:      "rw",
			wantReadOnly:    false,
			wantWritableWrn: true,
			wantMountPoint:  "/sources/videos",
		},
		{
			name:            "root fallback rw",
			path:            "/other/dir",
			wantStatus:      "rw",
			wantReadOnly:    false,
			wantWritableWrn: true,
			wantMountPoint:  "/",
		},
		{
			name:            "overmount uses last entry (ro)",
			path:            "/sources/stacked/file",
			wantStatus:      "ro",
			wantReadOnly:    true,
			wantWritableWrn: false,
			wantMountPoint:  "/sources/stacked",
		},
		{
			name:            "octal escaped space in mount point",
			path:            "/sources/My Media/album",
			wantStatus:      "ro",
			wantReadOnly:    true,
			wantWritableWrn: false,
			wantMountPoint:  "/sources/My Media",
		},
		{
			name:            "superblock ro also detected as read-only",
			path:            "/sources/iso/disc1",
			wantStatus:      "ro",
			wantReadOnly:    true,
			wantWritableWrn: false,
			wantMountPoint:  "/sources/iso",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := CheckSourceMountFromInfo(tc.path, strings.NewReader(sample))
			if res.Status != tc.wantStatus || res.ReadOnly != tc.wantReadOnly || res.SourceWritableWarning != tc.wantWritableWrn || res.MountPoint != tc.wantMountPoint {
				t.Fatalf("unexpected mount result for %q: got %+v, want status=%s ro=%v warn=%v mp=%s",
					tc.path, res, tc.wantStatus, tc.wantReadOnly, tc.wantWritableWrn, tc.wantMountPoint)
			}
		})
	}

	// 非 Linux 平台安全降级为 unknown 且绝不写文件。
	dir := t.TempDir()
	nonLinux := checkSourceMountWithReader(dir, "darwin", func() (io.ReadCloser, error) {
		return nil, os.ErrNotExist
	})
	if nonLinux.Status != "unknown" || !nonLinux.Exists || !nonLinux.IsDir || nonLinux.SourceWritableWarning {
		t.Fatalf("unexpected non-Linux degradation result: %+v", nonLinux)
	}
}

func TestExcludeMatcherDefaultsAndCustom(t *testing.T) {
	m, err := NewExcludeMatcher([]string{"*.bak", "drafts/*", `re:^secret_.*\.txt$`})
	if err != nil {
		t.Fatalf("NewExcludeMatcher: %v", err)
	}

	for _, d := range DefaultExcludedDirs {
		if !m.ShouldExcludeDir(d, d) {
			t.Fatalf("expected default excluded dir %q to be excluded", d)
		}
		if !m.ShouldExcludeFile(d+"/anything.mkv", "anything.mkv") {
			t.Fatalf("expected file inside %q to be excluded", d)
		}
	}

	tempFiles := []string{
		".DS_Store", "Thumbs.db", "desktop.ini", "._IMG_001.JPG",
		"video.tmp", "archive.part", "setup.crdownload", "movie.aria2", "iso.!qB",
		"notes.bak", "drafts/v1.mkv", "sub/secret_keys.txt",
	}
	for _, f := range tempFiles {
		name := filepath.Base(f)
		if !m.ShouldExcludeFile(f, name) {
			t.Fatalf("expected file %q to be excluded", f)
		}
	}

	allowed := []string{"movies/2026/sample.mkv", "photos/IMG_1001.JPG", "docs/readme.md"}
	for _, f := range allowed {
		name := filepath.Base(f)
		if m.ShouldExcludeFile(f, name) {
			t.Fatalf("expected file %q NOT to be excluded", f)
		}
	}

	if _, err := NewExcludeMatcher([]string{"re:[unclosed"}); err == nil {
		t.Fatal("expected error for invalid custom regex")
	}
}

func TestNamingPrecheckRules(t *testing.T) {
	// 1. 合法路径通过。
	if res := CheckNaming("2026/家庭视频/sample_01.mkv", nil); !res.Valid {
		t.Fatalf("expected valid path, got %+v", res)
	}

	// 2. 前导空格 + 尾随空格与同级撞名检测。
	siblings := map[string][]string{
		"album": {"photo.jpg", "photo.jpg ", " lead.jpg"},
	}
	resCollision := CheckNaming("album/photo.jpg ", siblings)
	if resCollision.Valid || !strings.Contains(resCollision.FormattedIssue(), "撞名") {
		t.Fatalf("expected trim collision issue, got %+v", resCollision)
	}

	resLead := CheckNaming("album/ lead.jpg", siblings)
	if resLead.Valid || !strings.Contains(resLead.FormattedIssue(), "前导或尾随空格") {
		t.Fatalf("expected leading space issue, got %+v", resLead)
	}

	// 3. UTF-8 字节长度 > 255（包括多字节中文）。
	longASCII := strings.Repeat("a", 256) + ".bin"
	if res := CheckNaming(longASCII, nil); res.Valid || !strings.Contains(res.FormattedIssue(), "255") {
		t.Fatalf("expected >255 byte ASCII issue, got %+v", res)
	}
	longUTF8 := strings.Repeat("影", 86) + ".mkv" // 86*3 + 4 = 262 bytes
	if res := CheckNaming("sub/"+longUTF8, nil); res.Valid || !strings.Contains(res.FormattedIssue(), "255") {
		t.Fatalf("expected >255 byte UTF-8 issue, got %+v", res)
	}

	// 4. 控制字符 0x00-0x1F 与 0x7F。
	for _, bad := range []string{"bad\x01name.txt", "bad\tname.txt", "bad\nname.txt", "bad\x7Fname.txt", "dir\x1F/ok.txt"} {
		if res := CheckNaming(bad, nil); res.Valid || !strings.Contains(res.FormattedIssue(), "控制字符") {
			t.Fatalf("expected control char issue for %q, got %+v", bad, res)
		}
	}
}

func TestScannerMinSizeAndSmallFileDensityWarning(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	srcDir := filepath.Join(tmp, "source")
	tinyDir := filepath.Join(srcDir, "many_small")
	if err := os.MkdirAll(tinyDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 创建 6 个 100B 小文件与 1 个 10B 低于门槛文件。
	for i := 0; i < 6; i++ {
		name := filepath.Join(tinyDir, "small_"+string(rune('a'+i))+".dat")
		if err := os.WriteFile(name, make([]byte, 100), 0o644); err != nil {
			t.Fatalf("write small: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(tinyDir, "too_tiny.dat"), make([]byte, 10), 0o644); err != nil {
		t.Fatalf("write tiny: %v", err)
	}

	// 插入外键依赖账号与任务。
	nowStr := "2026-12-17T08:00:00.000000000Z"
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, created_at, updated_at) VALUES ('acc-1', 'Test', ?, ?)`, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, min_file_size_bytes, created_at, updated_at)
		VALUES ('job-1', 'acc-1', 'SmallDensity', ?, '0', 50, ?, ?)`, srcDir, nowStr, nowStr)

	scanner := NewScanner(ScannerConfig{
		DB:                        database,
		SmallFileBytes:            DefaultSmallFileBytes,
		SmallFileDensityThreshold: 5,
	})
	stats, err := scanner.Scan(ctx, Job{
		ID:               "job-1",
		AccountID:        "acc-1",
		Name:             "SmallDensity",
		LocalRoot:        srcDir,
		MinFileSizeBytes: 50,
	}, "run-density")
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if stats.ScannedFiles != 6 || stats.PendingQueued != 6 {
		t.Fatalf("expected 6 scanned/pending files (1 below min size excluded), got %+v", stats)
	}
	if len(stats.HighDensityDirs) != 1 || stats.HighDensityDirs[0] != "many_small" {
		t.Fatalf("expected high density warning for many_small, got %+v", stats.HighDensityDirs)
	}

	var auditCnt int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_events WHERE event_type = 'sync.small_file_density'`).Scan(&auditCnt); err != nil {
		t.Fatalf("query audit_events: %v", err)
	}
	if auditCnt != 1 {
		t.Fatalf("expected 1 small_file_density audit event, got %d", auditCnt)
	}
}

func TestScannerConcurrentThresholdUpdateNoRace(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	database, err := db.Open(ctx, filepath.Join(tmp, "deck.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = database.Close() }()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}

	srcDir := filepath.Join(tmp, "concurrent_src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < 4; i++ {
		_ = os.WriteFile(filepath.Join(srcDir, "f_"+string(rune('a'+i))+".dat"), []byte("tiny"), 0o644)
	}

	nowStr := "2026-12-17T08:00:00.000000000Z"
	_, _ = database.ExecContext(ctx, `INSERT INTO accounts (id, name, created_at, updated_at) VALUES ('acc-race', 'Race', ?, ?)`, nowStr, nowStr)
	_, _ = database.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, created_at, updated_at)
		VALUES ('job-race', 'acc-race', 'RaceJob', ?, '0', ?, ?)`, srcDir, nowStr, nowStr)

	scanner := NewScanner(ScannerConfig{DB: database, SmallFileDensityThreshold: 10})
	job := Job{ID: "job-race", AccountID: "acc-race", Name: "RaceJob", LocalRoot: srcDir}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; ; i++ {
			select {
			case <-stop:
				return
			default:
				scanner.SetSmallFileDensityThreshold(1 + (i % 50))
			}
		}
	}()

	for i := 0; i < 8; i++ {
		if _, err := scanner.Scan(ctx, job, "run-race"); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Scan #%d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
}
