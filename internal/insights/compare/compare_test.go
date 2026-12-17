package compare

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/transfer"
)

func sha1Hex(data []byte) string {
	sum := sha1.Sum(data)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func openTestDB(t *testing.T, accountID string) *db.DB {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "115deck.db"))
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("db.Migrate failed: %v", err)
	}
	ts := "2026-07-01T00:00:00Z"
	if _, err := d.ExecContext(ctx, `
		INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES (?, 'TestNAS', ?, ?)`, accountID, ts, ts); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	return d
}

func writeFileFixture(t *testing.T, root, rel string, content []byte) (string, os.FileInfo) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
	info, err := os.Stat(full)
	if err != nil {
		t.Fatalf("stat %s: %v", full, err)
	}
	return full, info
}

type dirSnapshotEntry struct {
	RelPath string
	Size    int64
	MtimeNS int64
	SHA1    string
}

func snapshotLocalDir(t *testing.T, root string) []dirSnapshotEntry {
	t.Helper()
	var out []dirSnapshotEntry
	err := filepath.Walk(root, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		var hash string
		if info.Mode().IsRegular() {
			data, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}
			hash = sha1Hex(data)
		}
		out = append(out, dirSnapshotEntry{
			RelPath: filepath.ToSlash(rel),
			Size:    info.Size(),
			MtimeNS: info.ModTime().UTC().UnixNano(),
			SHA1:    hash,
		})
		return nil
	})
	if err != nil {
		t.Fatalf("snapshotLocalDir failed: %v", err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out
}

func TestFiveWayClassificationCacheReuseZeroWriteAndV01RelPathFallback(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-1")
	bus := events.NewMemoryBus()
	evCh, unsub := bus.Subscribe(ctx, 32)
	defer unsub()

	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	ts := now.Format(utcTimestampLayout)
	srcDir := t.TempDir()

	// 1. 构造本地目录树覆盖全部五类场景 + 0 字节文件 + 排除文件/目录 + 符号链接。
	matchedData := []byte("exact-matched-content-001")
	cachedMatchedData := []byte("cached-matched-content-002-never-rehash")
	conflictSameSizeLocal := []byte("LOCAL_AAA_12345")
	conflictSameSizeRemote := []byte("REMOT_BBB_12345")
	conflictDiffSizeLocal := []byte("short")
	movedData := []byte("renamed-movie-payload-unique-size-777")
	localOnlyData := []byte("brand-new-local-only-file-with-unique-byte-length-9999")

	_, _ = writeFileFixture(t, srcDir, "docs/matched.txt", matchedData)
	_, cachedInfo := writeFileFixture(t, srcDir, "docs/cached.txt", cachedMatchedData)
	_, _ = writeFileFixture(t, srcDir, "empty.txt", []byte{})
	_, _ = writeFileFixture(t, srcDir, "conflict_sha.bin", conflictSameSizeLocal)
	_, _ = writeFileFixture(t, srcDir, "conflict_size.bin", conflictDiffSizeLocal)
	_, _ = writeFileFixture(t, srcDir, "renamed/new_name.mkv", movedData)
	_, _ = writeFileFixture(t, srcDir, "pending/local_only.dat", localOnlyData)

	// 默认 NAS 垃圾与自定义排除项 + 符号链接（均应被静默跳过）。
	_, _ = writeFileFixture(t, srcDir, ".DS_Store", []byte("mac-junk"))
	_, _ = writeFileFixture(t, srcDir, "@eaDir/thumb.jpg", []byte("nas-thumb"))
	_, _ = writeFileFixture(t, srcDir, "ignore_me.bak", []byte("custom-excluded"))
	if err := os.Symlink(filepath.Join(srcDir, "docs/matched.txt"), filepath.Join(srcDir, "symlink.txt")); err != nil {
		t.Fatalf("create symlink fixture: %v", err)
	}

	// 记录扫描前源目录的完整字节/元数据指纹，验证比对过程对源盘严格零写入！
	beforeDir := snapshotLocalDir(t, srcDir)

	// 2. 预置 sync_jobs 与 local_file_index（含 docs/cached.txt 精确命中缓存 + docs/matched.txt 过期 mtime 缓存）。
	if _, err := d.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, remote_path_display, exclude_rules_json, conflict_policy, created_at, updated_at)
		VALUES ('job-1', 'acc-1', 'Backup', ?, '100', '/NASBackup', '["*.bak"]', 'skip_and_record', ?, ?)`,
		srcDir, ts, ts); err != nil {
		t.Fatalf("seed sync_job: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, full_sha1, sync_state, updated_at)
		VALUES
			('lfi-cached', 'job-1', 'docs/cached.txt', ?, ?, ?, 'synced', ?),
			('lfi-stale',  'job-1', 'docs/matched.txt', ?, 12345, '0000000000000000000000000000000000000000', 'synced', ?)`,
		cachedInfo.Size(), cachedInfo.ModTime().UTC().UnixNano(), sha1Hex(cachedMatchedData), ts,
		int64(len(matchedData)), ts,
	); err != nil {
		t.Fatalf("seed local_file_index: %v", err)
	}

	// 3. 预置 SQLite remote_tree_cache（刻意将部分 rel_path 留空模拟 v0.1 缓存行，验证通过 parent_cid 链路重建相对 remote_cid=100 路径）。
	remoteSeeds := []struct {
		id, fid, pid, name string
		isDir              int
		size               int64
		sha1, pc, relPath  string
	}{
		{"r-dir-docs", "d-docs", "100", "docs", 1, 0, "", "", ""},
		{"r-dir-old", "d-old", "100", "archive", 1, 0, "", "", ""},
		{"r-f-matched", "f-matched", "d-docs", "matched.txt", 0, int64(len(matchedData)), sha1Hex(matchedData), "pc-m1", ""},
		{"r-f-cached", "f-cached", "d-docs", "cached.txt", 0, int64(len(cachedMatchedData)), sha1Hex(cachedMatchedData), "pc-m2", ""},
		{"r-f-empty", "f-empty", "100", "empty.txt", 0, 0, "", "pc-emp", ""},
		{"r-f-csha", "f-csha", "100", "conflict_sha.bin", 0, int64(len(conflictSameSizeRemote)), sha1Hex(conflictSameSizeRemote), "pc-cs", "conflict_sha.bin"},
		{"r-f-csize", "f-csize", "100", "conflict_size.bin", 0, 999, "1111111111111111111111111111111111111111", "pc-cz", "conflict_size.bin"},
		{"r-f-moved", "f-moved", "d-old", "old_name.mkv", 0, int64(len(movedData)), sha1Hex(movedData), "pc-mv", ""},
		{"r-f-remonly", "f-remonly", "100", "cloud_only.iso", 0, 8192, "2222222222222222222222222222222222222222", "pc-ro", "cloud_only.iso"},
		// 无关子树 "999" 下的文件绝不能混入本次 remote_cid="100" 比对！
		{"r-f-other", "f-other", "999", "unrelated.bin", 0, 4096, "3333333333333333333333333333333333333333", "pc-ot", "unrelated.bin"},
	}
	for _, s := range remoteSeeds {
		if _, err := d.ExecContext(ctx, `
			INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
			VALUES (?, 'acc-1', ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
			s.id, s.fid, s.pid, s.name, s.isDir, s.size, s.sha1, s.pc, ts, s.relPath,
		); err != nil {
			t.Fatalf("seed remote_tree_cache %s: %v", s.id, err)
		}
	}

	// 追踪每次 HashFileSinglePass 调用，验证：
	//   - docs/cached.txt 命中 local_file_index 缓存 => 零重复哈希；
	//   - empty.txt 0 字节文件 => 零哈希直接匹配；
	//   - pending/local_only.dat 云端无同路径且无同体积文件 => 零多余哈希！
	var (
		hashMu     sync.Mutex
		hashedRels = make(map[string]int)
	)
	svc := NewService(ServiceConfig{
		DB:       d,
		EventBus: bus,
		Clock:    func() time.Time { return now },
		CheckMountFunc: func(p string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{
				Path:                  p,
				ResolvedPath:          p,
				Exists:                true,
				IsDir:                 true,
				Status:                "ro",
				ReadOnly:              true,
				SourceWritableWarning: false,
			}
		},
		HashFileFunc: func(hctx context.Context, p string) (transfer.FileHashResult, error) {
			rel, _ := filepath.Rel(srcDir, p)
			hashMu.Lock()
			hashedRels[filepath.ToSlash(rel)]++
			hashMu.Unlock()
			return transfer.HashFileSinglePass(hctx, p)
		},
	})

	run, err := svc.RunSync(ctx, StartInput{
		SyncJobID: "job-1",
	})
	if err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}

	if run.Status != StatusCompleted {
		t.Fatalf("expected status=completed, got %q (err=%q)", run.Status, run.ErrorMessage)
	}
	if run.SourceMountStatus != "ro" || run.SourceWritableWarning {
		t.Fatalf("expected mount status=ro warning=false, got status=%s warn=%v", run.SourceMountStatus, run.SourceWritableWarning)
	}
	if run.LocalFilesScanned != 7 || run.RemoteFilesLoaded != 7 {
		t.Fatalf("expected local=7 remote=7, got local=%d remote=%d", run.LocalFilesScanned, run.RemoteFilesLoaded)
	}
	// 五分类计数校验：
	//   matched: docs/matched.txt, docs/cached.txt, empty.txt => 3
	//   conflict_sha1: conflict_sha.bin, conflict_size.bin => 2
	//   moved_or_renamed: renamed/new_name.mkv => 1
	//   local_only: pending/local_only.dat => 1
	//   remote_only: cloud_only.iso + archive/old_name.mkv (带 moved 关联 note) => 2
	if run.MatchedCount != 3 || run.ConflictSHA1Count != 2 || run.MovedOrRenamedCount != 1 || run.LocalOnlyCount != 1 || run.RemoteOnlyCount != 2 {
		t.Fatalf("unexpected 5-way counts: matched=%d conflict=%d moved=%d local_only=%d remote_only=%d",
			run.MatchedCount, run.ConflictSHA1Count, run.MovedOrRenamedCount, run.LocalOnlyCount, run.RemoteOnlyCount)
	}

	// 验证零冗余 SHA-1 哈希策略：
	if hashedRels["docs/cached.txt"] != 0 {
		t.Fatalf("expected cached file docs/cached.txt NOT to be re-hashed, got %d calls", hashedRels["docs/cached.txt"])
	}
	if hashedRels["empty.txt"] != 0 {
		t.Fatalf("expected 0-byte empty.txt NOT to be hashed, got %d calls", hashedRels["empty.txt"])
	}
	if hashedRels["pending/local_only.dat"] != 0 {
		t.Fatalf("expected unique-size local_only file NOT to be hashed, got %d calls", hashedRels["pending/local_only.dat"])
	}
	if hashedRels["docs/matched.txt"] != 1 || hashedRels["renamed/new_name.mkv"] != 1 {
		t.Fatalf("expected on-demand single hash for stale-cache matched and same-size moved candidate, got %+v", hashedRels)
	}

	// 验证具体条目字段与 moved_or_renamed / remote_only 关联注释。
	movedPage, err := svc.ListItems(ctx, run.ID, ItemsFilter{Category: CategoryMovedOrRenamed})
	if err != nil || movedPage.Total != 1 || len(movedPage.Items) != 1 {
		t.Fatalf("expected 1 moved_or_renamed item, got %+v err=%v", movedPage, err)
	}
	mv := movedPage.Items[0]
	if mv.RelPath != "renamed/new_name.mkv" || mv.RemotePath != "archive/old_name.mkv" || mv.RemoteFileID != "f-moved" {
		t.Fatalf("unexpected moved_or_renamed item: %+v", mv)
	}

	remOnlyPage, err := svc.ListItems(ctx, run.ID, ItemsFilter{Category: CategoryRemoteOnly})
	if err != nil || remOnlyPage.Total != 2 {
		t.Fatalf("expected 2 remote_only items, got %+v err=%v", remOnlyPage, err)
	}
	var foundLinkedOldName bool
	for _, it := range remOnlyPage.Items {
		if it.RelPath == "archive/old_name.mkv" && strings.Contains(it.Note, "renamed/new_name.mkv") {
			foundLinkedOldName = true
		}
	}
	if !foundLinkedOldName {
		t.Fatalf("expected remote_only archive/old_name.mkv to note correlation with renamed/new_name.mkv: %+v", remOnlyPage.Items)
	}

	// 验证多条件筛选与分页（search + min_size + page/page_size）。
	searchPage, err := svc.ListItems(ctx, run.ID, ItemsFilter{Search: "OLD_NAME", Page: 1, PageSize: 10})
	if err != nil || searchPage.Total != 2 {
		t.Fatalf("expected case-insensitive search on rel_path/remote_path to match 2 rows (moved + remote_only), got %+v err=%v", searchPage, err)
	}
	bigPage, err := svc.ListItems(ctx, run.ID, ItemsFilter{MinSize: 1000, Page: 1, PageSize: 1})
	if err != nil || bigPage.Total != 1 || len(bigPage.Items) != 1 || bigPage.Items[0].RelPath != "cloud_only.iso" {
		t.Fatalf("expected min_size=1000 to match cloud_only.iso only, got %+v err=%v", bigPage, err)
	}

	// 验证 SSE insights.compare_updated 事件已推送。
	var sawCompleted bool
drainEvents:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == EventCompareUpdated {
				if p, ok := ev.Payload.(UpdatedPayload); ok && p.Status == StatusCompleted {
					sawCompleted = true
				}
			}
		default:
			break drainEvents
		}
	}
	if !sawCompleted {
		t.Fatalf("expected insights.compare_updated event with status=completed")
	}

	// 验证源目录在整个比对期间严格零写入、零改动！
	afterDir := snapshotLocalDir(t, srcDir)
	if len(beforeDir) != len(afterDir) {
		t.Fatalf("source directory entry count changed: before=%d after=%d", len(beforeDir), len(afterDir))
	}
	for i := range beforeDir {
		if beforeDir[i] != afterDir[i] {
			t.Fatalf("source directory modified at %d: before=%+v after=%+v", i, beforeDir[i], afterDir[i])
		}
	}
}

func TestVerifySHA1FalseAndLocalRootCacheLookup(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-2")
	now := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC)
	ts := now.Format(utcTimestampLayout)
	srcDir := t.TempDir()

	_, _ = writeFileFixture(t, srcDir, "same_size.bin", []byte("1234567890"))
	_, _ = writeFileFixture(t, srcDir, "diff_size.bin", []byte("12345"))

	if _, err := d.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
		VALUES
			('r1', 'acc-2', 'f1', '0', 'same_size.bin', 0, 10, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'p1', ?, '', 'same_size.bin'),
			('r2', 'acc-2', 'f2', '0', 'diff_size.bin', 0, 20, 'BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB', 'p2', ?, '', 'diff_size.bin')`, ts, ts); err != nil {
		t.Fatalf("seed remote_tree_cache: %v", err)
	}

	var hashCalls atomic.Int64
	svc := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return now },
		HashFileFunc: func(hctx context.Context, p string) (transfer.FileHashResult, error) {
			hashCalls.Add(1)
			return transfer.HashFileSinglePass(hctx, p)
		},
	})

	verifyFalse := false
	run, err := svc.RunSync(ctx, StartInput{
		AccountID:  "acc-2",
		LocalRoot:  srcDir,
		VerifySHA1: &verifyFalse,
	})
	if err != nil {
		t.Fatalf("RunSync verify_sha1=false failed: %v", err)
	}
	if run.Status != StatusCompleted || run.MatchedCount != 1 || run.ConflictSHA1Count != 1 {
		t.Fatalf("expected 1 matched + 1 conflict under verify_sha1=false, got %+v", run)
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("expected 0 hash calls when verify_sha1=false, got %d", hashCalls.Load())
	}

	// 验证未传 sync_job_id 时通过 local_root 自动复用 local_file_index 缓存，且多副本 moved_or_renamed 优先匹配未占用云端副本。
	dupData := []byte("shared-sha1-content-across-copies")
	_, infoA := writeFileFixture(t, srcDir, "copy_a.bin", dupData)
	_, infoC := writeFileFixture(t, srcDir, "copy_c.bin", dupData)
	dupSHA := sha1Hex(dupData)

	if _, err := d.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, conflict_policy, created_at, updated_at)
		VALUES ('job-by-root', 'acc-2', 'ByRoot', ?, '0', 'skip_and_record', ?, ?)`, srcDir, ts, ts); err != nil {
		t.Fatalf("seed sync_job by root: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, full_sha1, sync_state, updated_at)
		VALUES
			('idx-a', 'job-by-root', 'copy_a.bin', ?, ?, ?, 'synced', ?),
			('idx-c', 'job-by-root', 'copy_c.bin', ?, ?, ?, 'synced', ?)`,
		infoA.Size(), infoA.ModTime().UTC().UnixNano(), dupSHA, ts,
		infoC.Size(), infoC.ModTime().UTC().UnixNano(), dupSHA, ts); err != nil {
		t.Fatalf("seed local_file_index by root: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
		VALUES
			('r-ca', 'acc-2', 'f-ca', '0', 'copy_a.bin', 0, ?, ?, 'p-ca', ?, '', 'copy_a.bin'),
			('r-cb', 'acc-2', 'f-cb', '0', 'copy_b.bin', 0, ?, ?, 'p-cb', ?, '', 'copy_b.bin')`,
		int64(len(dupData)), dupSHA, ts,
		int64(len(dupData)), dupSHA, ts); err != nil {
		t.Fatalf("seed remote duplicate copies: %v", err)
	}

	var copyHashCalls atomic.Int64
	svc2 := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return now },
		HashFileFunc: func(hctx context.Context, p string) (transfer.FileHashResult, error) {
			if strings.HasSuffix(p, "copy_a.bin") || strings.HasSuffix(p, "copy_c.bin") {
				copyHashCalls.Add(1)
			}
			return transfer.HashFileSinglePass(hctx, p)
		},
	})

	run2, err := svc2.RunSync(ctx, StartInput{
		AccountID: "acc-2",
		LocalRoot: srcDir, // 未传 SyncJobID，靠 local_root 自动命中缓存
	})
	if err != nil {
		t.Fatalf("RunSync local_root cache lookup failed: %v", err)
	}
	if copyHashCalls.Load() != 0 {
		t.Fatalf("expected 0 hash calls for local_root-cached files, got %d", copyHashCalls.Load())
	}
	moved, err := svc2.ListItems(ctx, run2.ID, ItemsFilter{Category: CategoryMovedOrRenamed})
	if err != nil || moved.Total != 1 || moved.Items[0].RelPath != "copy_c.bin" || moved.Items[0].RemotePath != "copy_b.bin" {
		t.Fatalf("expected copy_c.bin to prefer unmatched remote copy_b.bin, got %+v err=%v", moved, err)
	}
}

func TestExportReportRedactsLocalRootAndPreventsCSVFormulaInjection(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-exp")
	now := time.Date(2026, 7, 12, 15, 0, 0, 0, time.UTC)
	ts := now.Format(utcTimestampLayout)

	// 构造带有独特路径片段的本地根目录，便于严格断言导出文件中绝对零泄露。
	srcDir := filepath.Join(t.TempDir(), "secret-nas-vault-root-98765")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("mkdir srcDir: %v", err)
	}

	// 构造包含各类电子表格公式触发字符的真实文件名（=, +, -, @, 前导空格+=）。
	evilNames := []string{
		"=cmd|' /C calc'!A0.txt",
		"+SUM(1,2).csv",
		"-2+3.txt",
		"@IMPORTXML.txt",
		"  =1+1.txt",
	}
	for _, name := range evilNames {
		_, _ = writeFileFixture(t, srcDir, name, []byte("payload-"+name))
	}

	if _, err := d.ExecContext(ctx, `
		INSERT INTO tree_snapshots (id, account_id, root_cid, root_path_display, status, started_at, finished_at, updated_at)
		VALUES ('snap-ok', 'acc-exp', '0', '/CloudArchive', 'completed', ?, ?, ?)`, ts, ts, ts); err != nil {
		t.Fatalf("seed completed snapshot: %v", err)
	}

	svc := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return now },
		CheckMountFunc: func(p string) syncmod.MountCheckResult {
			return syncmod.MountCheckResult{
				Path:                  p,
				ResolvedPath:          p,
				Exists:                true,
				IsDir:                 true,
				Status:                "rw",
				ReadOnly:              false,
				SourceWritableWarning: true,
			}
		},
	})

	run, err := svc.RunSync(ctx, StartInput{
		AccountID:         "acc-exp",
		LocalRoot:         srcDir,
		RemotePathDisplay: "/CloudArchive",
	})
	if err != nil {
		t.Fatalf("RunSync failed: %v", err)
	}
	if run.SnapshotID != "snap-ok" {
		t.Fatalf("expected auto-linked latest completed snapshot snap-ok, got %q", run.SnapshotID)
	}
	if run.SourceMountStatus != "rw" || !run.SourceWritableWarning {
		t.Fatalf("expected rw warning recorded, got status=%s warn=%v", run.SourceMountStatus, run.SourceWritableWarning)
	}

	// 1. 验证 JSON 报告导出：严格不含宿主机绝对路径 local_root 且无 local_root 字段。
	var jsonBuf bytes.Buffer
	if err := svc.ExportReport(ctx, run.ID, ExportFormatJSON, "", &jsonBuf); err != nil {
		t.Fatalf("ExportReport json failed: %v", err)
	}
	jsonText := jsonBuf.String()
	if strings.Contains(jsonText, srcDir) || strings.Contains(jsonText, "secret-nas-vault-root-98765") {
		t.Fatalf("JSON report leaked local_root!\n%s", jsonText)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &rawMap); err != nil {
		t.Fatalf("invalid exported JSON: %v", err)
	}
	metaMap, ok := rawMap["meta"].(map[string]any)
	if !ok {
		t.Fatalf("expected meta object in JSON report")
	}
	if _, leakedKey := metaMap["local_root"]; leakedKey {
		t.Fatalf("JSON meta must not expose local_root field")
	}
	if metaMap["source_mount_status"] != "rw" || metaMap["remote_path_display"] != "/CloudArchive" {
		t.Fatalf("unexpected JSON meta fields: %+v", metaMap)
	}

	// 2. 验证 CSV 报告导出：带 UTF-8 表头、严格零 local_root 泄露、且全部公式注入文件名均被前导单引号转义。
	var csvBuf bytes.Buffer
	if err := svc.ExportReport(ctx, run.ID, ExportFormatCSV, CategoryLocalOnly, &csvBuf); err != nil {
		t.Fatalf("ExportReport csv failed: %v", err)
	}
	csvText := csvBuf.String()
	if strings.Contains(csvText, srcDir) || strings.Contains(csvText, "secret-nas-vault-root-98765") {
		t.Fatalf("CSV report leaked local_root!\n%s", csvText)
	}

	records, err := csv.NewReader(strings.NewReader(csvText)).ReadAll()
	if err != nil {
		t.Fatalf("parse exported CSV failed: %v", err)
	}
	if len(records) != len(evilNames)+1 {
		t.Fatalf("expected header + %d rows, got %d rows", len(evilNames), len(records))
	}
	if records[0][0] != "category" || records[0][1] != "rel_path" {
		t.Fatalf("unexpected CSV header: %+v", records[0])
	}
	for _, row := range records[1:] {
		relCell := row[1]
		if !strings.HasPrefix(relCell, "'") {
			t.Fatalf("expected formula-triggering rel_path cell to be escaped with leading quote, got %q", relCell)
		}
	}

	// 非法导出格式与分类校验
	if err := svc.ExportReport(ctx, run.ID, "xlsx", "", &bytes.Buffer{}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("expected ErrUnsupportedFormat for xlsx, got %v", err)
	}
	if err := svc.ExportReport(ctx, run.ID, ExportFormatJSON, "bogus", &bytes.Buffer{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for invalid category, got %v", err)
	}
}

func TestCancelAndRecoverInterrupted(t *testing.T) {
	ctx := context.Background()
	d := openTestDB(t, "acc-ctl")
	now := time.Date(2026, 7, 13, 10, 0, 0, 0, time.UTC)
	ts := now.Format(utcTimestampLayout)
	srcDir := t.TempDir()

	_, _ = writeFileFixture(t, srcDir, "a.bin", []byte("hello-world"))
	if _, err := d.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at, snapshot_id, rel_path)
		VALUES ('r1', 'acc-ctl', 'f1', '0', 'a.bin', 0, 11, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'p1', ?, '', 'a.bin')`, ts); err != nil {
		t.Fatalf("seed remote_tree_cache: %v", err)
	}

	hashEntered := make(chan struct{})
	svc := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return now },
		HashFileFunc: func(hctx context.Context, _ string) (transfer.FileHashResult, error) {
			close(hashEntered)
			<-hctx.Done()
			return transfer.FileHashResult{}, hctx.Err()
		},
	})

	initial, err := svc.Start(ctx, StartInput{AccountID: "acc-ctl", LocalRoot: srcDir})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	<-hashEntered

	cancelled, err := svc.Cancel(ctx, initial.ID)
	if err != nil {
		t.Fatalf("Cancel failed: %v", err)
	}
	if cancelled.Status != StatusCancelled || cancelled.Running {
		t.Fatalf("expected cancelled & not running, got %+v", cancelled)
	}

	// 验证服务重启自愈（RecoverInterrupted）将遗留 running 批次标为 interrupted。
	if _, err := d.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, local_root, source_mount_status, status, started_at, updated_at)
		VALUES ('cmp-crashed', 'acc-ctl', ?, 'ro', 'running', ?, ?)`, srcDir, ts, ts); err != nil {
		t.Fatalf("seed crashed compare_run: %v", err)
	}
	recovered, err := svc.RecoverInterrupted(ctx)
	if err != nil || recovered != 1 {
		t.Fatalf("expected 1 recovered compare_run, got %d err=%v", recovered, err)
	}
	recRun, err := svc.GetRun(ctx, "cmp-crashed")
	if err != nil || recRun.Status != StatusInterrupted {
		t.Fatalf("expected interrupted status after recovery, got %+v err=%v", recRun, err)
	}

	runs, err := svc.ListRuns(ctx, ListRunsFilter{AccountID: "acc-ctl"})
	if err != nil || len(runs) != 2 {
		t.Fatalf("expected 2 compare runs in ListRuns, got %d err=%v", len(runs), err)
	}

	// 验证 Stop 优雅停机将运行中的比对任务置为 interrupted。
	stopEntered := make(chan struct{})
	svcStop := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return now },
		HashFileFunc: func(hctx context.Context, _ string) (transfer.FileHashResult, error) {
			close(stopEntered)
			<-hctx.Done()
			return transfer.FileHashResult{}, hctx.Err()
		},
	})
	runStop, err := svcStop.Start(ctx, StartInput{AccountID: "acc-ctl", LocalRoot: srcDir})
	if err != nil {
		t.Fatalf("Start for Stop test failed: %v", err)
	}
	<-stopEntered
	svcStop.Stop(ctx)
	stopped, err := svcStop.GetRun(ctx, runStop.ID)
	if err != nil || stopped.Status != StatusInterrupted {
		t.Fatalf("expected interrupted status after Stop, got %+v err=%v", stopped, err)
	}
}
