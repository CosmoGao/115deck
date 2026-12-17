//go:build ignore

// Command seed_v01_fixture constructs a realistic 115Deck v0.1 /data directory
// (schema_migrations version=1 from internal/db/migrations/001_init.sql,
// 0600 .master.key, Argon2id admin user, AES-256-GCM encrypted credentials &
// notification channel, sync job, local_file_index, and v0.1 remote_tree_cache)
// for v0.1 -> v0.2 forward-upgrade compatibility smoke testing.
package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/modules/notify"
)

func main() {
	var (
		dataDir       string
		sourceDir     string
		hostSourceDir string
		adminUser     string
		adminPass     string
		accountCode   string
		migrationFile string
	)
	flag.StringVar(&dataDir, "data-dir", "", "target v0.1 data directory (required)")
	flag.StringVar(&sourceDir, "source-dir", "/sources/sample", "container-visible local_root for seeded sync job")
	flag.StringVar(&hostSourceDir, "host-source-dir", "", "optional host path to sample source dir for SHA-1 matching")
	flag.StringVar(&adminUser, "admin-user", "v01admin", "seeded v0.1 admin username")
	flag.StringVar(&adminPass, "admin-pass", "UpgradePass123!", "seeded v0.1 admin password")
	flag.StringVar(&accountCode, "client-code", "987654321", "synthetic non-production client identifier for redaction test")
	flag.StringVar(&migrationFile, "migration-001", "internal/db/migrations/001_init.sql", "path to v0.1 001_init.sql")
	flag.Parse()

	if strings.TrimSpace(dataDir) == "" {
		fmt.Fprintln(os.Stderr, "error: --data-dir is required")
		os.Exit(2)
	}
	if err := run(dataDir, sourceDir, hostSourceDir, adminUser, adminPass, accountCode, migrationFile); err != nil {
		fmt.Fprintf(os.Stderr, "seed_v01_fixture fatal: %v\n", err)
		os.Exit(1)
	}
}

func run(dataDir, sourceDir, hostSourceDir, adminUser, adminPass, accountCode, migrationFile string) error {
	ctx := context.Background()
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("mkdir data dir: %w", err)
	}

	sql001, err := os.ReadFile(migrationFile)
	if err != nil {
		return fmt.Errorf("read 001_init.sql: %w", err)
	}

	// 1. 生成真实的 0600 权限主密钥与 AES-256-GCM Vault。
	masterKeyPath := filepath.Join(dataDir, ".master.key")
	masterKey, err := crypto.LoadOrGenerateMasterKey("", masterKeyPath)
	if err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	vault, err := crypto.NewVault(masterKey)
	if err != nil {
		return fmt.Errorf("init vault: %w", err)
	}

	// 2. 初始化严格的 v0.1 SQLite 结构（仅 schema_migrations version=1 + 001_init.sql）。
	dbPath := filepath.Join(dataDir, "115deck.db")
	database, err := db.Open(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open sqlite db: %w", err)
	}
	defer func() { _ = database.Close() }()

	if _, err := database.ExecContext(ctx, `
		CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			applied_at TEXT NOT NULL
		);`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	if _, err := database.ExecContext(ctx, string(sql001)); err != nil {
		return fmt.Errorf("apply 001_init.sql: %w", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO schema_migrations (version, name, applied_at)
		VALUES (1, '001_init.sql', '2026-06-01T00:00:00Z')`); err != nil {
		return fmt.Errorf("record migration 001: %w", err)
	}

	// 3. 写入真实 Argon2id 哈希的 v0.1 管理员账号。
	passHash, err := authweb.HashPassword(adminPass)
	if err != nil {
		return fmt.Errorf("hash admin password: %w", err)
	}
	ts := "2026-06-01T01:00:00.000000000Z"
	if _, err := database.ExecContext(ctx, `
		INSERT INTO admin_users (id, username, password_hash, created_at, updated_at)
		VALUES ('admin-v01', ?, ?, ?, ?)`,
		adminUser, passHash, ts, ts,
	); err != nil {
		return fmt.Errorf("insert admin_users: %w", err)
	}

	// 4. 写入 v0.1 115 账号与真实 AES-256-GCM 加密的 OpenAPI + Cookie 凭据。
	if _, err := database.ExecContext(ctx, `
		INSERT INTO accounts (
			id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
			status, space_total, space_used, created_at, updated_at
		) VALUES (
			'acc-v01', 'V01 Family NAS', '10086', ?, 'openapi_preferred', 1,
			'active_openapi', 1000000000, 250000000, ?, ?
		)`, accountCode, ts, ts); err != nil {
		return fmt.Errorf("insert accounts: %w", err)
	}

	futureExp := time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	oaEnc, err := vault.EncryptJSON(auth.OpenAPITokenPayload{
		AccessToken:  "at-v01-fixture",
		RefreshToken: "rt-v01-fixture",
		ExpiresAt:    futureExp,
		TTLSeconds:   7200,
		UpdatedAt:    time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC),
	})
	if err != nil {
		return fmt.Errorf("encrypt openapi payload: %w", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO auth_credentials (
			id, account_id, auth_type, client_channel, encrypted_payload,
			token_version, access_expires_at, refresh_status, last_refreshed_at,
			last_error, created_at, updated_at
		) VALUES (
			'cred-v01-oa', 'acc-v01', 'openapi', '', ?, 3, ?, 'idle', ?, '', ?, ?
		)`, oaEnc, futureExp.Format(time.RFC3339Nano), ts, ts, ts); err != nil {
		return fmt.Errorf("insert openapi credential: %w", err)
	}

	ckEnc, err := vault.EncryptJSON(auth.CookieCredentialPayload{
		UID:           "10086_A1_1",
		CID:           "cid_v01_fixture",
		SEID:          "seid_v01_fixture",
		ClientChannel: auth.ChannelAlipayMini,
		UserID:        "10086",
		UpdatedAt:     time.Date(2026, 6, 1, 1, 0, 0, 0, time.UTC),
	})
	if err != nil {
		return fmt.Errorf("encrypt cookie payload: %w", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO auth_credentials (
			id, account_id, auth_type, client_channel, encrypted_payload,
			token_version, refresh_status, last_error, created_at, updated_at
		) VALUES (
			'cred-v01-ck', 'acc-v01', 'cookie', 'alipaymini', ?, 1, 'idle', '', ?, ?
		)`, ckEnc, ts, ts); err != nil {
		return fmt.Errorf("insert cookie credential: %w", err)
	}

	// 5. 计算样例文件 sample.txt 的真实体积、mtime 与 SHA-1（供离线比对验证 matched）。
	sampleBytes := []byte("hello 115deck\n")
	sampleMtimeNS := int64(1700000000000000000)
	if strings.TrimSpace(hostSourceDir) != "" {
		samplePath := filepath.Join(hostSourceDir, "sample.txt")
		if raw, readErr := os.ReadFile(samplePath); readErr == nil {
			sampleBytes = raw
		}
		if fi, statErr := os.Stat(samplePath); statErr == nil {
			sampleMtimeNS = fi.ModTime().UTC().UnixNano()
		}
	}
	sum := sha1.Sum(sampleBytes)
	sampleSHA1 := strings.ToUpper(hex.EncodeToString(sum[:]))

	// 6. 写入 v0.1 同步任务、批次、本地索引、加密通知渠道、全局设置与远端树缓存（不含 002 新增列）。
	if _, err := database.ExecContext(ctx, `
		INSERT INTO sync_jobs (
			id, account_id, name, local_root, remote_cid, remote_path_display,
			enabled, schedule_cron, concurrency, file_interval_ms, jitter_ms,
			rate_limit_kbps, min_file_size_bytes, exclude_rules_json, conflict_policy,
			created_at, updated_at
		) VALUES (
			'job-v01', 'acc-v01', 'V01 Photos Backup', ?, '0', '/',
			1, '', 1, 2000, 500, 0, 0, '[]', 'skip_and_record', ?, ?
		)`, sourceDir, ts, ts); err != nil {
		return fmt.Errorf("insert sync_jobs: %w", err)
	}

	if _, err := database.ExecContext(ctx, `
		INSERT INTO sync_runs (
			id, job_id, trigger_type, auth_channel_used, status,
			scanned_files, uploaded_rapid, bytes_uploaded, started_at, finished_at
		) VALUES (
			'srun-v01', 'job-v01', 'manual', 'openapi', 'completed',
			1, 1, ?, ?, ?
		)`, int64(len(sampleBytes)), ts, ts); err != nil {
		return fmt.Errorf("insert sync_runs: %w", err)
	}

	if _, err := database.ExecContext(ctx, `
		INSERT INTO local_file_index (
			id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1,
			sync_state, remote_file_id, remote_pick_code, last_synced_at, updated_at
		) VALUES (
			'idx-v01', 'job-v01', 'sample.txt', ?, ?, ?, ?,
			'synced', 'rf-v01-match', 'pc-v01-match', ?, ?
		)`, int64(len(sampleBytes)), sampleMtimeNS, sampleSHA1, sampleSHA1, ts, ts); err != nil {
		return fmt.Errorf("insert local_file_index: %w", err)
	}

	// v0.1 remote_tree_cache：含目录、匹配文件、一对同 SHA-1 重复文件、1 条命名异常文件与 4 年前冷归档时间。
	dupSHA1 := strings.Repeat("AB", 20)
	badNameSHA1 := strings.Repeat("CD", 20)
	recentTS := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339)
	archiveTS := time.Now().UTC().AddDate(-4, 0, 0).Format(time.RFC3339)

	cacheRows := []struct {
		id, fileID, parentCID, name string
		isDir                       int
		size                        int64
		sha1Hex, pickCode, remoteTS string
	}{
		{"rtc-v01-dir", "d-v01-archive", "0", "Archive", 1, 0, "", "pc-dir", recentTS},
		{"rtc-v01-match", "rf-v01-match", "0", "sample.txt", 0, int64(len(sampleBytes)), sampleSHA1, "pc-v01-match", recentTS},
		{"rtc-v01-dup1", "rf-v01-dup1", "d-v01-archive", "video_a.mp4", 0, 1048576, dupSHA1, "pc-dup1", recentTS},
		{"rtc-v01-dup2", "rf-v01-dup2", "0", "video_b.mp4", 0, 1048576, dupSHA1, "pc-dup2", recentTS},
		{"rtc-v01-badname", "rf-v01-badname", "d-v01-archive", "legacy trailing .txt ", 0, 256, badNameSHA1, "pc-bad", archiveTS},
	}
	for _, r := range cacheRows {
		if _, err := database.ExecContext(ctx, `
			INSERT INTO remote_tree_cache (
				id, account_id, file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, cached_at
			) VALUES (?, 'acc-v01', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.id, r.fileID, r.parentCID, r.name, r.isDir, r.size, r.sha1Hex, r.pickCode, r.remoteTS, ts,
		); err != nil {
			return fmt.Errorf("insert remote_tree_cache %s: %w", r.id, err)
		}
	}

	chEnc, err := vault.EncryptJSON(notify.ChannelSecretConfig{
		WebhookURL: "https://hook.example.com/v01-smoke-hook-secret",
		Secret:     "v01-hmac-signing-secret",
	})
	if err != nil {
		return fmt.Errorf("encrypt notify channel: %w", err)
	}
	if _, err := database.ExecContext(ctx, `
		INSERT INTO notification_channels (
			id, name, channel_type, enabled, encrypted_config, events_json, created_at, updated_at
		) VALUES (
			'ch-v01', 'V01 Webhook Alert', 'webhook', 1, ?, '["auth_expired","sync_failed"]', ?, ?
		)`, chEnc, ts, ts); err != nil {
		return fmt.Errorf("insert notification_channels: %w", err)
	}

	if _, err := database.ExecContext(ctx, `
		INSERT INTO app_settings (key, value_json, updated_at)
		VALUES ('global_settings', '{"risk_requests_per_second":1,"risk_burst":1,"default_file_interval_ms":2000,"default_jitter_ms":500,"small_file_density_threshold":500,"theme":"dark"}', ?)`,
		ts,
	); err != nil {
		return fmt.Errorf("insert app_settings: %w", err)
	}

	if _, err := database.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at)
		VALUES ('aud-v01', 'acc-v01', 'job-v01', 'srun-v01', 'sync', 'info', 'sync.completed', 'v0.1 baseline run completed', '{}', ?)`,
		ts,
	); err != nil {
		return fmt.Errorf("insert audit_events: %w", err)
	}

	// 验证落盘前 schema_version 严格为 1，并执行 WAL checkpoint 以便跨用户/容器干净挂载。
	ver, err := database.SchemaVersion(ctx)
	if err != nil {
		return fmt.Errorf("check schema_version: %w", err)
	}
	if ver != 1 {
		return fmt.Errorf("expected v0.1 schema_version=1, got %d", ver)
	}
	if _, err := database.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}

	fmt.Printf("[seed-v01] created realistic v0.1 fixture at %s (schema_version=%d, sample_sha1=%s)\n", dataDir, ver, sampleSHA1)
	return nil
}
