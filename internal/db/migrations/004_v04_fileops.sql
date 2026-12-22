-- v0.4 受控云端文件管理。仅新增表和索引，既有账号与密钥默认无授权。
CREATE TABLE cloud_fileops_policies (
    account_id TEXT PRIMARY KEY NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    enabled INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
    allowed_root_cids_json TEXT NOT NULL DEFAULT '[]',
    allowed_actions_json TEXT NOT NULL DEFAULT '[]',
    allow_recycle INTEGER NOT NULL DEFAULT 0 CHECK (allow_recycle IN (0, 1)),
    max_batch_items INTEGER NOT NULL DEFAULT 200 CHECK (max_batch_items BETWEEN 1 AND 2000),
    updated_at TEXT NOT NULL
);

CREATE TABLE api_key_fileops_grants (
    api_key_id TEXT PRIMARY KEY NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    allowed_root_cids_json TEXT NOT NULL DEFAULT '[]',
    allowed_actions_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_api_key_fileops_grants_account ON api_key_fileops_grants(account_id);

CREATE TABLE fileops_plans (
    id TEXT PRIMARY KEY NOT NULL,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    compare_run_id TEXT REFERENCES compare_runs(id) ON DELETE SET NULL,
    actor_kind TEXT NOT NULL,
    actor_id TEXT NOT NULL DEFAULT '',
    plan_digest TEXT NOT NULL,
    preview_idempotency_key TEXT NOT NULL DEFAULT '',
    execute_idempotency_key TEXT NOT NULL DEFAULT '',
    channel_planned TEXT NOT NULL,
    channel_used TEXT NOT NULL DEFAULT '',
    has_recycle INTEGER NOT NULL DEFAULT 0 CHECK (has_recycle IN (0, 1)),
    status TEXT NOT NULL DEFAULT 'previewed'
        CHECK (status IN ('previewed', 'running', 'paused_risk', 'cancelled', 'completed', 'completed_with_issues', 'failed', 'interrupted', 'expired')),
    total_items INTEGER NOT NULL DEFAULT 0 CHECK (total_items >= 0),
    planned_mkdir_count INTEGER NOT NULL DEFAULT 0 CHECK (planned_mkdir_count >= 0),
    succeeded_count INTEGER NOT NULL DEFAULT 0 CHECK (succeeded_count >= 0),
    skipped_count INTEGER NOT NULL DEFAULT 0 CHECK (skipped_count >= 0),
    failed_count INTEGER NOT NULL DEFAULT 0 CHECK (failed_count >= 0),
    needs_manual_count INTEGER NOT NULL DEFAULT 0 CHECK (needs_manual_count >= 0),
    reverted_count INTEGER NOT NULL DEFAULT 0 CHECK (reverted_count >= 0),
    preserved_siblings_json TEXT NOT NULL DEFAULT '[]',
    channel_capabilities_json TEXT NOT NULL DEFAULT '{}',
    error_message TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    confirmed_at TEXT,
    started_at TEXT,
    finished_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_fileops_plans_account_created ON fileops_plans(account_id, created_at DESC);
CREATE INDEX idx_fileops_plans_status ON fileops_plans(status);
-- 预览与执行分别去重。空键表示尚未提交，不占用唯一键。
CREATE UNIQUE INDEX idx_fileops_plans_preview_idempotency
    ON fileops_plans(account_id, actor_kind, actor_id, preview_idempotency_key)
    WHERE preview_idempotency_key <> '';
CREATE UNIQUE INDEX idx_fileops_plans_execute_idempotency
    ON fileops_plans(account_id, actor_kind, actor_id, execute_idempotency_key)
    WHERE execute_idempotency_key <> '';

CREATE TABLE fileops_plan_dirs (
    id TEXT PRIMARY KEY NOT NULL,
    plan_id TEXT NOT NULL REFERENCES fileops_plans(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    root_cid TEXT NOT NULL,
    rel_dir TEXT NOT NULL,
    parent_cid TEXT NOT NULL DEFAULT '',
    dir_name TEXT NOT NULL,
    created_cid TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'planned'
        CHECK (status IN ('planned', 'reused_existing', 'created', 'skipped', 'failed')),
    reason_code TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    UNIQUE(plan_id, root_cid, rel_dir)
);

CREATE TABLE fileops_plan_items (
    id TEXT PRIMARY KEY NOT NULL,
    plan_id TEXT NOT NULL REFERENCES fileops_plans(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL,
    compare_item_id INTEGER,
    action TEXT NOT NULL CHECK (action IN ('mkdir', 'rename', 'move', 'move_and_rename', 'recycle')),
    file_id TEXT NOT NULL DEFAULT '',
    is_dir INTEGER NOT NULL DEFAULT 0 CHECK (is_dir IN (0, 1)),
    before_parent_cid TEXT NOT NULL DEFAULT '',
    before_path_display TEXT NOT NULL DEFAULT '',
    before_name TEXT NOT NULL DEFAULT '',
    before_size INTEGER NOT NULL DEFAULT 0 CHECK (before_size >= 0),
    before_sha1 TEXT NOT NULL DEFAULT '',
    checksum_available INTEGER NOT NULL DEFAULT 0 CHECK (checksum_available IN (0, 1)),
    target_root_cid TEXT NOT NULL DEFAULT '',
    target_rel_path TEXT NOT NULL DEFAULT '',
    target_parent_cid TEXT NOT NULL DEFAULT '',
    target_name TEXT NOT NULL DEFAULT '',
    step_order TEXT NOT NULL DEFAULT '',
    step_state TEXT NOT NULL DEFAULT 'pending',
    actual_parent_cid TEXT NOT NULL DEFAULT '',
    actual_name TEXT NOT NULL DEFAULT '',
    recycle_item_id TEXT NOT NULL DEFAULT '',
    recovery_hint TEXT NOT NULL DEFAULT '',
    reverted_at TEXT,
    status TEXT NOT NULL DEFAULT 'planned'
        CHECK (status IN ('planned', 'running', 'succeeded', 'skipped', 'failed', 'needs_manual', 'reverted')),
    reason_code TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    channel_used TEXT NOT NULL DEFAULT '',
    executed_at TEXT,
    updated_at TEXT NOT NULL
);
CREATE INDEX idx_fileops_plan_items_plan_seq ON fileops_plan_items(plan_id, seq);
CREATE INDEX idx_fileops_plan_items_plan_status ON fileops_plan_items(plan_id, status);
