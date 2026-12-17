-- 115Deck v0.2 盘库治理数据库结构（前向迁移 002，严禁修改 001_init.sql）

-- 1. 前向扩展既有 remote_tree_cache（带默认值，100% 兼容 v0.1 sync/executor.go 写入）
ALTER TABLE remote_tree_cache ADD COLUMN snapshot_id TEXT NOT NULL DEFAULT '';
ALTER TABLE remote_tree_cache ADD COLUMN rel_path TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_remote_tree_cache_account_snapshot ON remote_tree_cache(account_id, snapshot_id);
CREATE INDEX idx_remote_tree_cache_account_relpath ON remote_tree_cache(account_id, rel_path);
CREATE INDEX idx_remote_tree_cache_account_dir_size ON remote_tree_cache(account_id, is_dir, size DESC);

-- 2. 云端目录树元数据快照批次表
CREATE TABLE tree_snapshots (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    root_cid TEXT NOT NULL DEFAULT '0',
    root_path_display TEXT NOT NULL DEFAULT '/',
    mode_requested TEXT NOT NULL DEFAULT 'auto'
        CHECK (mode_requested IN ('auto', 'export_dir', 'paged_bfs')),
    strategy_used TEXT NOT NULL DEFAULT 'paged_bfs'
        CHECK (strategy_used IN ('export_dir', 'paged_bfs', 'export_dir_fallback_bfs')),
    channel_used TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'paused', 'paused_risk', 'cancelled', 'completed', 'failed', 'interrupted')),
    page_size INTEGER NOT NULL DEFAULT 1000
        CHECK (page_size >= 50 AND page_size <= 1150),
    dirs_scanned INTEGER NOT NULL DEFAULT 0 CHECK (dirs_scanned >= 0),
    files_scanned INTEGER NOT NULL DEFAULT 0 CHECK (files_scanned >= 0),
    total_bytes INTEGER NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
    pending_dirs INTEGER NOT NULL DEFAULT 0 CHECK (pending_dirs >= 0),
    requests_made INTEGER NOT NULL DEFAULT 0 CHECK (requests_made >= 0),
    export_id TEXT NOT NULL DEFAULT '',
    cursor_json TEXT NOT NULL DEFAULT '{}',
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_tree_snapshots_account_started ON tree_snapshots(account_id, started_at DESC);
CREATE INDEX idx_tree_snapshots_account_root_status ON tree_snapshots(account_id, root_cid, status, finished_at DESC);
CREATE INDEX idx_tree_snapshots_status ON tree_snapshots(status);

-- 3. 云端目录树快照 O(1) 持久化断点续扫队列
CREATE TABLE tree_snapshot_queue (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    snapshot_id TEXT NOT NULL REFERENCES tree_snapshots(id) ON DELETE CASCADE,
    dir_cid TEXT NOT NULL,
    dir_rel_path TEXT NOT NULL DEFAULT '',
    next_offset INTEGER NOT NULL DEFAULT 0 CHECK (next_offset >= 0),
    state TEXT NOT NULL DEFAULT 'pending'
        CHECK (state IN ('pending', 'in_progress', 'done')),
    updated_at TEXT NOT NULL,
    UNIQUE(snapshot_id, dir_cid)
);

CREATE INDEX idx_tree_snapshot_queue_next ON tree_snapshot_queue(snapshot_id, state, id ASC);

-- 4. 本地 vs 云端零流量离线比对批次表与明细表
CREATE TABLE compare_runs (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    snapshot_id TEXT REFERENCES tree_snapshots(id) ON DELETE SET NULL,
    sync_job_id TEXT REFERENCES sync_jobs(id) ON DELETE SET NULL,
    local_root TEXT NOT NULL,
    source_mount_status TEXT NOT NULL DEFAULT 'unknown'
        CHECK (source_mount_status IN ('ro', 'rw', 'unknown')),
    source_writable_warning INTEGER NOT NULL DEFAULT 0
        CHECK (source_writable_warning IN (0, 1)),
    remote_cid TEXT NOT NULL DEFAULT '0',
    remote_path_display TEXT NOT NULL DEFAULT '/',
    verify_sha1 INTEGER NOT NULL DEFAULT 1 CHECK (verify_sha1 IN (0, 1)),
    exclude_rules_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'cancelled', 'completed', 'failed', 'interrupted')),
    local_files_scanned INTEGER NOT NULL DEFAULT 0 CHECK (local_files_scanned >= 0),
    remote_files_loaded INTEGER NOT NULL DEFAULT 0 CHECK (remote_files_loaded >= 0),
    matched_count INTEGER NOT NULL DEFAULT 0 CHECK (matched_count >= 0),
    matched_bytes INTEGER NOT NULL DEFAULT 0 CHECK (matched_bytes >= 0),
    local_only_count INTEGER NOT NULL DEFAULT 0 CHECK (local_only_count >= 0),
    local_only_bytes INTEGER NOT NULL DEFAULT 0 CHECK (local_only_bytes >= 0),
    remote_only_count INTEGER NOT NULL DEFAULT 0 CHECK (remote_only_count >= 0),
    remote_only_bytes INTEGER NOT NULL DEFAULT 0 CHECK (remote_only_bytes >= 0),
    conflict_sha1_count INTEGER NOT NULL DEFAULT 0 CHECK (conflict_sha1_count >= 0),
    conflict_sha1_bytes INTEGER NOT NULL DEFAULT 0 CHECK (conflict_sha1_bytes >= 0),
    moved_or_renamed_count INTEGER NOT NULL DEFAULT 0 CHECK (moved_or_renamed_count >= 0),
    moved_or_renamed_bytes INTEGER NOT NULL DEFAULT 0 CHECK (moved_or_renamed_bytes >= 0),
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_compare_runs_account_started ON compare_runs(account_id, started_at DESC);
CREATE INDEX idx_compare_runs_status ON compare_runs(status);

CREATE TABLE compare_items (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES compare_runs(id) ON DELETE CASCADE,
    category TEXT NOT NULL
        CHECK (category IN ('matched', 'local_only', 'remote_only', 'conflict_sha1', 'moved_or_renamed')),
    rel_path TEXT NOT NULL,
    remote_path TEXT NOT NULL DEFAULT '',
    local_size INTEGER NOT NULL DEFAULT 0 CHECK (local_size >= 0),
    remote_size INTEGER NOT NULL DEFAULT 0 CHECK (remote_size >= 0),
    local_sha1 TEXT NOT NULL DEFAULT '',
    remote_sha1 TEXT NOT NULL DEFAULT '',
    remote_file_id TEXT NOT NULL DEFAULT '',
    remote_pick_code TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_compare_items_run_category ON compare_items(run_id, category, id ASC);
CREATE INDEX idx_compare_items_run_path ON compare_items(run_id, rel_path);
CREATE INDEX idx_compare_items_run_size ON compare_items(run_id, local_size DESC, remote_size DESC);

-- 5. 115 命名兼容性深度体检批次表与明细表
CREATE TABLE naming_audit_runs (
    id TEXT PRIMARY KEY,
    source_type TEXT NOT NULL
        CHECK (source_type IN ('local', 'remote_snapshot')),
    account_id TEXT REFERENCES accounts(id) ON DELETE CASCADE,
    snapshot_id TEXT REFERENCES tree_snapshots(id) ON DELETE SET NULL,
    sync_job_id TEXT REFERENCES sync_jobs(id) ON DELETE SET NULL,
    local_root TEXT NOT NULL DEFAULT '',
    source_mount_status TEXT NOT NULL DEFAULT 'unknown'
        CHECK (source_mount_status IN ('ro', 'rw', 'unknown')),
    source_writable_warning INTEGER NOT NULL DEFAULT 0
        CHECK (source_writable_warning IN (0, 1)),
    remote_cid TEXT NOT NULL DEFAULT '0',
    remote_path_display TEXT NOT NULL DEFAULT '/',
    exclude_rules_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'cancelled', 'completed', 'failed', 'interrupted')),
    scanned_entries INTEGER NOT NULL DEFAULT 0 CHECK (scanned_entries >= 0),
    issue_count INTEGER NOT NULL DEFAULT 0 CHECK (issue_count >= 0),
    error_count INTEGER NOT NULL DEFAULT 0 CHECK (error_count >= 0),
    warning_count INTEGER NOT NULL DEFAULT 0 CHECK (warning_count >= 0),
    fixable_count INTEGER NOT NULL DEFAULT 0 CHECK (fixable_count >= 0),
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_naming_audit_runs_account_started ON naming_audit_runs(account_id, started_at DESC);
CREATE INDEX idx_naming_audit_runs_source_started ON naming_audit_runs(source_type, started_at DESC);
CREATE INDEX idx_naming_audit_runs_status ON naming_audit_runs(status);

CREATE TABLE naming_audit_items (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id TEXT NOT NULL REFERENCES naming_audit_runs(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    parent_rel_path TEXT NOT NULL DEFAULT '',
    name TEXT NOT NULL,
    is_dir INTEGER NOT NULL DEFAULT 0 CHECK (is_dir IN (0, 1)),
    severity TEXT NOT NULL CHECK (severity IN ('error', 'warning')),
    rule_codes_json TEXT NOT NULL DEFAULT '[]',
    reasons_json TEXT NOT NULL DEFAULT '[]',
    suggestion TEXT NOT NULL DEFAULT '',
    proposed_name TEXT NOT NULL DEFAULT '',
    proposed_rel_path TEXT NOT NULL DEFAULT '',
    fixable INTEGER NOT NULL DEFAULT 0 CHECK (fixable IN (0, 1)),
    remote_file_id TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_naming_audit_items_run_severity ON naming_audit_items(run_id, severity, id ASC);
CREATE INDEX idx_naming_audit_items_run_fixable ON naming_audit_items(run_id, fixable, id ASC);
CREATE INDEX idx_naming_audit_items_run_path ON naming_audit_items(run_id, rel_path);

-- 6. 定时盘库巡检计划表与执行记录表
CREATE TABLE patrol_schedules (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    schedule_cron TEXT NOT NULL,
    root_cid TEXT NOT NULL DEFAULT '0',
    root_path_display TEXT NOT NULL DEFAULT '/',
    snapshot_mode TEXT NOT NULL DEFAULT 'auto'
        CHECK (snapshot_mode IN ('auto', 'export_dir', 'paged_bfs')),
    sync_job_id TEXT REFERENCES sync_jobs(id) ON DELETE SET NULL,
    local_root TEXT NOT NULL DEFAULT '',
    exclude_rules_json TEXT NOT NULL DEFAULT '[]',
    run_compare INTEGER NOT NULL DEFAULT 1 CHECK (run_compare IN (0, 1)),
    run_naming_audit INTEGER NOT NULL DEFAULT 1 CHECK (run_naming_audit IN (0, 1)),
    run_storage_insights INTEGER NOT NULL DEFAULT 1 CHECK (run_storage_insights IN (0, 1)),
    notify_on_complete INTEGER NOT NULL DEFAULT 1 CHECK (notify_on_complete IN (0, 1)),
    notify_only_on_issues INTEGER NOT NULL DEFAULT 0 CHECK (notify_only_on_issues IN (0, 1)),
    last_run_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_patrol_schedules_account ON patrol_schedules(account_id);
CREATE INDEX idx_patrol_schedules_enabled ON patrol_schedules(enabled);

CREATE TABLE patrol_runs (
    id TEXT PRIMARY KEY,
    schedule_id TEXT NOT NULL REFERENCES patrol_schedules(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    trigger_type TEXT NOT NULL DEFAULT 'manual'
        CHECK (trigger_type IN ('manual', 'cron', 'recovery')),
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'paused_risk', 'cancelled', 'completed', 'failed', 'interrupted')),
    snapshot_id TEXT REFERENCES tree_snapshots(id) ON DELETE SET NULL,
    compare_run_id TEXT REFERENCES compare_runs(id) ON DELETE SET NULL,
    naming_run_id TEXT REFERENCES naming_audit_runs(id) ON DELETE SET NULL,
    total_files INTEGER NOT NULL DEFAULT 0 CHECK (total_files >= 0),
    total_bytes INTEGER NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
    reclaimable_bytes INTEGER NOT NULL DEFAULT 0 CHECK (reclaimable_bytes >= 0),
    duplicate_groups INTEGER NOT NULL DEFAULT 0 CHECK (duplicate_groups >= 0),
    local_only_count INTEGER NOT NULL DEFAULT 0 CHECK (local_only_count >= 0),
    conflict_count INTEGER NOT NULL DEFAULT 0 CHECK (conflict_count >= 0),
    naming_issue_count INTEGER NOT NULL DEFAULT 0 CHECK (naming_issue_count >= 0),
    summary_json TEXT NOT NULL DEFAULT '{}',
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_patrol_runs_schedule_started ON patrol_runs(schedule_id, started_at DESC);
CREATE INDEX idx_patrol_runs_account_started ON patrol_runs(account_id, started_at DESC);
CREATE INDEX idx_patrol_runs_status ON patrol_runs(status);
