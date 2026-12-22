package db

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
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
	if ver != 4 {
		t.Fatalf("expected schema version == 4, got %d", ver)
	}

	// 校验 001_init.sql + 002_insights.sql + 003_v03_tasks.sql + 004_v04_fileops.sql 全部核心表已创建。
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
		"tree_snapshots",
		"tree_snapshot_queue",
		"compare_runs",
		"compare_items",
		"naming_audit_runs",
		"naming_audit_items",
		"patrol_schedules",
		"patrol_runs",
		"download_tasks",
		"download_items",
		"offline_tasks",
		"cloud_fileops_policies", "api_key_fileops_grants", "fileops_plans",
		"fileops_plan_dirs", "fileops_plan_items",
	}
	for _, tbl := range expectedTables {
		var name string
		err := d.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl).Scan(&name)
		if err != nil {
			t.Fatalf("expected table %q to exist: %v", tbl, err)
		}
	}

	// 校验 003 与 004 全部索引已创建（含 api_keys 补齐索引）。
	expectedIndexes := []string{
		"idx_download_tasks_account_created",
		"idx_download_tasks_status",
		"idx_download_items_queue",
		"idx_download_items_status",
		"idx_offline_tasks_account_submitted",
		"idx_offline_tasks_account_infohash",
		"idx_offline_tasks_status",
		"idx_api_keys_active",
		"idx_api_key_fileops_grants_account", "idx_fileops_plans_account_created",
		"idx_fileops_plans_status", "idx_fileops_plans_preview_idempotency",
		"idx_fileops_plans_execute_idempotency", "idx_fileops_plan_items_plan_seq",
		"idx_fileops_plan_items_plan_status",
	}
	for _, idx := range expectedIndexes {
		var name string
		err := d.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name)
		if err != nil {
			t.Fatalf("expected index %q to exist: %v", idx, err)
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

func TestForwardUpgradeV01ToV04PreservesAllDataAndEnforcesConstraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v01_to_v04.db")

	d, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer func() { _ = d.Close() }()

	// 1. 仅按 001_init.sql 初始化模拟的 v0.1 存量数据库，并写入 schema_migrations version=1。
	sql001, err := fs.ReadFile(migrationFiles, "migrations/001_init.sql")
	if err != nil {
		t.Fatalf("read embedded 001_init.sql: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := d.ExecContext(ctx, string(sql001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, applied_at)
		VALUES (1, '001_init.sql', '2026-06-01T00:00:00Z')`); err != nil {
		t.Fatalf("record v0.1 migration: %v", err)
	}

	verBefore, err := d.SchemaVersion(ctx)
	if err != nil || verBefore != 1 {
		t.Fatalf("expected v0.1 schema version == 1, got %d err=%v", verBefore, err)
	}

	// 2. 插入完整的 v0.1 存量业务数据：账号、凭据、同步任务、本地索引与远端树缓存。
	ts := "2026-06-01T01:00:00Z"
	v01Seeds := []string{
		`INSERT INTO accounts (id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback, status, space_total, space_used, created_at, updated_at)
		 VALUES ('acc-v01', 'Family NAS', '10086', '999001', 'openapi_preferred', 1, 'active_openapi', 1000000, 250000, '` + ts + `', '` + ts + `')`,
		`INSERT INTO auth_credentials (id, account_id, auth_type, client_channel, encrypted_payload, token_version, created_at, updated_at)
		 VALUES ('cred-v01', 'acc-v01', 'openapi', '', 'v1:encrypted-blob', 3, '` + ts + `', '` + ts + `')`,
		`INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, remote_path_display, conflict_policy, created_at, updated_at)
		 VALUES ('job-v01', 'acc-v01', 'Photos Backup', '/sources/photos', '100', '/Photos', 'skip_and_record', '` + ts + `', '` + ts + `')`,
		`INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state, remote_file_id, updated_at)
		 VALUES ('idx-v01', 'job-v01', '2026/sample.jpg', 4096, 1700000000000, 'PRE111', 'FULL222', 'synced', 'rf-101', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-v01', 'acc-v01', 'rf-101', '100', 'sample.jpg', 0, 4096, 'FULL222', 'pc-101', '` + ts + `', '` + ts + `')`,
	}
	for _, stmt := range v01Seeds {
		if _, err := d.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v0.1 fixture failed: %v\nsql: %s", err, stmt)
		}
	}

	// 3. 执行前向迁移升级至 v0.4（并重复执行验证幂等性）。
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("upgrade Migrate (001 -> 004) failed: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("repeated Migrate after upgrade must be idempotent, got: %v", err)
	}

	verAfter, err := d.SchemaVersion(ctx)
	if err != nil || verAfter != 4 {
		t.Fatalf("expected upgraded schema version == 4, got %d err=%v", verAfter, err)
	}

	// 4. 断言全部既有 v0.1 数据完整保留无损，且 remote_tree_cache 新列带空字符串默认值。
	var (
		accName       string
		credVer       int
		jobRoot       string
		idxSHA1       string
		rtcName       string
		rtcSnapshotID string
		rtcRelPath    string
	)
	if err := d.QueryRowContext(ctx, `SELECT name FROM accounts WHERE id = 'acc-v01'`).Scan(&accName); err != nil || accName != "Family NAS" {
		t.Fatalf("account lost or corrupted after migration: %q err=%v", accName, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT token_version FROM auth_credentials WHERE id = 'cred-v01'`).Scan(&credVer); err != nil || credVer != 3 {
		t.Fatalf("auth_credentials lost or corrupted: %d err=%v", credVer, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT local_root FROM sync_jobs WHERE id = 'job-v01'`).Scan(&jobRoot); err != nil || jobRoot != "/sources/photos" {
		t.Fatalf("sync_jobs lost or corrupted: %q err=%v", jobRoot, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT full_sha1 FROM local_file_index WHERE id = 'idx-v01'`).Scan(&idxSHA1); err != nil || idxSHA1 != "FULL222" {
		t.Fatalf("local_file_index lost or corrupted: %q err=%v", idxSHA1, err)
	}
	if err := d.QueryRowContext(ctx, `SELECT name, snapshot_id, rel_path FROM remote_tree_cache WHERE id = 'rtc-v01'`).Scan(&rtcName, &rtcSnapshotID, &rtcRelPath); err != nil {
		t.Fatalf("remote_tree_cache query failed after migration: %v", err)
	}
	if rtcName != "sample.jpg" || rtcSnapshotID != "" || rtcRelPath != "" {
		t.Fatalf("unexpected remote_tree_cache row after migration: name=%q snapshot_id=%q rel_path=%q", rtcName, rtcSnapshotID, rtcRelPath)
	}

	// 5. 验证 v0.1 风格插入 remote_tree_cache（省略 snapshot_id/rel_path）依然向后兼容。
	if _, err := d.ExecContext(ctx, `
		INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, cached_at)
		VALUES ('rtc-compat', 'acc-v01', 'rf-102', '100', 'compat.bin', 0, 128, 'AAAA', 'pc-102', ?)`, ts); err != nil {
		t.Fatalf("v0.1 compatible remote_tree_cache insert failed: %v", err)
	}

	// 6. 验证 002_insights.sql 全部新表的外键、UNIQUE 与 CHECK 约束生效。
	// 6a. tree_snapshots 约束与合法写入
	badSnapshots := []string{
		`INSERT INTO tree_snapshots (id, account_id, mode_requested, started_at, updated_at) VALUES ('s-bad-fk', 'no-such-acc', 'auto', '` + ts + `', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, mode_requested, started_at, updated_at) VALUES ('s-bad-mode', 'acc-v01', 'invalid_mode', '` + ts + `', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, strategy_used, started_at, updated_at) VALUES ('s-bad-strat', 'acc-v01', 'unknown_strat', '` + ts + `', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, status, started_at, updated_at) VALUES ('s-bad-status', 'acc-v01', 'unknown', '` + ts + `', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, page_size, started_at, updated_at) VALUES ('s-bad-ps-low', 'acc-v01', 10, '` + ts + `', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, page_size, started_at, updated_at) VALUES ('s-bad-ps-high', 'acc-v01', 1200, '` + ts + `', '` + ts + `')`,
	}
	for _, stmt := range badSnapshots {
		if _, err := d.ExecContext(ctx, stmt); err == nil {
			t.Fatalf("expected constraint error for invalid tree_snapshots insert: %s", stmt)
		}
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO tree_snapshots (id, account_id, root_cid, mode_requested, strategy_used, channel_used, status, page_size, started_at, updated_at)
		VALUES ('snap-1', 'acc-v01', '0', 'auto', 'paged_bfs', 'openapi', 'running', 1000, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid tree_snapshots insert failed: %v", err)
	}

	// 6b. tree_snapshot_queue UNIQUE + CHECK + CASCADE
	if _, err := d.ExecContext(ctx, `
		INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at)
		VALUES ('snap-1', '0', '', 0, 'pending', ?)`, ts); err != nil {
		t.Fatalf("valid tree_snapshot_queue insert failed: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, dir_rel_path, next_offset, state, updated_at)
		VALUES ('snap-1', '0', '', 0, 'pending', ?)`, ts); err == nil {
		t.Fatalf("expected UNIQUE(snapshot_id, dir_cid) violation")
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO tree_snapshot_queue (snapshot_id, dir_cid, state, updated_at)
		VALUES ('snap-1', '99', 'bad_state', ?)`, ts); err == nil {
		t.Fatalf("expected CHECK violation on tree_snapshot_queue.state")
	}

	// 6c. compare_runs & compare_items 五分类 CHECK
	if _, err := d.ExecContext(ctx, `
		INSERT INTO compare_runs (id, account_id, snapshot_id, sync_job_id, local_root, source_mount_status, source_writable_warning, status, started_at, updated_at)
		VALUES ('cmp-1', 'acc-v01', 'snap-1', 'job-v01', '/sources/photos', 'ro', 0, 'completed', ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid compare_runs insert failed: %v", err)
	}
	for _, cat := range []string{"matched", "local_only", "remote_only", "conflict_sha1", "moved_or_renamed"} {
		if _, err := d.ExecContext(ctx, `
			INSERT INTO compare_items (run_id, category, rel_path) VALUES ('cmp-1', ?, ?)`, cat, "a/"+cat+".bin"); err != nil {
			t.Fatalf("valid compare_items category %q insert failed: %v", cat, err)
		}
	}
	if _, err := d.ExecContext(ctx, `INSERT INTO compare_items (run_id, category, rel_path) VALUES ('cmp-1', 'invalid_cat', 'a.bin')`); err == nil {
		t.Fatalf("expected CHECK violation on compare_items.category")
	}

	// 6d. naming_audit_runs & naming_audit_items CHECK
	if _, err := d.ExecContext(ctx, `
		INSERT INTO naming_audit_runs (id, source_type, local_root, source_mount_status, status, started_at, updated_at)
		VALUES ('nam-bad', 'invalid_source', '/sources/photos', 'ro', 'pending', ?, ?)`, ts, ts); err == nil {
		t.Fatalf("expected CHECK violation on naming_audit_runs.source_type")
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO naming_audit_runs (id, source_type, account_id, local_root, source_mount_status, status, started_at, updated_at)
		VALUES ('nam-1', 'local', NULL, '/sources/photos', 'ro', 'completed', ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid local naming_audit_runs insert failed: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO naming_audit_items (run_id, rel_path, name, severity, rule_codes_json, proposed_rel_path, fixable)
		VALUES ('nam-1', 'bad ', 'bad ', 'error', '["leading_trailing_space"]', 'bad', 1)`); err != nil {
		t.Fatalf("valid naming_audit_items insert failed: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO naming_audit_items (run_id, rel_path, name, severity)
		VALUES ('nam-1', 'x', 'x', 'critical')`); err == nil {
		t.Fatalf("expected CHECK violation on naming_audit_items.severity")
	}

	// 6e. patrol_schedules & patrol_runs CHECK
	if _, err := d.ExecContext(ctx, `
		INSERT INTO patrol_schedules (id, account_id, name, schedule_cron, snapshot_mode, created_at, updated_at)
		VALUES ('pat-bad', 'acc-v01', 'Weekly', '0 3 * * 0', 'bad_mode', ?, ?)`, ts, ts); err == nil {
		t.Fatalf("expected CHECK violation on patrol_schedules.snapshot_mode")
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO patrol_schedules (id, account_id, name, schedule_cron, snapshot_mode, run_compare, run_naming_audit, run_storage_insights, notify_on_complete, notify_only_on_issues, created_at, updated_at)
		VALUES ('pat-1', 'acc-v01', 'Weekly Patrol', '0 3 * * 0', 'auto', 1, 1, 1, 1, 0, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid patrol_schedules insert failed: %v", err)
	}
	if _, err := d.ExecContext(ctx, `
		INSERT INTO patrol_runs (id, schedule_id, account_id, trigger_type, status, snapshot_id, compare_run_id, naming_run_id, total_files, reclaimable_bytes, duplicate_groups, local_only_count, conflict_count, naming_issue_count, summary_json, started_at, updated_at)
		VALUES ('prun-1', 'pat-1', 'acc-v01', 'cron', 'completed', 'snap-1', 'cmp-1', 'nam-1', 120, 40960, 3, 5, 1, 2, '{"ok":true}', ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid patrol_runs insert failed: %v", err)
	}

	// 6f. 验证级联删除（删除 tree_snapshots 时自动清空 tree_snapshot_queue，compare_runs.snapshot_id 置 NULL）
	if _, err := d.ExecContext(ctx, `DELETE FROM tree_snapshots WHERE id = 'snap-1'`); err != nil {
		t.Fatalf("delete tree_snapshots failed: %v", err)
	}
	var queueCount int
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM tree_snapshot_queue WHERE snapshot_id = 'snap-1'`).Scan(&queueCount); err != nil || queueCount != 0 {
		t.Fatalf("expected tree_snapshot_queue cascaded delete, got count=%d err=%v", queueCount, err)
	}
	var cmpSnapID *string
	if err := d.QueryRowContext(ctx, `SELECT snapshot_id FROM compare_runs WHERE id = 'cmp-1'`).Scan(&cmpSnapID); err != nil || cmpSnapID != nil {
		t.Fatalf("expected compare_runs.snapshot_id SET NULL after snapshot delete, got %v err=%v", cmpSnapID, err)
	}
}

func TestForwardUpgradeV01ToV04FullFixtureAndReopen(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_full_v01.db")

	// 1. 以真实 001_init.sql 构造全表预置数据的 v0.1 数据库（schema_migrations version=1）。
	d1, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v0.1 db failed: %v", err)
	}
	sql001, err := fs.ReadFile(migrationFiles, "migrations/001_init.sql")
	if err != nil {
		t.Fatalf("read 001_init.sql: %v", err)
	}
	if _, err := d1.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := d1.ExecContext(ctx, string(sql001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := d1.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, applied_at)
		VALUES (1, '001_init.sql', '2026-06-01T00:00:00Z')`); err != nil {
		t.Fatalf("record v0.1 migration: %v", err)
	}

	ts := "2026-06-01T01:00:00Z"
	fullV01Seeds := []string{
		`INSERT INTO admin_users (id, username, password_hash, created_at, updated_at)
		 VALUES ('adm-1', 'v01admin', '$argon2id$v=19$m=65536,t=3,p=2$c2FsdA$aGFzaA', '` + ts + `', '` + ts + `')`,
		`INSERT INTO sessions (id, user_id, token_hash, expires_at, created_at, last_seen_at)
		 VALUES ('sess-1', 'adm-1', 'tokhash-v01', '2099-01-01T00:00:00Z', '` + ts + `', '` + ts + `')`,
		`INSERT INTO accounts (id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback, status, space_total, space_used, created_at, updated_at)
		 VALUES ('acc-full', 'Home NAS', '10086', '987654321', 'openapi_preferred', 1, 'active_openapi', 2000000, 500000, '` + ts + `', '` + ts + `')`,
		`INSERT INTO auth_credentials (id, account_id, auth_type, client_channel, encrypted_payload, token_version, created_at, updated_at)
		 VALUES ('cred-oa', 'acc-full', 'openapi', '', 'v1:oa-blob', 5, '` + ts + `', '` + ts + `')`,
		`INSERT INTO auth_credentials (id, account_id, auth_type, client_channel, encrypted_payload, token_version, created_at, updated_at)
		 VALUES ('cred-ck', 'acc-full', 'cookie', 'alipaymini', 'v1:ck-blob', 1, '` + ts + `', '` + ts + `')`,
		`INSERT INTO sync_jobs (id, account_id, name, local_root, remote_cid, remote_path_display, conflict_policy, created_at, updated_at)
		 VALUES ('job-full', 'acc-full', 'Archive Backup', '/sources/archive', '0', '/', 'skip_and_record', '` + ts + `', '` + ts + `')`,
		`INSERT INTO sync_runs (id, job_id, trigger_type, auth_channel_used, status, scanned_files, uploaded_rapid, bytes_uploaded, started_at, finished_at)
		 VALUES ('run-full', 'job-full', 'manual', 'openapi', 'completed', 2, 2, 8192, '` + ts + `', '` + ts + `')`,
		`INSERT INTO local_file_index (id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state, remote_file_id, updated_at)
		 VALUES ('idx-full-1', 'job-full', 'Archive/clip.mp4', 4096, 1700000000000, 'PRE1', 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'synced', 'rf-1', '` + ts + `')`,
		`INSERT INTO upload_checkpoints (id, file_index_id, oss_upload_id, bucket, object_key, endpoint, part_size, file_size, full_sha1, uploaded_parts_json, expires_at, created_at, updated_at)
		 VALUES ('cp-1', 'idx-full-1', 'up-1', 'bkt', 'obj', 'ep', 10485760, 4096, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', '[]', '2099-01-01T00:00:00Z', '` + ts + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-dir', 'acc-full', 'd-1', '0', 'Archive', 1, 0, '', 'pc-d1', '` + ts + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-f1', 'acc-full', 'rf-1', 'd-1', 'clip.mp4', 0, 4096, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'pc-1', '` + ts + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-f2', 'acc-full', 'rf-2', '0', 'clip_copy.mp4', 0, 4096, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'pc-2', '` + ts + `', '` + ts + `')`,
		`INSERT INTO remote_tree_cache (id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at)
		 VALUES ('rtc-orphan', 'acc-full', 'rf-3', '999999', 'trailing_space .txt ', 0, 128, 'BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB', 'pc-3', '2020-01-01T00:00:00Z', '` + ts + `')`,
		`INSERT INTO notification_channels (id, name, channel_type, enabled, encrypted_config, events_json, created_at, updated_at)
		 VALUES ('ch-1', 'Feishu Ops', 'feishu', 1, 'v1:ch-blob', '["auth_expired"]', '` + ts + `', '` + ts + `')`,
		`INSERT INTO audit_events (id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at)
		 VALUES ('aud-1', 'acc-full', 'job-full', 'run-full', 'sync', 'info', 'sync.completed', 'ok', '{}', '` + ts + `')`,
		`INSERT INTO app_settings (key, value_json, updated_at)
		 VALUES ('global_settings', '{"theme":"dark"}', '` + ts + `')`,
	}
	for _, stmt := range fullV01Seeds {
		if _, err := d1.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v0.1 full fixture failed: %v\nsql: %s", err, stmt)
		}
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("close v0.1 db: %v", err)
	}

	// 2. 模拟 v0.4 容器冷启动打开既有 v0.1 库并自动迁移至 schema_version = 4。
	d2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db for v0.4 upgrade: %v", err)
	}
	if err := d2.Migrate(ctx); err != nil {
		t.Fatalf("v0.4 Migrate failed: %v", err)
	}
	if ver, err := d2.SchemaVersion(ctx); err != nil || ver != 4 {
		t.Fatalf("expected schema_version == 4 after upgrade, got %d err=%v", ver, err)
	}
	if err := d2.Close(); err != nil {
		t.Fatalf("close upgraded db: %v", err)
	}

	// 3. 模拟容器二次重启：重新打开并再次执行 Migrate，验证幂等且全表记录 100% 无损。
	d3, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db after restart: %v", err)
	}
	defer func() { _ = d3.Close() }()
	if err := d3.Migrate(ctx); err != nil {
		t.Fatalf("post-restart Migrate failed: %v", err)
	}

	expectedCounts := map[string]int{
		"admin_users":           1,
		"sessions":              1,
		"accounts":              1,
		"auth_credentials":      2,
		"sync_jobs":             1,
		"sync_runs":             1,
		"local_file_index":      1,
		"upload_checkpoints":    1,
		"remote_tree_cache":     4,
		"notification_channels": 1,
		"audit_events":          1,
		"app_settings":          1,
		"schema_migrations":     4,
	}
	for table, want := range expectedCounts {
		var got int
		if err := d3.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&got); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("table %s row count after v0.1->v0.2 upgrade+restart = %d, want %d", table, got, want)
		}
	}

	// 校验 remote_tree_cache 所有历史行均拥有空默认值的新列 snapshot_id / rel_path。
	var nonEmptyDefaults int
	if err := d3.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM remote_tree_cache WHERE snapshot_id <> '' OR rel_path <> ''`).Scan(&nonEmptyDefaults); err != nil {
		t.Fatalf("check remote_tree_cache defaults: %v", err)
	}
	if nonEmptyDefaults != 0 {
		t.Fatalf("expected all migrated v0.1 remote_tree_cache rows to default to empty snapshot_id/rel_path, got %d", nonEmptyDefaults)
	}
}

func TestForwardUpgradeV02ToV04PreservesAllDataAndEnforcesV03Constraints(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade_v02_to_v04.db")

	// 1. 以真实 001_init.sql + 002_insights.sql 构造 v0.2 存量数据库（schema_version=2）。
	d1, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open v0.2 db failed: %v", err)
	}
	sql001, err := fs.ReadFile(migrationFiles, "migrations/001_init.sql")
	if err != nil {
		t.Fatalf("read 001_init.sql: %v", err)
	}
	sql002, err := fs.ReadFile(migrationFiles, "migrations/002_insights.sql")
	if err != nil {
		t.Fatalf("read 002_insights.sql: %v", err)
	}
	if _, err := d1.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := d1.ExecContext(ctx, string(sql001)); err != nil {
		t.Fatalf("apply 001_init.sql: %v", err)
	}
	if _, err := d1.ExecContext(ctx, string(sql002)); err != nil {
		t.Fatalf("apply 002_insights.sql: %v", err)
	}
	if _, err := d1.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, applied_at) VALUES
			(1, '001_init.sql', '2026-06-01T00:00:00Z'),
			(2, '002_insights.sql', '2026-09-01T00:00:00Z')`); err != nil {
		t.Fatalf("record v0.2 migrations: %v", err)
	}

	ts := "2026-09-01T01:00:00Z"
	v02Seeds := []string{
		`INSERT INTO accounts (id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback, status, space_total, space_used, created_at, updated_at)
		 VALUES ('acc-v02', 'NAS v02', '20086', '999002', 'openapi_preferred', 1, 'active_openapi', 5000000, 1000000, '` + ts + `', '` + ts + `')`,
		`INSERT INTO api_keys (id, name, key_prefix, key_hash, scopes_json, created_at)
		 VALUES ('key-v02', 'Legacy Read Key', 'dk_live_legacy01', 'hash-v02-key', '["read"]', '` + ts + `')`,
		`INSERT INTO tree_snapshots (id, account_id, root_cid, mode_requested, strategy_used, channel_used, status, page_size, started_at, updated_at)
		 VALUES ('snap-v02', 'acc-v02', '0', 'auto', 'paged_bfs', 'openapi', 'completed', 1000, '` + ts + `', '` + ts + `')`,
		`INSERT INTO compare_runs (id, account_id, snapshot_id, local_root, source_mount_status, source_writable_warning, status, remote_only_count, started_at, updated_at)
		 VALUES ('cmp-v02', 'acc-v02', 'snap-v02', '/sources/media', 'ro', 0, 'completed', 1, '` + ts + `', '` + ts + `')`,
		`INSERT INTO compare_items (run_id, category, rel_path, remote_path, remote_size, remote_sha1, remote_file_id, remote_pick_code)
		 VALUES ('cmp-v02', 'remote_only', 'movies/demo.mkv', '/movies/demo.mkv', 8192, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'rf-201', 'pc-201')`,
	}
	for _, stmt := range v02Seeds {
		if _, err := d1.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed v0.2 fixture failed: %v\nsql: %s", err, stmt)
		}
	}
	if ver, err := d1.SchemaVersion(ctx); err != nil || ver != 2 {
		t.Fatalf("expected v0.2 schema_version == 2, got %d err=%v", ver, err)
	}
	if err := d1.Close(); err != nil {
		t.Fatalf("close v0.2 db: %v", err)
	}

	// 2. 重新打开并自动前向迁移至 v0.4（schema_version == 4），重复执行保持幂等。
	d2, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen db for v0.4 upgrade: %v", err)
	}
	defer func() { _ = d2.Close() }()
	if err := d2.Migrate(ctx); err != nil {
		t.Fatalf("upgrade Migrate (002 -> 004) failed: %v", err)
	}
	if err := d2.Migrate(ctx); err != nil {
		t.Fatalf("repeated Migrate (v0.4) must be idempotent: %v", err)
	}
	if ver, err := d2.SchemaVersion(ctx); err != nil || ver != 4 {
		t.Fatalf("expected upgraded schema_version == 4, got %d err=%v", ver, err)
	}

	// 3. 断言所有 v0.2 既有表记录（含 api_keys 与 compare_runs/items）100% 无损保留。
	var cmpRemoteOnly int
	if err := d2.QueryRowContext(ctx, `SELECT remote_only_count FROM compare_runs WHERE id = 'cmp-v02'`).Scan(&cmpRemoteOnly); err != nil || cmpRemoteOnly != 1 {
		t.Fatalf("v0.2 compare_runs corrupted after upgrade: count=%d err=%v", cmpRemoteOnly, err)
	}
	var keyName string
	if err := d2.QueryRowContext(ctx, `SELECT name FROM api_keys WHERE id = 'key-v02'`).Scan(&keyName); err != nil || keyName != "Legacy Read Key" {
		t.Fatalf("v0.2 api_keys corrupted after upgrade: name=%q err=%v", keyName, err)
	}

	// 4. 验证 download_tasks 约束：严禁 overwrite，拒绝非法 source_type / concurrency / status / FK。
	badDownloadTasks := []string{
		`INSERT INTO download_tasks (id, account_id, name, source_type, conflict_policy, created_at, updated_at) VALUES ('dl-overwrite', 'acc-v02', 'bad', 'file', 'overwrite', '` + ts + `', '` + ts + `')`,
		`INSERT INTO download_tasks (id, account_id, name, source_type, created_at, updated_at) VALUES ('dl-bad-src', 'acc-v02', 'bad', 'unknown', '` + ts + `', '` + ts + `')`,
		`INSERT INTO download_tasks (id, account_id, name, source_type, concurrency, created_at, updated_at) VALUES ('dl-bad-c0', 'acc-v02', 'bad', 'file', 0, '` + ts + `', '` + ts + `')`,
		`INSERT INTO download_tasks (id, account_id, name, source_type, concurrency, created_at, updated_at) VALUES ('dl-bad-c5', 'acc-v02', 'bad', 'file', 5, '` + ts + `', '` + ts + `')`,
		`INSERT INTO download_tasks (id, account_id, name, source_type, status, created_at, updated_at) VALUES ('dl-bad-st', 'acc-v02', 'bad', 'file', 'bogus', '` + ts + `', '` + ts + `')`,
		`INSERT INTO download_tasks (id, account_id, name, source_type, created_at, updated_at) VALUES ('dl-bad-fk', 'missing-acc', 'bad', 'file', '` + ts + `', '` + ts + `')`,
	}
	for _, stmt := range badDownloadTasks {
		if _, err := d2.ExecContext(ctx, stmt); err == nil {
			t.Fatalf("expected constraint violation for download_tasks insert: %s", stmt)
		}
	}

	// 合法写入 download_tasks（含 rename_with_suffix 与联动 compare_run_id）。
	if _, err := d2.ExecContext(ctx, `
		INSERT INTO download_tasks (id, account_id, name, source_type, compare_run_id, dest_subdir, conflict_policy, concurrency, status, created_at, updated_at)
		VALUES ('dl-1', 'acc-v02', 'Fill Remote Only', 'compare_remote_only', 'cmp-v02', 'batch-1', 'rename_with_suffix', 2, 'pending', ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid download_tasks insert failed: %v", err)
	}

	// 5. 验证 download_items 约束：UNIQUE(task_id, rel_path)、status CHECK 与 CASCADE 删除。
	if _, err := d2.ExecContext(ctx, `
		INSERT INTO download_items (id, task_id, account_id, remote_file_id, remote_pick_code, remote_path, file_name, rel_path, expected_size, expected_sha1, status, created_at, updated_at)
		VALUES ('dli-1', 'dl-1', 'acc-v02', 'rf-201', 'pc-201', '/movies/demo.mkv', 'demo.mkv', 'movies/demo.mkv', 8192, 'AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'pending', ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid download_items insert failed: %v", err)
	}
	if _, err := d2.ExecContext(ctx, `
		INSERT INTO download_items (id, task_id, account_id, remote_pick_code, file_name, rel_path, created_at, updated_at)
		VALUES ('dli-dup', 'dl-1', 'acc-v02', 'pc-201', 'demo.mkv', 'movies/demo.mkv', ?, ?)`, ts, ts); err == nil {
		t.Fatalf("expected UNIQUE(task_id, rel_path) violation on download_items")
	}
	if _, err := d2.ExecContext(ctx, `
		INSERT INTO download_items (id, task_id, account_id, remote_pick_code, file_name, rel_path, status, created_at, updated_at)
		VALUES ('dli-bad-st', 'dl-1', 'acc-v02', 'pc-202', 'b.mkv', 'b.mkv', 'overwritten', ?, ?)`, ts, ts); err == nil {
		t.Fatalf("expected CHECK violation on download_items.status")
	}

	// 验证 compare_runs 删除时 download_tasks.compare_run_id 自动 ON DELETE SET NULL。
	if _, err := d2.ExecContext(ctx, `DELETE FROM compare_runs WHERE id = 'cmp-v02'`); err != nil {
		t.Fatalf("delete compare_runs failed: %v", err)
	}
	var cmpID *string
	if err := d2.QueryRowContext(ctx, `SELECT compare_run_id FROM download_tasks WHERE id = 'dl-1'`).Scan(&cmpID); err != nil || cmpID != nil {
		t.Fatalf("expected download_tasks.compare_run_id SET NULL after compare_runs delete, got %v err=%v", cmpID, err)
	}

	// 验证 download_tasks 删除时 download_items 自动 ON DELETE CASCADE。
	if _, err := d2.ExecContext(ctx, `DELETE FROM download_tasks WHERE id = 'dl-1'`); err != nil {
		t.Fatalf("delete download_tasks failed: %v", err)
	}
	var itemCount int
	if err := d2.QueryRowContext(ctx, `SELECT COUNT(*) FROM download_items WHERE task_id = 'dl-1'`).Scan(&itemCount); err != nil || itemCount != 0 {
		t.Fatalf("expected download_items cascaded delete, got count=%d err=%v", itemCount, err)
	}

	// 6. 验证 offline_tasks 约束：status、progress_percent [0,100]、notify_sent IN (0,1)、FK。
	badOfflineTasks := []string{
		`INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, status, submitted_at, updated_at) VALUES ('off-bad-st', 'acc-v02', 'magnet:?xt=urn:btih:abc', 'h1', 'deleted', '` + ts + `', '` + ts + `')`,
		`INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, progress_percent, submitted_at, updated_at) VALUES ('off-bad-p1', 'acc-v02', 'magnet:?xt=urn:btih:abc', 'h2', -1, '` + ts + `', '` + ts + `')`,
		`INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, progress_percent, submitted_at, updated_at) VALUES ('off-bad-p2', 'acc-v02', 'magnet:?xt=urn:btih:abc', 'h3', 100.5, '` + ts + `', '` + ts + `')`,
		`INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, notify_sent, submitted_at, updated_at) VALUES ('off-bad-ns', 'acc-v02', 'magnet:?xt=urn:btih:abc', 'h4', 2, '` + ts + `', '` + ts + `')`,
		`INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, submitted_at, updated_at) VALUES ('off-bad-fk', 'missing-acc', 'magnet:?xt=urn:btih:abc', 'h5', '` + ts + `', '` + ts + `')`,
	}
	for _, stmt := range badOfflineTasks {
		if _, err := d2.ExecContext(ctx, stmt); err == nil {
			t.Fatalf("expected constraint violation for offline_tasks insert: %s", stmt)
		}
	}
	if _, err := d2.ExecContext(ctx, `
		INSERT INTO offline_tasks (id, account_id, source_url_masked, source_url_hash, url_scheme, target_cid, target_path_display, remote_info_hash, status, progress_percent, channel_used, notify_sent, submitted_at, updated_at)
		VALUES ('off-1', 'acc-v02', 'magnet:?xt=urn:btih:0123456789abcdef', 'sha256-hash', 'magnet', '0', '/', '0123456789abcdef', 'downloading', 42.5, 'openapi', 0, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("valid offline_tasks insert failed: %v", err)
	}
}

func TestForwardUpgradeV03ToV04FileOps(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "upgrade.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := d.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	check := func(query string, want int) {
		t.Helper()
		var n int
		if err := d.QueryRowContext(ctx, query).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: got %d want %d err=%v", query, n, want, err)
		}
	}
	exec("CREATE TABLE schema_migrations(version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)")
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version > 3 {
			break
		}
		exec(m.sql)
		exec("INSERT INTO schema_migrations VALUES(?,?,CURRENT_TIMESTAMP)", m.version, m.name)
	}
	check("SELECT max(version) FROM schema_migrations", 3)
	exec(`INSERT INTO accounts(id,name,created_at,updated_at) VALUES('a','demo','t','t');
    INSERT INTO api_keys(id,name,key_prefix,key_hash,scopes_json,created_at) VALUES('k','demo','demo','mock','["read","operate"]','t');
    INSERT INTO tree_snapshots(id,account_id,root_cid,mode_requested,strategy_used,status,started_at,updated_at)
      VALUES('s','a','0','auto','paged_bfs','completed','t','t');
    INSERT INTO compare_runs(id,account_id,snapshot_id,local_root,status,started_at,updated_at)
      VALUES('c','a','s','demo','completed','t','t');
    INSERT INTO download_tasks(id,account_id,name,source_type,created_at,updated_at) VALUES('d','a','demo','file','t','t');
    INSERT INTO download_items(id,task_id,account_id,remote_pick_code,file_name,rel_path,downloaded_bytes,created_at,updated_at)
      VALUES('i','d','a','demo','clip.mkv','clip.mkv',42,'t','t');
    INSERT INTO offline_tasks(id,account_id,source_url_masked,source_url_hash,progress_percent,submitted_at,updated_at)
      VALUES('o','a','demo','mock',75,'t','t')`)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check("SELECT max(version) FROM schema_migrations", 4)
	check(`SELECT count(*) FROM api_keys WHERE id='k' AND key_hash='mock' AND scopes_json='["read","operate"]'`, 1)
	check("SELECT downloaded_bytes FROM download_items WHERE id='i' AND task_id='d'", 42)
	check("SELECT progress_percent FROM offline_tasks WHERE id='o' AND account_id='a'", 75)
	check("SELECT count(*) FROM api_key_fileops_grants", 0)
	check("SELECT count(*) FROM cloud_fileops_policies", 0)
	exec(`INSERT INTO cloud_fileops_policies(account_id,updated_at) VALUES('a','t');
    INSERT INTO api_key_fileops_grants(api_key_id,account_id,created_at,updated_at) VALUES('k','a','t','t');
    INSERT INTO fileops_plans(id,account_id,compare_run_id,actor_kind,plan_digest,channel_planned,expires_at,created_at,updated_at)
      VALUES('p','a','c','admin','digest','openapi','t','t','t'),('q','a',NULL,'admin','digest','cookie','t','t','t');
    INSERT INTO fileops_plan_dirs(id,plan_id,seq,root_cid,rel_dir,dir_name,updated_at) VALUES('dir','p',1,'7','demo','demo','t');
    INSERT INTO fileops_plan_items(id,plan_id,seq,action,updated_at) VALUES('item','p',1,'move_and_rename','t')`)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	check("SELECT count(*) FROM schema_migrations", 4)
	check("SELECT max_batch_items FROM cloud_fileops_policies WHERE enabled=0 AND allow_recycle=0 AND allowed_root_cids_json='[]' AND allowed_actions_json='[]'", 200)
	check("SELECT count(*) FROM fileops_plans WHERE status='previewed' AND has_recycle=0", 2)
	check("SELECT count(*) FROM fileops_plan_items WHERE status='planned' AND step_state='pending' AND attempts=0", 1)
	for _, q := range []string{
		"UPDATE cloud_fileops_policies SET enabled=2",
		"UPDATE cloud_fileops_policies SET allow_recycle=-1",
		"UPDATE cloud_fileops_policies SET max_batch_items=0",
		"UPDATE cloud_fileops_policies SET max_batch_items=2001",
		"UPDATE api_key_fileops_grants SET account_id='bad'",
		"UPDATE api_key_fileops_grants SET api_key_id='bad'",
		"UPDATE fileops_plans SET account_id='bad'",
		"UPDATE fileops_plans SET status='bad'",
		"UPDATE fileops_plans SET has_recycle=2",
		"UPDATE fileops_plans SET failed_count=-1",
		"UPDATE fileops_plans SET preview_idempotency_key='same'",
		"UPDATE fileops_plans SET execute_idempotency_key='same'",
		"UPDATE fileops_plan_dirs SET status='bad'",
		"UPDATE fileops_plan_dirs SET plan_id='bad'",
		"INSERT INTO fileops_plan_dirs(id,plan_id,seq,root_cid,rel_dir,dir_name,updated_at) VALUES('dir2','p',2,'7','demo','demo','t')",
		"UPDATE fileops_plan_items SET plan_id='bad'",
		"UPDATE fileops_plan_items SET action='purge'",
		"UPDATE fileops_plan_items SET status='bad'",
		"UPDATE fileops_plan_items SET is_dir=2",
		"UPDATE fileops_plan_items SET checksum_available=2",
		"UPDATE fileops_plan_items SET attempts=-1",
	} {
		if _, err := d.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "constraint") {
			t.Errorf("expected constraint: %s, got %v", q, err)
		}
	}
	exec("DELETE FROM compare_runs WHERE id='c'")
	check("SELECT count(*) FROM fileops_plans WHERE id='p' AND compare_run_id IS NULL", 1)
	exec("DELETE FROM api_keys WHERE id='k'")
	check("SELECT count(*) FROM api_key_fileops_grants", 0)
	exec("DELETE FROM accounts WHERE id='a'")
	for _, table := range []string{"cloud_fileops_policies", "fileops_plans", "fileops_plan_dirs", "fileops_plan_items"} {
		check("SELECT count(*) FROM "+table, 0)
	}
	check("SELECT count(*) FROM pragma_foreign_key_check", 0)
}
