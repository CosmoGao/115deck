package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenPragmasAndMigrateIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "115deck.db")

	d, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = d.Close() }()

	st, err := d.InspectPragmas(ctx)
	if err != nil {
		t.Fatalf("InspectPragmas failed: %v", err)
	}
	if st.JournalMode != "wal" {
		t.Fatalf("expected journal_mode=wal, got %q", st.JournalMode)
	}
	if !st.ForeignKeys {
		t.Fatalf("expected foreign_keys=ON")
	}
	if st.BusyTimeout != 5000 {
		t.Fatalf("expected busy_timeout=5000, got %d", st.BusyTimeout)
	}
	// SQLite PRAGMA synchronous: 2 = FULL
	if st.Synchronous != 2 {
		t.Fatalf("expected synchronous=2 (FULL), got %d", st.Synchronous)
	}

	// 首次迁移与重复执行必须幂等。
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate failed: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate (idempotency) failed: %v", err)
	}

	ver, err := d.SchemaVersion(ctx)
	if err != nil {
		t.Fatalf("SchemaVersion failed: %v", err)
	}
	if ver < 1 {
		t.Fatalf("expected schema version >= 1, got %d", ver)
	}

	// 校验 001_init.sql 全部 13 张核心表已创建。
	expectedTables := []string{
		"accounts",
		"auth_credentials",
		"sync_jobs",
		"sync_runs",
		"local_file_index",
		"upload_checkpoints",
		"remote_tree_cache",
		"notification_channels",
		"audit_events",
		"admin_users",
		"sessions",
		"api_keys",
		"app_settings",
		"schema_migrations",
	}
	for _, tbl := range expectedTables {
		var name string
		err := d.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}

	// 校验外键约束生效：向 auth_credentials 插入不存在的 account_id 必须报错。
	_, err = d.ExecContext(ctx, `
		INSERT INTO auth_credentials (id, account_id, auth_type, encrypted_payload, created_at, updated_at)
		VALUES ('cred-1', 'missing-account', 'openapi', 'v1:xxx', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')
	`)
	if err == nil {
		t.Fatalf("expected foreign key violation when inserting credential for nonexistent account")
	}

	// 校验 sync_jobs 强制只允许 skip_and_record 冲突策略（云端只增不删红线）。
	_, err = d.ExecContext(ctx, `
		INSERT INTO accounts (id, name, created_at, updated_at)
		VALUES ('acc-1', 'demo', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')
	`)
	if err != nil {
		t.Fatalf("insert account failed: %v", err)
	}
	_, err = d.ExecContext(ctx, `
		INSERT INTO sync_jobs (id, account_id, name, local_root, conflict_policy, created_at, updated_at)
		VALUES ('job-bad', 'acc-1', 'bad', '/sources/demo', 'overwrite', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')
	`)
	if err == nil {
		t.Fatalf("expected CHECK constraint error when conflict_policy != skip_and_record")
	}
}
