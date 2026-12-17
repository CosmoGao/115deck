package storage

import (
	"context"
	"errors"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

func setupStorageTestDB(t *testing.T) *db.DB {
	t.Helper()
	ctx := context.Background()
	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "storage_test.db"))
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		_ = d.Close()
		t.Fatalf("migrate test db: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func seedAccount(t *testing.T, d *db.DB, accountID string) {
	t.Helper()
	ts := "2026-06-01T00:00:00Z"
	if _, err := d.ExecContext(context.Background(), `
		INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES (?, 'Storage Test', ?, ?)`, accountID, ts, ts); err != nil {
		t.Fatalf("seed account %s: %v", accountID, err)
	}
}

type seedNode struct {
	id       string
	fid      string
	pid      string
	name     string
	isDir    bool
	size     int64
	sha1     string
	pickCode string
	updated  *string
	relPath  string
}

func seedTreeNodes(t *testing.T, d *db.DB, accountID string, nodes []seedNode) {
	t.Helper()
	ts := "2026-07-01T00:00:00Z"
	for _, n := range nodes {
		isDirInt := 0
		if n.isDir {
			isDirInt = 1
		}
		var upd any
		if n.updated != nil {
			upd = *n.updated
		}
		if _, err := d.ExecContext(context.Background(), `
			INSERT INTO remote_tree_cache (
				id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code,
				remote_updated_at, cached_at, snapshot_id, rel_path
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
			n.id, accountID, n.fid, n.pid, n.name, isDirInt, n.size, n.sha1, n.pickCode, upd, ts, n.relPath,
		); err != nil {
			t.Fatalf("seed remote_tree_cache %s: %v", n.id, err)
		}
	}
}

func strPtr(s string) *string { return &s }

func assertApprox(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s mismatch: got %.8f, want %.8f", label, got, want)
	}
}

func TestOverviewAndDuplicatesPaginationSearchAndZeroByteFilter(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-1")

	// 插入一条未完成快照与一条已完成快照，验证 Overview 仅返回最新已完成快照。
	if _, err := d.ExecContext(context.Background(), `
		INSERT INTO tree_snapshots (id, account_id, root_cid, mode_requested, strategy_used, channel_used, status, page_size, started_at, finished_at, updated_at)
		VALUES
			('snap-done', 'acc-1', '0', 'auto', 'paged_bfs', 'openapi', 'completed', 1000, '2026-06-30T10:00:00Z', '2026-06-30T10:05:00Z', '2026-06-30T10:05:00Z'),
			('snap-running', 'acc-1', '0', 'auto', 'paged_bfs', 'cookie', 'running', 1000, '2026-07-01T00:00:00Z', NULL, '2026-07-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed tree_snapshots: %v", err)
	}

	upd := "2026-06-20T08:00:00Z"
	// 刻意将 rel_path 留空，测试父链回溯。
	seedTreeNodes(t, d, "acc-1", []seedNode{
		{id: "n1", fid: "d-movies", pid: "0", name: "Movies", isDir: true},
		{id: "n2", fid: "d-backup", pid: "0", name: "Backup", isDir: true},
		// 重复组 A：3 份各 1000B（大小写混合 SHA1 验证规范化），可回收 = 2000B
		{id: "n3", fid: "f-a1", pid: "d-movies", name: "film.mkv", size: 1000, sha1: "aaaa1111", pickCode: "pc-a1", updated: strPtr(upd)},
		{id: "n4", fid: "f-a2", pid: "d-backup", name: "film_copy.mkv", size: 1000, sha1: "AAAA1111", pickCode: "pc-a2", updated: strPtr(upd)},
		{id: "n5", fid: "f-a3", pid: "0", name: "root_film.mkv", size: 1000, sha1: "AaAa1111", pickCode: "pc-a3", updated: strPtr(upd)},
		// 重复组 B：2 份各 500B，可回收 = 500B
		{id: "n6", fid: "f-b1", pid: "d-movies", name: "poster.jpg", size: 500, sha1: "BBBB2222", pickCode: "pc-b1"},
		{id: "n7", fid: "f-b2", pid: "d-backup", name: "poster_old.jpg", size: 500, sha1: "BBBB2222", pickCode: "pc-b2"},
		// 0 字节同 SHA1 空文件：默认 min_size=1 必须排除，不计入重复组！
		{id: "n8", fid: "f-z1", pid: "0", name: "empty1.txt", size: 0, sha1: "DA39A3EE", pickCode: "pc-z1"},
		{id: "n9", fid: "f-z2", pid: "0", name: "empty2.txt", size: 0, sha1: "DA39A3EE", pickCode: "pc-z2"},
		// 缺失 SHA1 文件：不计入重复组
		{id: "n10", fid: "f-nosha", pid: "0", name: "nosha.bin", size: 300, sha1: "", pickCode: "pc-ns"},
		// 唯一文件
		{id: "n11", fid: "f-uniq", pid: "d-movies", name: "unique.mp4", size: 700, sha1: "CCCC3333", pickCode: "pc-u1"},
	})

	svc := NewService(ServiceConfig{DB: d})

	ov, err := svc.Overview(context.Background(), OverviewQuery{AccountID: "acc-1"})
	if err != nil {
		t.Fatalf("Overview failed: %v", err)
	}
	if ov.SnapshotID != "snap-done" || ov.StrategyUsed != "paged_bfs" || ov.ChannelUsed != "openapi" || ov.SnapshotFinishedAt == nil {
		t.Fatalf("unexpected snapshot metadata in Overview: %+v", ov)
	}
	// 文件总数 = 9，目录总数 = 2，总容量 = 3*1000 + 2*500 + 300 + 700 = 5000
	if ov.TotalFiles != 9 || ov.TotalDirs != 2 || ov.TotalBytes != 5000 {
		t.Fatalf("unexpected tree totals: %+v", ov)
	}
	// 重复组 = 2（A、B），重复文件 = 5（3+2），可回收 = 2000 + 500 = 2500
	if ov.DuplicateGroups != 2 || ov.DuplicateFiles != 5 || ov.ReclaimableBytes != 2500 {
		t.Fatalf("unexpected duplicate summary: %+v", ov)
	}

	// 验证 ListDuplicates 排序与父链回溯 rel_path。
	page1, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{
		AccountID: "acc-1",
		Page:      1,
		PageSize:  1,
	})
	if err != nil {
		t.Fatalf("ListDuplicates page1 failed: %v", err)
	}
	if page1.TotalGroups != 2 || page1.TotalReclaimableBytes != 2500 || len(page1.Groups) != 1 {
		t.Fatalf("unexpected page1 meta: %+v", page1)
	}
	gA := page1.Groups[0]
	if gA.SHA1 != "AAAA1111" || gA.CopyCount != 3 || gA.FileSize != 1000 || gA.ReclaimableBytes != 2000 {
		t.Fatalf("expected group A first, got %+v", gA)
	}
	gotPaths := []string{gA.Copies[0].RelPath, gA.Copies[1].RelPath, gA.Copies[2].RelPath}
	wantPaths := []string{"Backup/film_copy.mkv", "Movies/film.mkv", "root_film.mkv"}
	for i := range wantPaths {
		if gotPaths[i] != wantPaths[i] {
			t.Fatalf("copy rel_path[%d] mismatch: got %q, want %q", i, gotPaths[i], wantPaths[i])
		}
	}

	// 验证分页第 2 页与超页安全返回空数组。
	page2, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-1", Page: 2, PageSize: 1})
	if err != nil || len(page2.Groups) != 1 || page2.Groups[0].SHA1 != "BBBB2222" {
		t.Fatalf("unexpected page2: %+v err=%v", page2, err)
	}
	page3, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-1", Page: 3, PageSize: 1})
	if err != nil || page3.Groups == nil || len(page3.Groups) != 0 {
		t.Fatalf("expected non-nil empty page3, got %+v err=%v", page3, err)
	}

	// 验证关键词搜索（大小写不敏感，匹配任意副本路径）与 min_size 过滤。
	searched, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-1", Search: "POSTER"})
	if err != nil || searched.TotalGroups != 1 || searched.Groups[0].SHA1 != "BBBB2222" {
		t.Fatalf("unexpected search result: %+v err=%v", searched, err)
	}
	bigOnly, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-1", MinSize: 800})
	if err != nil || bigOnly.TotalGroups != 1 || bigOnly.Groups[0].SHA1 != "AAAA1111" {
		t.Fatalf("unexpected min_size result: %+v err=%v", bigOnly, err)
	}

	// 缺少 account_id 返回 ErrInvalidInput。
	if _, err := svc.Overview(context.Background(), OverviewQuery{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for empty account_id, got %v", err)
	}
}

func TestTopDirsBottomUpAggregationAndDrillDown(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-dirs")

	// 构造 4 层嵌套目录树（总容量 = 1000 + 500 + 200 + 300 = 2000B）：
	// Movies (cid=10): direct 200B + 4K (cid=11): direct 1500B => total 1700B (files=3, dirs=1)
	// Photos (cid=20): direct 0 + 2025 (cid=21): direct 0 + Trip (cid=22): direct 300B => total 300B (files=1, dirs=2)
	seedTreeNodes(t, d, "acc-dirs", []seedNode{
		{id: "1", fid: "10", pid: "0", name: "Movies", isDir: true},
		{id: "2", fid: "11", pid: "10", name: "4K", isDir: true},
		{id: "3", fid: "101", pid: "11", name: "a.mkv", size: 1000, sha1: "S1"},
		{id: "4", fid: "102", pid: "11", name: "b.mkv", size: 500, sha1: "S2"},
		{id: "5", fid: "103", pid: "10", name: "trailer.mp4", size: 200, sha1: "S3"},
		{id: "6", fid: "20", pid: "0", name: "Photos", isDir: true},
		{id: "7", fid: "21", pid: "20", name: "2025", isDir: true},
		{id: "8", fid: "22", pid: "21", name: "Trip", isDir: true},
		{id: "9", fid: "201", pid: "22", name: "p.jpg", size: 300, sha1: "S4"},
	})

	svc := NewService(ServiceConfig{DB: d})

	// 默认 max_depth=2：覆盖深度 1 与 2（不含深度 3 的 Photos/2025/Trip）。
	top, err := svc.TopDirs(context.Background(), TopDirsQuery{AccountID: "acc-dirs"})
	if err != nil {
		t.Fatalf("TopDirs failed: %v", err)
	}
	if top.ScopeTotalBytes != 2000 || top.MaxDepth != 2 || len(top.Dirs) != 4 {
		t.Fatalf("unexpected TopDirs header/len: %+v", top)
	}
	if top.Dirs[0].RelPath != "Movies" || top.Dirs[0].TotalBytes != 1700 || top.Dirs[0].DirectBytes != 200 || top.Dirs[0].FileCount != 3 || top.Dirs[0].DirCount != 1 {
		t.Fatalf("unexpected Movies agg: %+v", top.Dirs[0])
	}
	assertApprox(t, "Movies share_ratio", top.Dirs[0].ShareRatio, 1700.0/2000.0)

	if top.Dirs[1].RelPath != "Movies/4K" || top.Dirs[1].TotalBytes != 1500 || top.Dirs[1].DirectBytes != 1500 || top.Dirs[1].Depth != 2 {
		t.Fatalf("unexpected Movies/4K agg: %+v", top.Dirs[1])
	}
	if top.Dirs[2].RelPath != "Photos" || top.Dirs[2].TotalBytes != 300 || top.Dirs[2].DirCount != 2 {
		t.Fatalf("unexpected Photos agg: %+v", top.Dirs[2])
	}
	if top.Dirs[3].RelPath != "Photos/2025" || top.Dirs[3].TotalBytes != 300 || top.Dirs[3].DirCount != 1 {
		t.Fatalf("unexpected Photos/2025 agg: %+v", top.Dirs[3])
	}

	// 下钻至 Photos（parent_cid="20"），max_depth=2 应展示 Photos/2025 (depth=1) 与 Photos/2025/Trip (depth=2)。
	drill, err := svc.TopDirs(context.Background(), TopDirsQuery{
		AccountID: "acc-dirs",
		RootCID:   "0",
		ParentCID: "20",
		MaxDepth:  2,
	})
	if err != nil {
		t.Fatalf("TopDirs drill-down failed: %v", err)
	}
	if drill.ParentRelPath != "Photos" || drill.ParentTotalBytes != 300 || drill.ScopeTotalBytes != 2000 || len(drill.Dirs) != 2 {
		t.Fatalf("unexpected drill-down result: %+v", drill)
	}
	if drill.Dirs[0].RelPath != "Photos/2025" || drill.Dirs[0].Depth != 1 || drill.Dirs[1].RelPath != "Photos/2025/Trip" || drill.Dirs[1].Depth != 2 {
		t.Fatalf("unexpected drill-down dirs: %+v", drill.Dirs)
	}
	assertApprox(t, "Trip share_ratio vs root_cid", drill.Dirs[1].ShareRatio, 300.0/2000.0)

	// max_depth=1 + limit=1 裁剪验证。
	limited, err := svc.TopDirs(context.Background(), TopDirsQuery{
		AccountID: "acc-dirs",
		MaxDepth:  1,
		Limit:     1,
	})
	if err != nil || len(limited.Dirs) != 1 || limited.Dirs[0].RelPath != "Movies" {
		t.Fatalf("unexpected limited TopDirs: %+v err=%v", limited, err)
	}

	// 越界下钻（parent_cid 不在 root_cid 子树中）安全返回空列表。
	outOfScope, err := svc.TopDirs(context.Background(), TopDirsQuery{
		AccountID: "acc-dirs",
		RootCID:   "10",
		ParentCID: "20",
	})
	if err != nil || len(outOfScope.Dirs) != 0 {
		t.Fatalf("expected empty dirs for out-of-scope parent_cid, got %+v err=%v", outOfScope, err)
	}
}

func TestTypeBreakdownAllSevenCategoriesAndExtensions(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-types")

	// 覆盖全部 7 大文件类别，总容量 = 1000B 便于精确断言占比。
	seedTreeNodes(t, d, "acc-types", []seedNode{
		{id: "t1", fid: "f1", pid: "0", name: "movie.MKV", size: 300},
		{id: "t2", fid: "f2", pid: "0", name: "bluray.iso_bd", size: 100}, // video
		{id: "t3", fid: "f3", pid: "0", name: "song.flac", size: 150},     // audio
		{id: "t4", fid: "f4", pid: "0", name: "shot.Cr2", size: 120},      // image
		{id: "t5", fid: "f5", pid: "0", name: "pack.7z", size: 100},       // archive
		{id: "t6", fid: "f6", pid: "0", name: "manual.PDF", size: 80},     // document
		{id: "t7", fid: "f7", pid: "0", name: "ubuntu.iso", size: 90},     // disk_image
		{id: "t8", fid: "f8", pid: "0", name: "Makefile", size: 40},       // other (no ext)
		{id: "t9", fid: "f9", pid: "0", name: ".gitignore", size: 20},     // other (leading dot only)
	})

	svc := NewService(ServiceConfig{DB: d})
	res, err := svc.TypeBreakdown(context.Background(), TypeBreakdownQuery{AccountID: "acc-types", ExtLimit: 5})
	if err != nil {
		t.Fatalf("TypeBreakdown failed: %v", err)
	}
	if res.TotalFiles != 9 || res.TotalBytes != 1000 || len(res.Categories) != 7 || len(res.Extensions) != 5 {
		t.Fatalf("unexpected TypeBreakdown summary: %+v", res)
	}

	byCat := make(map[string]CategoryUsage, len(res.Categories))
	for _, c := range res.Categories {
		byCat[c.Category] = c
	}
	wantCats := map[string]struct {
		count int64
		bytes int64
	}{
		CategoryVideo:     {2, 400},
		CategoryAudio:     {1, 150},
		CategoryImage:     {1, 120},
		CategoryArchive:   {1, 100},
		CategoryDiskImage: {1, 90},
		CategoryDocument:  {1, 80},
		CategoryOther:     {2, 60},
	}
	for cat, want := range wantCats {
		got, ok := byCat[cat]
		if !ok {
			t.Fatalf("missing category %q", cat)
		}
		if got.FileCount != want.count || got.TotalBytes != want.bytes {
			t.Fatalf("category %q mismatch: got %+v, want %+v", cat, got, want)
		}
		assertApprox(t, "category "+cat+" ratio", got.ShareRatio, float64(want.bytes)/1000.0)
	}

	// 验证 Top-N 扩展名按容量降序排列，且最大项为 mkv (300B)。
	if res.Extensions[0].Ext != "mkv" || res.Extensions[0].Category != CategoryVideo || res.Extensions[0].TotalBytes != 300 {
		t.Fatalf("unexpected top extension: %+v", res.Extensions[0])
	}
}

func TestTemperatureBreakdownSixOrderedBucketsWithInjectedClock(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-temp")

	refNow := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	fmtTS := func(tm time.Time) *string {
		s := tm.UTC().Format(time.RFC3339)
		return &s
	}

	unixRecent := strconv.FormatInt(refNow.Add(-5*dayDuration).Unix(), 10)
	// 覆盖 6 个冷热桶的精确边界点，总容量 = 1000B。
	seedTreeNodes(t, d, "acc-temp", []seedNode{
		// hot_30d (<= 30d): 100 + 100 = 200B
		{id: "b1", fid: "f1", pid: "0", name: "just_now.bin", size: 100, updated: strPtr(unixRecent)},
		{id: "b2", fid: "f2", pid: "0", name: "exact_30d.bin", size: 100, updated: fmtTS(refNow.Add(-30 * dayDuration))},
		// warm_90d (30-90d): 150 + 50 = 200B
		{id: "b3", fid: "f3", pid: "0", name: "over_30d.bin", size: 150, updated: fmtTS(refNow.Add(-30*dayDuration - time.Second))},
		{id: "b4", fid: "f4", pid: "0", name: "exact_90d.bin", size: 50, updated: fmtTS(refNow.Add(-90 * dayDuration))},
		// cool_1y (90-365d): 100 + 100 = 200B
		{id: "b5", fid: "f5", pid: "0", name: "over_90d.bin", size: 100, updated: fmtTS(refNow.Add(-90*dayDuration - time.Second))},
		{id: "b6", fid: "f6", pid: "0", name: "exact_1y.bin", size: 100, updated: fmtTS(refNow.Add(-365 * dayDuration))},
		// cold_3y (1-3y): 150B
		{id: "b7", fid: "f7", pid: "0", name: "exact_3y.bin", size: 150, updated: fmtTS(refNow.Add(-3 * 365 * dayDuration))},
		// archive_3y_plus (> 3y): 150B
		{id: "b8", fid: "f8", pid: "0", name: "over_3y.bin", size: 150, updated: fmtTS(refNow.Add(-3*365*dayDuration - time.Second))},
		// unknown (NULL / 无效字符串 / Unix 0): 40 + 30 + 30 = 100B
		{id: "b9", fid: "f9", pid: "0", name: "null_ts.bin", size: 40, updated: nil},
		{id: "b10", fid: "f10", pid: "0", name: "bad_ts.bin", size: 30, updated: strPtr("not-a-timestamp")},
		{id: "b11", fid: "f11", pid: "0", name: "epoch_zero.bin", size: 30, updated: strPtr("1970-01-01T00:00:00Z")},
	})

	svc := NewService(ServiceConfig{
		DB:    d,
		Clock: func() time.Time { return refNow },
	})

	res, err := svc.TemperatureBreakdown(context.Background(), TemperatureQuery{AccountID: "acc-temp"})
	if err != nil {
		t.Fatalf("TemperatureBreakdown failed: %v", err)
	}
	if res.TotalFiles != 11 || res.TotalBytes != 1000 || len(res.Buckets) != 6 || !res.ReferenceAt.Equal(refNow) {
		t.Fatalf("unexpected TemperatureBreakdown header: %+v", res)
	}

	wantOrder := []struct {
		bucket string
		count  int64
		bytes  int64
	}{
		{BucketHot30d, 2, 200},
		{BucketWarm90d, 2, 200},
		{BucketCool1y, 2, 200},
		{BucketCold3y, 1, 150},
		{BucketArchive3yPlus, 1, 150},
		{BucketUnknown, 3, 100},
	}
	for i, w := range wantOrder {
		got := res.Buckets[i]
		if got.Bucket != w.bucket || got.FileCount != w.count || got.TotalBytes != w.bytes || got.Label == "" {
			t.Fatalf("bucket[%d] mismatch: got %+v, want %+v", i, got, w)
		}
		assertApprox(t, "bucket "+w.bucket+" ratio", got.ShareRatio, float64(w.bytes)/1000.0)
	}
}

func TestEmptySnapshotLegacyOrphanFallbackAndCycleGuard(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-empty")
	seedAccount(t, d, "acc-legacy")

	svc := NewService(ServiceConfig{DB: d})

	// 1. 空快照场景：所有 5 项接口均正常返回零值与非 nil 空切片。
	ov, err := svc.Overview(context.Background(), OverviewQuery{AccountID: "acc-empty"})
	if err != nil || ov.TotalFiles != 0 || ov.TotalBytes != 0 || ov.SnapshotID != "" {
		t.Fatalf("unexpected empty Overview: %+v err=%v", ov, err)
	}
	dups, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-empty"})
	if err != nil || dups.Groups == nil || len(dups.Groups) != 0 {
		t.Fatalf("unexpected empty ListDuplicates: %+v err=%v", dups, err)
	}
	dirs, err := svc.TopDirs(context.Background(), TopDirsQuery{AccountID: "acc-empty"})
	if err != nil || dirs.Dirs == nil || len(dirs.Dirs) != 0 {
		t.Fatalf("unexpected empty TopDirs: %+v err=%v", dirs, err)
	}
	typesRes, err := svc.TypeBreakdown(context.Background(), TypeBreakdownQuery{AccountID: "acc-empty"})
	if err != nil || len(typesRes.Categories) != 7 || typesRes.Extensions == nil || len(typesRes.Extensions) != 0 {
		t.Fatalf("unexpected empty TypeBreakdown: %+v err=%v", typesRes, err)
	}
	tempRes, err := svc.TemperatureBreakdown(context.Background(), TemperatureQuery{AccountID: "acc-empty"})
	if err != nil || len(tempRes.Buckets) != 6 || tempRes.TotalFiles != 0 {
		t.Fatalf("unexpected empty TemperatureBreakdown: %+v err=%v", tempRes, err)
	}

	// 2. 遗留 v0.1 断链缓存（父目录 cid=100 未入库且 rel_path 为空）+ 循环引用防护。
	seedTreeNodes(t, d, "acc-legacy", []seedNode{
		{id: "l1", fid: "rf-1", pid: "100", name: "legacy.mp4", size: 4096, sha1: "LEG1", relPath: ""},
		{id: "l2", fid: "rf-2", pid: "100", name: "legacy_copy.mp4", size: 4096, sha1: "LEG1", relPath: ""},
		{id: "c1", fid: "cyc-1", pid: "cyc-2", name: "loop1", isDir: true},
		{id: "c2", fid: "cyc-2", pid: "cyc-1", name: "loop2", isDir: true},
	})

	legacyOv, err := svc.Overview(context.Background(), OverviewQuery{AccountID: "acc-legacy"})
	if err != nil {
		t.Fatalf("legacy Overview failed: %v", err)
	}
	if legacyOv.TotalFiles != 2 || legacyOv.TotalBytes != 8192 || legacyOv.DuplicateGroups != 1 || legacyOv.ReclaimableBytes != 4096 {
		t.Fatalf("unexpected legacy Overview: %+v", legacyOv)
	}
}

// TestStoragePackageCloudReadOnlyRedline 静态 AST 守卫：
// 确认 internal/insights/storage 严禁依赖 internal/provider（零网络请求、严守云端只读审计红线）。
func TestStoragePackageCloudReadOnlyRedline(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read storage package dir: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, de := range entries {
		name := de.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, "/internal/provider") || p == "net/http" {
				t.Errorf("forbidden network/provider import %q in read-only storage package file %s", p, name)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("expected non-test go files in storage package")
	}
}

func TestSubtreeScopingAndPerQueryClockOverride(t *testing.T) {
	d := setupStorageTestDB(t)
	seedAccount(t, d, "acc-sub")

	tRecent := "2026-06-25T00:00:00Z"
	tOld := "2022-01-01T00:00:00Z"
	seedTreeNodes(t, d, "acc-sub", []seedNode{
		{id: "s1", fid: "dir-a", pid: "0", name: "ScopeA", isDir: true},
		{id: "s2", fid: "dir-b", pid: "0", name: "ScopeB", isDir: true},
		{id: "s3", fid: "fa-1", pid: "dir-a", name: "clip.mp4", size: 600, sha1: "SAME1", updated: strPtr(tRecent)},
		{id: "s4", fid: "fa-2", pid: "dir-a", name: "clip_copy.mp4", size: 600, sha1: "SAME1", updated: strPtr(tOld)},
		// ScopeB 里有一份同样 SHA1 的文件，但限定 root_cid="dir-a" 时绝不能计入。
		{id: "s5", fid: "fb-1", pid: "dir-b", name: "outside.mp4", size: 600, sha1: "SAME1", updated: strPtr(tRecent)},
	})

	svc := NewService(ServiceConfig{DB: d})

	ov, err := svc.Overview(context.Background(), OverviewQuery{AccountID: "acc-sub", RootCID: "dir-a"})
	if err != nil {
		t.Fatalf("scoped Overview failed: %v", err)
	}
	if ov.TotalFiles != 2 || ov.TotalBytes != 1200 || ov.DuplicateGroups != 1 || ov.DuplicateFiles != 2 || ov.ReclaimableBytes != 600 {
		t.Fatalf("unexpected scoped Overview: %+v", ov)
	}

	dups, err := svc.ListDuplicates(context.Background(), DuplicatesQuery{AccountID: "acc-sub", RootCID: "dir-a"})
	if err != nil || dups.TotalGroups != 1 || dups.Groups[0].CopyCount != 2 {
		t.Fatalf("unexpected scoped duplicates: %+v err=%v", dups, err)
	}

	overrideNow := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	temp, err := svc.TemperatureBreakdown(context.Background(), TemperatureQuery{
		AccountID: "acc-sub",
		RootCID:   "dir-a",
		Now:       overrideNow,
	})
	if err != nil {
		t.Fatalf("scoped TemperatureBreakdown failed: %v", err)
	}
	if temp.TotalFiles != 2 || temp.Buckets[0].FileCount != 1 || temp.Buckets[4].FileCount != 1 {
		t.Fatalf("unexpected scoped TemperatureBreakdown: %+v", temp)
	}
}
