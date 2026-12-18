package download

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test-115deck.db")
	database, err := db.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate test db: %v", err)
	}
	return database
}

func seedTestAccount(t *testing.T, database *db.DB, accountID string) {
	t.Helper()
	now := time.Now().UTC().Format(utcTimestampLayout)
	if _, err := database.ExecContext(context.Background(), `
		INSERT INTO accounts (
			id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
			status, space_total, space_used, risk_reason, created_at, updated_at
		) VALUES (?, ?, 'u-1001', '', 'openapi_preferred', 1, 'active_openapi', 1000000, 1000, '', ?, ?)`,
		accountID, "测试账号", now, now,
	); err != nil {
		t.Fatalf("seed account: %v", err)
	}
}

func mockMountRW(p string) syncmod.MountCheckResult {
	info, err := os.Stat(p)
	if err != nil {
		return syncmod.MountCheckResult{Path: p, Exists: false, Status: "unknown"}
	}
	return syncmod.MountCheckResult{
		Path:     p,
		Exists:   true,
		IsDir:    info.IsDir(),
		Status:   "rw",
		ReadOnly: false,
	}
}

func mockMountRO(p string) syncmod.MountCheckResult {
	info, err := os.Stat(p)
	if err != nil {
		return syncmod.MountCheckResult{Path: p, Exists: false, Status: "unknown"}
	}
	return syncmod.MountCheckResult{
		Path:     p,
		Exists:   true,
		IsDir:    info.IsDir(),
		Status:   "ro",
		ReadOnly: true,
	}
}

func TestPathGuardUnconfiguredAndReadOnly(t *testing.T) {
	ctx := context.Background()

	// 1. DECK_DOWNLOAD_DIR 未配置
	gEmpty := NewPathGuard(PathGuardConfig{
		DownloadDir: "",
		DataDir:     t.TempDir(),
	})
	st := gEmpty.InspectStorage(ctx)
	if st.Configured || st.Enabled || !st.Isolated {
		t.Fatalf("expected unconfigured disabled isolated status, got %+v", st)
	}
	if st.Reason != "DECK_DOWNLOAD_DIR is not configured" {
		t.Fatalf("unexpected unconfigured reason: %q", st.Reason)
	}
	if _, err := gEmpty.ResolveTarget(ctx, "", "demo.bin"); !errors.Is(err, ErrDownloadDirNotConfigured) {
		t.Fatalf("expected ErrDownloadDirNotConfigured, got %v", err)
	}

	// 2. 只读挂载 (:ro)
	dlDir := t.TempDir()
	gRO := NewPathGuard(PathGuardConfig{
		DownloadDir:    dlDir,
		DataDir:        t.TempDir(),
		CheckMountFunc: mockMountRO,
	})
	stRO := gRO.InspectStorage(ctx)
	if !stRO.Configured || stRO.Enabled || stRO.MountStatus != "ro" {
		t.Fatalf("expected configured=true enabled=false mount_status=ro, got %+v", stRO)
	}
	if _, err := gRO.ResolveTarget(ctx, "", "demo.bin"); !errors.Is(err, ErrDownloadDirReadOnly) {
		t.Fatalf("expected ErrDownloadDirReadOnly, got %v", err)
	}

	// 3. 路径不存在
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	gMissing := NewPathGuard(PathGuardConfig{
		DownloadDir:    missingDir,
		DataDir:        t.TempDir(),
		CheckMountFunc: mockMountRW,
	})
	stMissing := gMissing.InspectStorage(ctx)
	if !stMissing.Configured || stMissing.Enabled {
		t.Fatalf("expected disabled when missing, got %+v", stMissing)
	}
	if _, err := gMissing.ResolveTarget(ctx, "", "demo.bin"); !errors.Is(err, ErrDownloadDirUnavailable) {
		t.Fatalf("expected ErrDownloadDirUnavailable, got %v", err)
	}
}

func TestPathGuardForbiddenOverlaps(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	seedTestAccount(t, database, "acc-1")

	root := t.TempDir()
	dataDir := filepath.Join(root, "custom-data")
	syncSrc := filepath.Join(root, "nas-root", "media")
	compareSrc := filepath.Join(root, "compare-src")
	namingSrc := filepath.Join(root, "naming-src")
	patrolSrc := filepath.Join(root, "patrol-src")
	safeDL := filepath.Join(root, "isolated-downloads")
	for _, d := range []string{dataDir, syncSrc, compareSrc, namingSrc, patrolSrc, safeDL} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	now := time.Now().UTC().Format(utcTimestampLayout)
	if _, err := database.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, created_at, updated_at)
		VALUES ('job-1', 'acc-1', 'Media', ?, '0', ?, ?)`, syncSrc, now, now); err != nil {
		t.Fatalf("insert sync_jobs: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, local_root, status, started_at, updated_at)
		VALUES ('cmp-1', 'acc-1', ?, 'completed', ?, ?)`, compareSrc, now, now); err != nil {
		t.Fatalf("insert compare_runs: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO naming_audit_runs (id, source_type, account_id, local_root, status, started_at, updated_at)
		VALUES ('nam-1', 'local', 'acc-1', ?, 'completed', ?, ?)`, namingSrc, now, now); err != nil {
		t.Fatalf("insert naming_audit_runs: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO patrol_schedules (id, account_id, name, schedule_cron, local_root, created_at, updated_at)
		VALUES ('pat-1', 'acc-1', 'Weekly', '0 3 * * 0', ?, ?, ?)`, patrolSrc, now, now); err != nil {
		t.Fatalf("insert patrol_schedules: %v", err)
	}

	// 准备嵌套与反向包含场景目录
	nestedInSync := filepath.Join(syncSrc, "sub-dl")
	if err := os.MkdirAll(nestedInSync, 0o755); err != nil {
		t.Fatalf("mkdir nestedInSync: %v", err)
	}
	parentOfSync := filepath.Join(root, "nas-root")
	nestedInData := filepath.Join(dataDir, "dl")
	if err := os.MkdirAll(nestedInData, 0o755); err != nil {
		t.Fatalf("mkdir nestedInData: %v", err)
	}
	symlinkToSync := filepath.Join(root, "dl-symlink-to-sync")
	if err := os.Symlink(syncSrc, symlinkToSync); err != nil {
		t.Fatalf("symlink to syncSrc: %v", err)
	}

	cases := []struct {
		name string
		dir  string
	}{
		{name: "equals /sources", dir: "/sources"},
		{name: "nested in /sources", dir: "/sources/photos"},
		{name: "equals /data", dir: "/data"},
		{name: "nested in /data", dir: "/data/sub"},
		{name: "root contains /sources and /data", dir: "/"},
		{name: "equals custom DataDir", dir: dataDir},
		{name: "nested in custom DataDir", dir: nestedInData},
		{name: "equals sync_jobs.local_root", dir: syncSrc},
		{name: "nested in sync_jobs.local_root", dir: nestedInSync},
		{name: "contains sync_jobs.local_root", dir: parentOfSync},
		{name: "symlink to sync_jobs.local_root", dir: symlinkToSync},
		{name: "equals compare_runs.local_root", dir: compareSrc},
		{name: "equals naming_audit_runs.local_root", dir: namingSrc},
		{name: "equals patrol_schedules.local_root", dir: patrolSrc},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewPathGuard(PathGuardConfig{
				DownloadDir:    tc.dir,
				DataDir:        dataDir,
				DB:             database,
				CheckMountFunc: mockMountRW,
			})
			st := g.InspectStorage(ctx)
			if st.Enabled || st.Isolated {
				t.Fatalf("case %s: expected enabled=false isolated=false, got %+v", tc.name, st)
			}
			if _, err := g.ResolveTarget(ctx, "", "video.mkv"); !errors.Is(err, ErrPathIsolationViolation) {
				t.Fatalf("case %s: expected ErrPathIsolationViolation, got %v", tc.name, err)
			}
		})
	}

	// 同前缀但非子目录（例如 safeDL 与 safeDL2，或 /data2）不应误判；独立目录必须通过。
	gSafe := NewPathGuard(PathGuardConfig{
		DownloadDir:    safeDL,
		DataDir:        dataDir,
		DB:             database,
		CheckMountFunc: mockMountRW,
	})
	stSafe := gSafe.InspectStorage(ctx)
	if !stSafe.Configured || !stSafe.Enabled || !stSafe.Isolated || stSafe.MountStatus != "rw" {
		t.Fatalf("expected isolated safe download dir enabled, got %+v", stSafe)
	}
	res, err := gSafe.ResolveTarget(ctx, "movies/2026", "clip.mkv")
	if err != nil {
		t.Fatalf("expected safe ResolveTarget success, got %v", err)
	}
	if res.FinalRelPath != "movies/2026/clip.mkv" || res.PartRelPath != "movies/2026/clip.mkv.115deck.part" {
		t.Fatalf("unexpected resolved rel paths: %+v", res)
	}

	// 验证禁区目录始终零写入
	for _, dir := range []string{syncSrc, compareSrc, namingSrc, patrolSrc} {
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			t.Fatalf("readdir %s: %v", dir, readErr)
		}
		for _, e := range entries {
			if e.Name() == "video.mkv" || e.Name() == "video.mkv.115deck.part" {
				t.Fatalf("unexpected write into forbidden dir %s: %s", dir, e.Name())
			}
		}
	}
}

func TestPathGuardTraversalAndSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	outsideDir := filepath.Join(root, "outside-sources")
	dlDir := filepath.Join(root, "downloads")
	for _, d := range []string{outsideDir, dlDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	g := NewPathGuard(PathGuardConfig{
		DownloadDir:    dlDir,
		DataDir:        filepath.Join(root, "data"),
		ExtraForbidden: []string{outsideDir},
		CheckMountFunc: mockMountRW,
	})

	badInputs := []struct {
		name       string
		destSubdir string
		relPath    string
	}{
		{name: "parent traversal in rel_path", destSubdir: "", relPath: "../escape.bin"},
		{name: "nested traversal in rel_path", destSubdir: "ok", relPath: "a/../../escape.bin"},
		{name: "parent traversal in dest_subdir", destSubdir: "../outside", relPath: "file.bin"},
		{name: "absolute dest_subdir", destSubdir: "/etc", relPath: "passwd"},
		{name: "absolute rel_path", destSubdir: "", relPath: "/sources/file.bin"},
		{name: "nul byte in dest_subdir", destSubdir: "dir\x00bad", relPath: "file.bin"},
		{name: "nul byte in rel_path", destSubdir: "", relPath: "file\x00.bin"},
		{name: "windows drive in dest_subdir", destSubdir: "C:temp", relPath: "file.bin"},
		{name: "windows drive in rel_path", destSubdir: "", relPath: "D:/secret.bin"},
		{name: "backslash separator", destSubdir: "", relPath: `sub\file.bin`},
		{name: "dot segment", destSubdir: ".", relPath: "file.bin"},
		{name: "part suffix target", destSubdir: "", relPath: "file.bin.115deck.part"},
	}

	for _, tc := range badInputs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := g.ResolveTarget(ctx, tc.destSubdir, tc.relPath); !errors.Is(err, ErrPathIsolationViolation) {
				t.Fatalf("case %s: expected ErrPathIsolationViolation, got %v", tc.name, err)
			}
		})
	}

	// 1. 中间目录符号链接逃逸至隔离区外
	escapeDirLink := filepath.Join(dlDir, "escape-link")
	if err := os.Symlink(outsideDir, escapeDirLink); err != nil {
		t.Fatalf("create dir symlink: %v", err)
	}
	if _, err := g.ResolveTarget(ctx, "escape-link", "payload.bin"); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("expected dir symlink escape rejected, got %v", err)
	}
	if _, err := g.ResolveTarget(ctx, "", "escape-link/sub/payload.bin"); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("expected nested dir symlink escape rejected, got %v", err)
	}

	// 2. 悬空符号链接指向隔离区外尚未创建的文件
	danglingLink := filepath.Join(dlDir, "dangling.bin")
	if err := os.Symlink(filepath.Join(outsideDir, "not-yet-created.bin"), danglingLink); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	if _, err := g.ResolveTarget(ctx, "", "dangling.bin"); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("expected dangling leaf symlink rejected, got %v", err)
	}

	// 3. .115deck.part 被替换为指向外部的符号链接（模拟 TOCTOU 攻击）
	partSymlink := filepath.Join(dlDir, "toctou.bin.115deck.part")
	if err := os.Symlink(filepath.Join(outsideDir, "victim.txt"), partSymlink); err != nil {
		t.Fatalf("create part symlink: %v", err)
	}
	if _, err := g.ResolveTarget(ctx, "", "toctou.bin"); !errors.Is(err, ErrPathIsolationViolation) {
		t.Fatalf("expected .part symlink rejected, got %v", err)
	}

	// 确认隔离区外目录零写入
	entries, err := os.ReadDir(outsideDir)
	if err != nil {
		t.Fatalf("readdir outsideDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero writes in outsideDir, found %d entries", len(entries))
	}
}
