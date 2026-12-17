-- 115Deck v0.1 初始数据库结构（前向迁移 001）

CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    user_id_115 TEXT NOT NULL DEFAULT '',
    app_id TEXT NOT NULL DEFAULT '',
    routing_mode TEXT NOT NULL DEFAULT 'openapi_preferred'
        CHECK (routing_mode IN ('openapi_only', 'cookie_only', 'openapi_preferred')),
    allow_cookie_fallback INTEGER NOT NULL DEFAULT 0
        CHECK (allow_cookie_fallback IN (0, 1)),
    status TEXT NOT NULL DEFAULT 'unconfigured'
        CHECK (status IN ('unconfigured', 'active_openapi', 'active_cookie', 'degraded_cookie', 'auth_expired', 'risk_paused')),
    space_total INTEGER NOT NULL DEFAULT 0,
    space_used INTEGER NOT NULL DEFAULT 0,
    last_probed_at TEXT,
    risk_paused_until TEXT,
    risk_reason TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE auth_credentials (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    auth_type TEXT NOT NULL CHECK (auth_type IN ('openapi', 'cookie')),
    client_channel TEXT NOT NULL DEFAULT '',
    encrypted_payload TEXT NOT NULL,
    token_version INTEGER NOT NULL DEFAULT 1,
    access_expires_at TEXT,
    refresh_status TEXT NOT NULL DEFAULT 'idle'
        CHECK (refresh_status IN ('idle', 'refreshing', 'failed', 'expired')),
    last_refreshed_at TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE(account_id, auth_type)
);

CREATE TABLE sync_jobs (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    local_root TEXT NOT NULL,
    remote_cid TEXT NOT NULL DEFAULT '0',
    remote_path_display TEXT NOT NULL DEFAULT '',
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    schedule_cron TEXT NOT NULL DEFAULT '',
    concurrency INTEGER NOT NULL DEFAULT 1 CHECK (concurrency >= 1),
    file_interval_ms INTEGER NOT NULL DEFAULT 2000 CHECK (file_interval_ms >= 0),
    jitter_ms INTEGER NOT NULL DEFAULT 500 CHECK (jitter_ms >= 0),
    rate_limit_kbps INTEGER NOT NULL DEFAULT 0 CHECK (rate_limit_kbps >= 0),
    min_file_size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (min_file_size_bytes >= 0),
    exclude_rules_json TEXT NOT NULL DEFAULT '[]',
    conflict_policy TEXT NOT NULL DEFAULT 'skip_and_record'
        CHECK (conflict_policy = 'skip_and_record'),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_sync_jobs_account ON sync_jobs(account_id);

CREATE TABLE sync_runs (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES sync_jobs(id) ON DELETE CASCADE,
    trigger_type TEXT NOT NULL DEFAULT 'manual'
        CHECK (trigger_type IN ('manual', 'cron', 'recovery')),
    auth_channel_used TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'running'
        CHECK (status IN ('pending', 'running', 'paused', 'paused_risk', 'cancelled', 'completed', 'failed', 'interrupted')),
    scanned_files INTEGER NOT NULL DEFAULT 0,
    skipped_files INTEGER NOT NULL DEFAULT 0,
    uploaded_rapid INTEGER NOT NULL DEFAULT 0,
    uploaded_oss INTEGER NOT NULL DEFAULT 0,
    conflict_count INTEGER NOT NULL DEFAULT 0,
    naming_blocked_count INTEGER NOT NULL DEFAULT 0,
    failed_count INTEGER NOT NULL DEFAULT 0,
    bytes_uploaded INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT
);

CREATE INDEX idx_sync_runs_job_started ON sync_runs(job_id, started_at DESC);
CREATE INDEX idx_sync_runs_status ON sync_runs(status);

CREATE TABLE local_file_index (
    id TEXT PRIMARY KEY,
    job_id TEXT NOT NULL REFERENCES sync_jobs(id) ON DELETE CASCADE,
    rel_path TEXT NOT NULL,
    size INTEGER NOT NULL DEFAULT 0,
    mtime_ns INTEGER NOT NULL DEFAULT 0,
    pre_sha1 TEXT NOT NULL DEFAULT '',
    full_sha1 TEXT NOT NULL DEFAULT '',
    sync_state TEXT NOT NULL DEFAULT 'pending'
        CHECK (sync_state IN ('pending', 'uploading', 'synced', 'conflict', 'naming_blocked', 'failed', 'acknowledged', 'skipped')),
    remote_file_id TEXT NOT NULL DEFAULT '',
    remote_pick_code TEXT NOT NULL DEFAULT '',
    conflict_reason TEXT NOT NULL DEFAULT '',
    naming_issue TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    last_synced_at TEXT,
    updated_at TEXT NOT NULL,
    UNIQUE(job_id, rel_path)
);

CREATE INDEX idx_local_file_index_queue ON local_file_index(job_id, sync_state, size DESC);
CREATE INDEX idx_local_file_index_sha1 ON local_file_index(job_id, full_sha1);

CREATE TABLE upload_checkpoints (
    id TEXT PRIMARY KEY,
    file_index_id TEXT NOT NULL UNIQUE REFERENCES local_file_index(id) ON DELETE CASCADE,
    oss_upload_id TEXT NOT NULL,
    bucket TEXT NOT NULL,
    object_key TEXT NOT NULL,
    endpoint TEXT NOT NULL DEFAULT '',
    part_size INTEGER NOT NULL,
    file_size INTEGER NOT NULL DEFAULT 0,
    full_sha1 TEXT NOT NULL DEFAULT '',
    uploaded_parts_json TEXT NOT NULL DEFAULT '[]',
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE remote_tree_cache (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    file_id TEXT NOT NULL,
    parent_cid TEXT NOT NULL,
    name TEXT NOT NULL,
    is_dir INTEGER NOT NULL DEFAULT 0 CHECK (is_dir IN (0, 1)),
    size INTEGER NOT NULL DEFAULT 0,
    sha1 TEXT NOT NULL DEFAULT '',
    pick_code TEXT NOT NULL DEFAULT '',
    remote_updated_at TEXT,
    cached_at TEXT NOT NULL,
    UNIQUE(account_id, file_id)
);

CREATE INDEX idx_remote_tree_cache_lookup ON remote_tree_cache(account_id, parent_cid, name);
CREATE INDEX idx_remote_tree_cache_sha1 ON remote_tree_cache(account_id, sha1);
CREATE INDEX idx_remote_tree_cache_parent ON remote_tree_cache(account_id, parent_cid);

CREATE TABLE notification_channels (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    channel_type TEXT NOT NULL CHECK (channel_type IN ('feishu', 'webhook')),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    encrypted_config TEXT NOT NULL,
    events_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE audit_events (
    id TEXT PRIMARY KEY,
    account_id TEXT,
    job_id TEXT,
    run_id TEXT,
    category TEXT NOT NULL,
    severity TEXT NOT NULL DEFAULT 'info' CHECK (severity IN ('info', 'warning', 'error')),
    event_type TEXT NOT NULL,
    summary TEXT NOT NULL,
    details_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE INDEX idx_audit_events_created ON audit_events(created_at DESC);
CREATE INDEX idx_audit_events_category ON audit_events(category, created_at DESC);

CREATE TABLE admin_users (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE sessions (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES admin_users(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL
);

CREATE INDEX idx_sessions_expires ON sessions(expires_at);

-- v0.3 CLI / MCP 分级授权预留表
CREATE TABLE api_keys (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    key_prefix TEXT NOT NULL,
    key_hash TEXT NOT NULL UNIQUE,
    scopes_json TEXT NOT NULL DEFAULT '["read"]',
    expires_at TEXT,
    revoked_at TEXT,
    last_used_at TEXT,
    created_at TEXT NOT NULL
);

CREATE TABLE app_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
