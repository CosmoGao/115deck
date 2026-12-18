-- 115Deck v0.3 校验补全下载、离线下载编排与 API Key 索引扩展（前向迁移 003，严禁修改 001_init.sql 与 002_insights.sql）

-- 1. 带 SHA-1 校验的断点续传批量补全下载任务表
CREATE TABLE download_tasks (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    source_type TEXT NOT NULL
        CHECK (source_type IN ('file', 'dir', 'compare_remote_only')),
    remote_cid TEXT NOT NULL DEFAULT '0',
    remote_path_display TEXT NOT NULL DEFAULT '/',
    compare_run_id TEXT REFERENCES compare_runs(id) ON DELETE SET NULL,
    dest_subdir TEXT NOT NULL DEFAULT '',
    conflict_policy TEXT NOT NULL DEFAULT 'skip_and_record'
        CHECK (conflict_policy IN ('skip_and_record', 'rename_with_suffix')),
    concurrency INTEGER NOT NULL DEFAULT 1
        CHECK (concurrency >= 1 AND concurrency <= 4),
    file_interval_ms INTEGER NOT NULL DEFAULT 2000 CHECK (file_interval_ms >= 0),
    jitter_ms INTEGER NOT NULL DEFAULT 500 CHECK (jitter_ms >= 0),
    rate_limit_kbps INTEGER NOT NULL DEFAULT 0 CHECK (rate_limit_kbps >= 0),
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'paused', 'paused_risk', 'cancelled', 'completed', 'completed_with_issues', 'failed', 'interrupted')),
    total_files INTEGER NOT NULL DEFAULT 0 CHECK (total_files >= 0),
    completed_files INTEGER NOT NULL DEFAULT 0 CHECK (completed_files >= 0),
    skipped_files INTEGER NOT NULL DEFAULT 0 CHECK (skipped_files >= 0),
    conflict_files INTEGER NOT NULL DEFAULT 0 CHECK (conflict_files >= 0),
    failed_files INTEGER NOT NULL DEFAULT 0 CHECK (failed_files >= 0),
    total_bytes INTEGER NOT NULL DEFAULT 0 CHECK (total_bytes >= 0),
    downloaded_bytes INTEGER NOT NULL DEFAULT 0 CHECK (downloaded_bytes >= 0),
    channel_used TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_download_tasks_account_created ON download_tasks(account_id, created_at DESC);
CREATE INDEX idx_download_tasks_status ON download_tasks(status);

-- 2. 单文件断点下载与 SHA-1 校验明细表（仅保存相对 DECK_DOWNLOAD_DIR 路径，严禁落盘宿主机绝对路径或带签名直链）
CREATE TABLE download_items (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES download_tasks(id) ON DELETE CASCADE,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    remote_file_id TEXT NOT NULL DEFAULT '',
    remote_pick_code TEXT NOT NULL,
    remote_path TEXT NOT NULL DEFAULT '',
    file_name TEXT NOT NULL,
    rel_path TEXT NOT NULL,
    expected_size INTEGER NOT NULL DEFAULT 0 CHECK (expected_size >= 0),
    expected_sha1 TEXT NOT NULL DEFAULT '',
    downloaded_bytes INTEGER NOT NULL DEFAULT 0 CHECK (downloaded_bytes >= 0),
    verified_sha1 TEXT NOT NULL DEFAULT '',
    part_rel_path TEXT NOT NULL DEFAULT '',
    final_rel_path TEXT NOT NULL DEFAULT '',
    etag TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'downloading', 'verifying', 'completed', 'skipped_verified', 'conflict', 'paused', 'cancelled', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    conflict_reason TEXT NOT NULL DEFAULT '',
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT,
    UNIQUE(task_id, rel_path)
);

CREATE INDEX idx_download_items_queue ON download_items(task_id, status, expected_size DESC, rel_path ASC);
CREATE INDEX idx_download_items_status ON download_items(task_id, status);

-- 3. 115 离线下载 / 转存任务本地编排与进度追踪表（仅保存脱敏来源摘要，严禁云端删改）
CREATE TABLE offline_tasks (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    source_url_masked TEXT NOT NULL,
    source_url_hash TEXT NOT NULL,
    url_scheme TEXT NOT NULL DEFAULT '',
    target_cid TEXT NOT NULL DEFAULT '0',
    target_path_display TEXT NOT NULL DEFAULT '/',
    remote_info_hash TEXT NOT NULL DEFAULT '',
    remote_file_id TEXT NOT NULL DEFAULT '',
    remote_name TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0),
    status TEXT NOT NULL DEFAULT 'submitted'
        CHECK (status IN ('submitted', 'pending', 'downloading', 'completed', 'failed', 'unknown')),
    remote_status_code INTEGER NOT NULL DEFAULT 0,
    progress_percent REAL NOT NULL DEFAULT 0 CHECK (progress_percent >= 0 AND progress_percent <= 100),
    channel_used TEXT NOT NULL DEFAULT '',
    notify_sent INTEGER NOT NULL DEFAULT 0 CHECK (notify_sent IN (0, 1)),
    error_message TEXT NOT NULL DEFAULT '',
    submitted_at TEXT NOT NULL,
    last_synced_at TEXT,
    completed_at TEXT,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_offline_tasks_account_submitted ON offline_tasks(account_id, submitted_at DESC);
CREATE INDEX idx_offline_tasks_account_infohash ON offline_tasks(account_id, remote_info_hash);
CREATE INDEX idx_offline_tasks_status ON offline_tasks(status);

-- 4. 为既有 api_keys 表补齐活跃密钥查询索引（不修改既有列结构）
CREATE INDEX IF NOT EXISTS idx_api_keys_active ON api_keys(revoked_at, created_at DESC);
