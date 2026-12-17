package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/provider"
)

const backupFormatVersion = 1

type openAPICredentialRecord struct {
	ID               string
	AccountID        string
	EncryptedPayload string
	Payload          OpenAPITokenPayload
	TokenVersion     int64
	AccessExpiresAt  time.Time
	RefreshStatus    string
	LastRefreshedAt  time.Time
	LastError        string
	UpdatedAt        time.Time
}

type cookieCredentialRecord struct {
	ID               string
	AccountID        string
	ClientChannel    string
	EncryptedPayload string
	Payload          CookieCredentialPayload
	RefreshStatus    string
	LastError        string
	UpdatedAt        time.Time
}

type authStateBackupEnvelope struct {
	FormatVersion    int       `json:"format_version"`
	AccountID        string    `json:"account_id"`
	AuthType         string    `json:"auth_type"`
	TokenVersion     int64     `json:"token_version"`
	AccessExpiresAt  time.Time `json:"access_expires_at"`
	RefreshStatus    string    `json:"refresh_status"`
	LastRefreshedAt  time.Time `json:"last_refreshed_at"`
	EncryptedPayload string    `json:"encrypted_payload"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Store 封装账号凭据在 SQLite（BEGIN IMMEDIATE 事务 + AES-256-GCM）与应急密文备份文件之间的读写与自愈逻辑。
type Store struct {
	db      *db.DB
	vault   *crypto.Vault
	dataDir string
}

// NewStore 创建认证凭据存储层。
func NewStore(database *db.DB, vault *crypto.Vault, dataDir string) *Store {
	return &Store{
		db:      database,
		vault:   vault,
		dataDir: dataDir,
	}
}

// BackupPath 返回指定账号的应急密文双写文件路径（<DataDir>/auth_state.<account_id>.enc）。
func (s *Store) BackupPath(accountID string) (string, error) {
	if err := ValidateAccountIDForFilename(accountID); err != nil {
		return "", err
	}
	return filepath.Join(s.dataDir, fmt.Sprintf("auth_state.%s.enc", accountID)), nil
}

// WriteOpenAPIBackup 原子双写加密后的 OpenAPI 认证状态至 auth_state.<account_id>.enc.tmp -> fsync -> rename -> .enc。
func (s *Store) WriteOpenAPIBackup(rec openAPICredentialRecord) error {
	if strings.TrimSpace(s.dataDir) == "" {
		return nil
	}
	finalPath, err := s.BackupPath(rec.AccountID)
	if err != nil {
		return err
	}
	env := authStateBackupEnvelope{
		FormatVersion:    backupFormatVersion,
		AccountID:        rec.AccountID,
		AuthType:         AuthTypeOpenAPI,
		TokenVersion:     rec.TokenVersion,
		AccessExpiresAt:  rec.AccessExpiresAt.UTC(),
		RefreshStatus:    rec.RefreshStatus,
		LastRefreshedAt:  rec.LastRefreshedAt.UTC(),
		EncryptedPayload: rec.EncryptedPayload,
		UpdatedAt:        rec.UpdatedAt.UTC(),
	}
	sealed, err := s.vault.EncryptJSON(env)
	if err != nil {
		return fmt.Errorf("encrypt auth state backup: %w", err)
	}
	return writeAtomicDotTmp(finalPath, []byte(sealed+"\n"), 0o600)
}

// DeleteOpenAPIBackup 删除指定账号的应急密文备份文件（账号删除时调用）。
func (s *Store) DeleteOpenAPIBackup(accountID string) error {
	if strings.TrimSpace(s.dataDir) == "" {
		return nil
	}
	finalPath, err := s.BackupPath(accountID)
	if err != nil {
		return err
	}
	if err := os.Remove(finalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(finalPath + ".tmp")
	return nil
}

// AccountExists 检查指定账号在 SQLite 中是否存在。
func (s *Store) AccountExists(ctx context.Context, accountID string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM accounts WHERE id = ?`, accountID).Scan(&one)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ReadOpenAPIBackup 读取并解密应急密文备份文件；文件不存在时返回 (nil, nil)。
func (s *Store) ReadOpenAPIBackup(accountID string) (*openAPICredentialRecord, error) {
	if strings.TrimSpace(s.dataDir) == "" {
		return nil, nil
	}
	finalPath, err := s.BackupPath(accountID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(finalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read auth state backup %s: %w", finalPath, err)
	}
	var env authStateBackupEnvelope
	if err := s.vault.DecryptJSON(strings.TrimSpace(string(raw)), &env); err != nil {
		return nil, fmt.Errorf("decrypt auth state backup %s: %w", finalPath, err)
	}
	if env.AccountID != accountID || env.AuthType != AuthTypeOpenAPI || env.TokenVersion < 1 {
		return nil, fmt.Errorf("auth state backup metadata mismatch for account %s", accountID)
	}
	var payload OpenAPITokenPayload
	if err := s.vault.DecryptJSON(env.EncryptedPayload, &payload); err != nil {
		return nil, fmt.Errorf("decrypt backup token payload for account %s: %w", accountID, err)
	}
	return &openAPICredentialRecord{
		AccountID:        env.AccountID,
		EncryptedPayload: env.EncryptedPayload,
		Payload:          payload,
		TokenVersion:     env.TokenVersion,
		AccessExpiresAt:  env.AccessExpiresAt,
		RefreshStatus:    env.RefreshStatus,
		LastRefreshedAt:  env.LastRefreshedAt,
		UpdatedAt:        env.UpdatedAt,
	}, nil
}

// GetOpenAPICredential 从 SQLite 读取并解密账号的 OpenAPI 凭据记录。
func (s *Store) GetOpenAPICredential(ctx context.Context, accountID string) (*openAPICredentialRecord, error) {
	var rec openAPICredentialRecord
	var expiresAtStr, lastRefreshedStr, updatedAtStr sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, encrypted_payload, token_version,
		       access_expires_at, refresh_status, last_refreshed_at, last_error, updated_at
		FROM auth_credentials
		WHERE account_id = ? AND auth_type = ?`,
		accountID, AuthTypeOpenAPI,
	).Scan(
		&rec.ID,
		&rec.AccountID,
		&rec.EncryptedPayload,
		&rec.TokenVersion,
		&expiresAtStr,
		&rec.RefreshStatus,
		&lastRefreshedStr,
		&rec.LastError,
		&updatedAtStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCredentialNotFound
		}
		return nil, fmt.Errorf("query openapi credential: %w", err)
	}

	if err := s.vault.DecryptJSON(rec.EncryptedPayload, &rec.Payload); err != nil {
		return nil, fmt.Errorf("decrypt openapi credential: %w", err)
	}
	rec.AccessExpiresAt = parseNullableRFC3339(expiresAtStr, rec.Payload.ExpiresAt)
	rec.LastRefreshedAt = parseNullableRFC3339(lastRefreshedStr, time.Time{})
	rec.UpdatedAt = parseNullableRFC3339(updatedAtStr, time.Time{})
	return &rec, nil
}

// SaveOpenAPICredentialImmediate 在单个 SQLite BEGIN IMMEDIATE 事务中写入加密 OpenAPI 凭据。
func (s *Store) SaveOpenAPICredentialImmediate(ctx context.Context, rec openAPICredentialRecord, appID string, setAccountActive bool) error {
	nowStr := rec.UpdatedAt.UTC().Format(time.RFC3339Nano)
	expStr := rec.AccessExpiresAt.UTC().Format(time.RFC3339Nano)
	var lastRefVal any
	if !rec.LastRefreshedAt.IsZero() {
		lastRefVal = rec.LastRefreshedAt.UTC().Format(time.RFC3339Nano)
	}
	credID := rec.ID
	if credID == "" {
		credID = uuid.NewString()
	}
	refreshStatus := rec.RefreshStatus
	if refreshStatus == "" {
		refreshStatus = RefreshStatusIdle
	}

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO auth_credentials (
				id, account_id, auth_type, client_channel, encrypted_payload,
				token_version, access_expires_at, refresh_status, last_refreshed_at,
				last_error, created_at, updated_at
			) VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, '', ?, ?)
			ON CONFLICT(account_id, auth_type) DO UPDATE SET
				encrypted_payload = excluded.encrypted_payload,
				token_version = excluded.token_version,
				access_expires_at = excluded.access_expires_at,
				refresh_status = excluded.refresh_status,
				last_refreshed_at = excluded.last_refreshed_at,
				last_error = '',
				updated_at = excluded.updated_at`,
			credID, rec.AccountID, AuthTypeOpenAPI, rec.EncryptedPayload,
			rec.TokenVersion, expStr, refreshStatus, lastRefVal, nowStr, nowStr,
		)
		if err != nil {
			return fmt.Errorf("upsert openapi credential: %w", err)
		}

		if strings.TrimSpace(appID) != "" {
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts SET app_id = ?, updated_at = ? WHERE id = ?`,
				strings.TrimSpace(appID), nowStr, rec.AccountID,
			); err != nil {
				return fmt.Errorf("update account app_id: %w", err)
			}
		}
		if setAccountActive {
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts SET status = ?, updated_at = ?
				WHERE id = ? AND status IN ('unconfigured', 'auth_expired', 'degraded_cookie', 'active_openapi')`,
				string(provider.StatusActiveOpenAPI), nowStr, rec.AccountID,
			); err != nil {
				return fmt.Errorf("activate account openapi status: %w", err)
			}
		}
		return nil
	})
}

// MarkRefreshStatus 更新指定凭据的 refresh_status 与错误信息。
func (s *Store) MarkRefreshStatus(ctx context.Context, accountID, authType, refreshStatus, lastErr string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE auth_credentials
			SET refresh_status = ?, last_error = ?, updated_at = ?
			WHERE account_id = ? AND auth_type = ?`,
			refreshStatus, truncateErr(lastErr), nowStr, accountID, authType,
		)
		return err
	})
}

// MarkAccountAuthExpired 将账号状态置为 auth_expired（当目标状态匹配时），并记录脱敏审计事件。
func (s *Store) MarkAccountAuthExpired(ctx context.Context, accountID, authType, reason string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, `
			UPDATE auth_credentials
			SET refresh_status = ?, last_error = ?, updated_at = ?
			WHERE account_id = ? AND auth_type = ?`,
			RefreshStatusExpired, truncateErr(reason), nowStr, accountID, authType,
		); err != nil {
			return err
		}

		switch authType {
		case AuthTypeOpenAPI:
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts SET status = ?, updated_at = ?
				WHERE id = ? AND status IN ('active_openapi', 'unconfigured')`,
				string(provider.StatusAuthExpired), nowStr, accountID,
			); err != nil {
				return err
			}
		case AuthTypeCookie:
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts SET status = ?, updated_at = ?
				WHERE id = ? AND status IN ('active_cookie', 'degraded_cookie', 'unconfigured')`,
				string(provider.StatusAuthExpired), nowStr, accountID,
			); err != nil {
				return err
			}
		}

		return insertAuditEventTx(conn, ctx, accountID, "auth", "error", EventAuthExpired,
			fmt.Sprintf("115 %s credential expired: %s", authType, truncateErr(reason)), nowStr)
	})
}

// ListOpenAPIAccountIDs 列出 SQLite 中所有已配置 OpenAPI 凭据的账号 ID。
func (s *Store) ListOpenAPIAccountIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id FROM auth_credentials WHERE auth_type = ?`, AuthTypeOpenAPI)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListBackupAccountIDs 扫描数据目录中所有的 auth_state.<account_id>.enc 文件并提取账号 ID。
func (s *Store) ListBackupAccountIDs() ([]string, error) {
	if strings.TrimSpace(s.dataDir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(s.dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "auth_state.") && strings.HasSuffix(name, ".enc") {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "auth_state."), ".enc")
			if id != "" && ValidateAccountIDForFilename(id) == nil {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

// SaveCookieCredential 将加密后的独立端 Cookie 写入 SQLite 并更新账号元数据。
func (s *Store) SaveCookieCredential(ctx context.Context, accountID string, payload CookieCredentialPayload, now time.Time) error {
	encrypted, err := s.vault.EncryptJSON(payload)
	if err != nil {
		return fmt.Errorf("encrypt cookie credential: %w", err)
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	credID := uuid.NewString()

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO auth_credentials (
				id, account_id, auth_type, client_channel, encrypted_payload,
				token_version, refresh_status, last_refreshed_at, last_error, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 1, ?, ?, '', ?, ?)
			ON CONFLICT(account_id, auth_type) DO UPDATE SET
				client_channel = excluded.client_channel,
				encrypted_payload = excluded.encrypted_payload,
				token_version = auth_credentials.token_version + 1,
				refresh_status = excluded.refresh_status,
				last_refreshed_at = excluded.last_refreshed_at,
				last_error = '',
				updated_at = excluded.updated_at`,
			credID, accountID, AuthTypeCookie, payload.ClientChannel, encrypted,
			RefreshStatusIdle, nowStr, nowStr, nowStr,
		)
		if err != nil {
			return fmt.Errorf("upsert cookie credential: %w", err)
		}

		if payload.UserID != "" {
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts
				SET user_id_115 = CASE WHEN user_id_115 = '' THEN ? ELSE user_id_115 END,
				    updated_at = ?
				WHERE id = ?`,
				payload.UserID, nowStr, accountID,
			); err != nil {
				return fmt.Errorf("update account user_id_115: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE accounts
			SET status = ?, updated_at = ?
			WHERE id = ? AND status IN ('unconfigured', 'auth_expired')`,
			string(provider.StatusActiveCookie), nowStr, accountID,
		); err != nil {
			return fmt.Errorf("activate cookie account status: %w", err)
		}
		return nil
	})
}

// GetCookieCredential 从 SQLite 读取并解密账号的 Cookie 凭据。
func (s *Store) GetCookieCredential(ctx context.Context, accountID string) (*cookieCredentialRecord, error) {
	var rec cookieCredentialRecord
	var updatedAtStr sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, account_id, client_channel, encrypted_payload, refresh_status, last_error, updated_at
		FROM auth_credentials
		WHERE account_id = ? AND auth_type = ?`,
		accountID, AuthTypeCookie,
	).Scan(
		&rec.ID,
		&rec.AccountID,
		&rec.ClientChannel,
		&rec.EncryptedPayload,
		&rec.RefreshStatus,
		&rec.LastError,
		&updatedAtStr,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCredentialNotFound
		}
		return nil, fmt.Errorf("query cookie credential: %w", err)
	}
	if err := s.vault.DecryptJSON(rec.EncryptedPayload, &rec.Payload); err != nil {
		return nil, fmt.Errorf("decrypt cookie credential: %w", err)
	}
	rec.UpdatedAt = parseNullableRFC3339(updatedAtStr, time.Time{})
	return &rec, nil
}

// ListCookieAccountIDs 列出 SQLite 中所有已配置 Cookie 凭据的账号 ID。
func (s *Store) ListCookieAccountIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT account_id FROM auth_credentials WHERE auth_type = ?`, AuthTypeCookie)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpdateAccountProbeSuccess 记录探活成功后的用户信息、空间配额与探测时间。
func (s *Store) UpdateAccountProbeSuccess(ctx context.Context, accountID, authType string, info *provider.UserInfo, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if info != nil {
			if _, err := conn.ExecContext(ctx, `
				UPDATE accounts
				SET user_id_115 = CASE WHEN ? <> '' THEN ? ELSE user_id_115 END,
				    space_total = ?,
				    space_used = ?,
				    last_probed_at = ?,
				    updated_at = ?
				WHERE id = ?`,
				info.UserID, info.UserID, info.SpaceTotal, info.SpaceUsed, nowStr, nowStr, accountID,
			); err != nil {
				return err
			}
		}
		_, err := conn.ExecContext(ctx, `
			UPDATE auth_credentials
			SET refresh_status = ?, last_error = '', updated_at = ?
			WHERE account_id = ? AND auth_type = ?`,
			RefreshStatusIdle, nowStr, accountID, authType,
		)
		return err
	})
}

// RecordAuditEvent 写入一条脱敏审计事件。
func (s *Store) RecordAuditEvent(ctx context.Context, accountID, category, severity, eventType, summary string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return insertAuditEventTx(conn, ctx, accountID, category, severity, eventType, summary, nowStr)
	})
}

func insertAuditEventTx(conn *sql.Conn, ctx context.Context, accountID, category, severity, eventType, summary, nowStr string) error {
	_, err := conn.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, category, severity, event_type, summary, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`,
		uuid.NewString(), accountID, category, severity, eventType, summary, nowStr,
	)
	return err
}

func (s *Store) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate tx: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("commit immediate tx: %w", err)
	}
	committed = true
	return nil
}

// writeAtomicDotTmp 按规范原子双写至 <path>.tmp -> chmod 0600 -> fsync -> rename -> 目录 fsync。
func writeAtomicDotTmp(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create backup directory %s: %w", dir, err)
	}
	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return fmt.Errorf("open temp backup file %s: %w", tmpPath, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp backup file %s: %w", tmpPath, err)
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod temp backup file %s: %w", tmpPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("fsync temp backup file %s: %w", tmpPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp backup file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename %s to %s: %w", tmpPath, path, err)
	}
	cleanup = false

	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

func parseNullableRFC3339(ns sql.NullString, fallback time.Time) time.Time {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return fallback
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ns.String)); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, strings.TrimSpace(ns.String)); err == nil {
		return t.UTC()
	}
	return fallback
}

func truncateErr(s string) string {
	const maxLen = 512
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
