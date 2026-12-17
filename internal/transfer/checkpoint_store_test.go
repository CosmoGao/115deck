package transfer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

func openTestDBWithFileIndex(t *testing.T, fileIndexIDs ...string) *db.DB {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate sqlite db: %v", err)
	}

	now := "2026-01-01T00:00:00.000000000Z"
	if _, err := database.ExecContext(ctx, `
		INSERT INTO accounts (id, name, created_at, updated_at) VALUES ('acc-1', 'test-account', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, created_at, updated_at)
		VALUES ('job-1', 'acc-1', 'test-job', '/sources/demo', ?, ?)
	`, now, now); err != nil {
		t.Fatalf("insert sync_job: %v", err)
	}
	for _, id := range fileIndexIDs {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, updated_at)
			VALUES (?, 'job-1', ?, 1048576, 1, ?)
		`, id, "videos/"+id+".mkv", now); err != nil {
			t.Fatalf("insert local_file_index %q: %v", id, err)
		}
	}
	return database
}

func TestSQLiteCheckpointStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	database := openTestDBWithFileIndex(t, "fi-1", "fi-2")

	currentTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	store := NewSQLiteCheckpointStore(database).WithClock(func() time.Time { return currentTime })

	match := CheckpointMatch{
		Bucket:    "mock-bucket",
		ObjectKey: "uploads/video.mkv",
		Endpoint:  "https://oss-cn-shenzhen.aliyuncs.com/",
		FileSize:  5 * MiB,
		FullSHA1:  "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	}

	// 初始查询不存在。
	got, err := store.GetValid(ctx, "fi-1", match)
	if err != nil || got != nil {
		t.Fatalf("expected (nil, nil), got (%+v, %v)", got, err)
	}

	// 保存断点并逐片追加 ETag（故意乱序与重复追加）。
	err = store.Save(ctx, &UploadCheckpoint{
		FileIndexID: "fi-1",
		UploadID:    "upload-001",
		Bucket:      "mock-bucket",
		ObjectKey:   "uploads/video.mkv",
		Endpoint:    "https://oss-cn-shenzhen.aliyuncs.com",
		PartSize:    1 * MiB,
		FileSize:    5 * MiB,
		FullSHA1:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ExpiresAt:   currentTime.Add(2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	if err := store.AppendPart(ctx, "fi-1", UploadedPart{PartNumber: 2, ETag: `"etag-2"`, Size: MiB}, currentTime.Add(2*time.Hour)); err != nil {
		t.Fatalf("AppendPart 2 failed: %v", err)
	}
	if err := store.AppendPart(ctx, "fi-1", UploadedPart{PartNumber: 1, ETag: `"etag-1"`, Size: MiB}, currentTime.Add(2*time.Hour)); err != nil {
		t.Fatalf("AppendPart 1 failed: %v", err)
	}
	// 重复写入 Part 2 应覆盖去重且维持升序。
	if err := store.AppendPart(ctx, "fi-1", UploadedPart{PartNumber: 2, ETag: `"etag-2-updated"`, Size: MiB}, currentTime.Add(3*time.Hour)); err != nil {
		t.Fatalf("AppendPart 2 update failed: %v", err)
	}

	got, err = store.GetValid(ctx, "fi-1", match)
	if err != nil || got == nil {
		t.Fatalf("GetValid failed: got=%+v err=%v", got, err)
	}
	if got.UploadID != "upload-001" || len(got.UploadedParts) != 2 {
		t.Fatalf("unexpected checkpoint: %+v", got)
	}
	if got.UploadedParts[0].PartNumber != 1 || got.UploadedParts[1].PartNumber != 2 || got.UploadedParts[1].ETag != `"etag-2-updated"` {
		t.Fatalf("unexpected sorted parts: %+v", got.UploadedParts)
	}

	// 目标不一致（SHA-1 变更）应自动清理旧断点并返回 nil。
	mismatch := match
	mismatch.FullSHA1 = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	got, err = store.GetValid(ctx, "fi-1", mismatch)
	if err != nil || got != nil {
		t.Fatalf("expected mismatch to return (nil, nil), got (%+v, %v)", got, err)
	}
	// 确认记录已被原子删除。
	var count int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(1) FROM upload_checkpoints WHERE file_index_id = 'fi-1'`).Scan(&count); err != nil {
		t.Fatalf("count checkpoints: %v", err)
	}
	if count != 0 {
		t.Fatalf("expected mismatched checkpoint to be deleted, remaining=%d", count)
	}

	// 测试过期自动清理与 DeleteExpired。
	if err := store.Save(ctx, &UploadCheckpoint{
		FileIndexID: "fi-1",
		UploadID:    "upload-exp",
		Bucket:      "mock-bucket",
		ObjectKey:   "uploads/video.mkv",
		PartSize:    MiB,
		FileSize:    5 * MiB,
		ExpiresAt:   currentTime.Add(30 * time.Minute),
	}); err != nil {
		t.Fatalf("Save fi-1 failed: %v", err)
	}
	if err := store.Save(ctx, &UploadCheckpoint{
		FileIndexID: "fi-2",
		UploadID:    "upload-fresh",
		Bucket:      "mock-bucket",
		ObjectKey:   "uploads/other.mkv",
		PartSize:    MiB,
		FileSize:    5 * MiB,
		ExpiresAt:   currentTime.Add(4 * time.Hour),
	}); err != nil {
		t.Fatalf("Save fi-2 failed: %v", err)
	}

	// 推进时钟 1 小时：fi-1 过期，fi-2 仍有效。
	currentTime = currentTime.Add(1 * time.Hour)
	deleted, err := store.DeleteExpired(ctx)
	if err != nil {
		t.Fatalf("DeleteExpired failed: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("expected 1 expired checkpoint deleted, got %d", deleted)
	}

	got, err = store.GetValid(ctx, "fi-2", CheckpointMatch{
		Bucket:    "mock-bucket",
		ObjectKey: "uploads/other.mkv",
		FileSize:  5 * MiB,
	})
	if err != nil || got == nil || got.UploadID != "upload-fresh" {
		t.Fatalf("expected fi-2 still valid, got (%+v, %v)", got, err)
	}

	// 写入损坏 JSON 时 GetValid 必须自动清理。
	if _, err := database.ExecContext(ctx, `UPDATE upload_checkpoints SET uploaded_parts_json = '{bad-json' WHERE file_index_id = 'fi-2'`); err != nil {
		t.Fatalf("corrupt checkpoint: %v", err)
	}
	got, err = store.GetValid(ctx, "fi-2", CheckpointMatch{
		Bucket:    "mock-bucket",
		ObjectKey: "uploads/other.mkv",
		FileSize:  5 * MiB,
	})
	if err != nil || got != nil {
		t.Fatalf("expected corrupted checkpoint to be cleaned and return (nil, nil), got (%+v, %v)", got, err)
	}
}
