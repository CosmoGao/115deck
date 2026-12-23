package authweb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/google/uuid"
)

const (
	// APIKeyPrefix 为 115Deck 分级 API Key 的固定前缀（对应 redact 脱敏规则）。
	APIKeyPrefix = "dk_live_"
	// APIKeyRandomBytes 为每次签发 API Key 的密码学随机字节长度（256-bit）。
	APIKeyRandomBytes = 32
	// APIKeyDisplayPrefixLen 为元数据视图保留展示的前缀字符数。
	APIKeyDisplayPrefixLen = 16

	MinAPIKeyNameLen     = 1
	MaxAPIKeyNameLen     = 80
	MinAPIKeyExpiresDays = 1
	MaxAPIKeyExpiresDays = 3650

	auditCategorySecurity           = "security"
	auditEventKeyCreated            = "api_key.created"
	auditEventKeyPermissionsUpdated = "api_key.permissions_updated"
	auditEventKeyRevoked            = "api_key.revoked"
	auditEventKeyDeleted            = "api_key.deleted"
)

// CreateAPIKeyInput 定义创建分级 API Key 的入参。
type CreateAPIKeyInput struct {
	Name          string        `json:"name"`
	Scopes        []Scope       `json:"scopes"`
	FileOpsGrant  *FileOpsGrant `json:"fileops_grant,omitempty"`
	ExpiresAt     *time.Time    `json:"expires_at,omitempty"`
	ExpiresInDays *int          `json:"expires_in_days,omitempty"`
}

// APIKeyPermissions 仅包含可整体替换的授权，不允许修改密钥身份或有效期。
type APIKeyPermissions struct {
	Scopes       []Scope       `json:"scopes"`
	FileOpsGrant *FileOpsGrant `json:"fileops_grant,omitempty"`
}

// APIKeyView 为对外暴露的 API Key 元数据视图（绝不包含 key_hash 或明文密钥）。
type APIKeyView struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	KeyPrefix    string        `json:"key_prefix"`
	Scopes       []Scope       `json:"scopes"`
	FileOpsGrant *FileOpsGrant `json:"fileops_grant,omitempty"`
	ExpiresAt    *time.Time    `json:"expires_at,omitempty"`
	RevokedAt    *time.Time    `json:"revoked_at,omitempty"`
	LastUsedAt   *time.Time    `json:"last_used_at,omitempty"`
	CreatedAt    time.Time     `json:"created_at"`
	Active       bool          `json:"active"`
}

// 写动作仅由规范化权限派生，回收与受控还原共用独立授权。
func fileOpsActions(scopes []Scope) []string {
	var actions []string
	if slices.Contains(scopes, ScopeCloudOrganize) {
		actions = append(actions, "mkdir", "rename", "move", "move_and_rename")
	}
	if slices.Contains(scopes, ScopeCloudRecycle) {
		actions = append(actions, "recycle", "revert")
	}
	return actions
}

func normalizeFileOpsGrant(in *FileOpsGrant, actions []string) (*FileOpsGrant, error) {
	if len(actions) == 0 {
		if in != nil {
			return nil, fmt.Errorf("%w: fileops_grant requires a cloud scope", ErrInvalidInput)
		}
		return nil, nil
	}
	if in == nil {
		return nil, fmt.Errorf("%w: cloud scopes require fileops_grant", ErrInvalidInput)
	}
	grant := in.clone()
	slices.Sort(grant.AllowedRootCIDs)
	grant.AllowedRootCIDs = slices.Compact(grant.AllowedRootCIDs)
	if !grant.valid() {
		return nil, fmt.Errorf("%w: fileops_grant requires an account and 1 to %d distinct root CIDs (decimal uint64 without leading zeros)", ErrInvalidInput, MaxFileOpsRootCIDs)
	}
	return grant, nil
}

func upsertFileOpsGrant(ctx context.Context, conn *sql.Conn, keyID string, grant *FileOpsGrant, actions []string, now string) error {
	rootsJSON, err := json.Marshal(grant.AllowedRootCIDs)
	if err != nil {
		return err
	}
	actionsJSON, err := json.Marshal(actions)
	if err != nil {
		return err
	}
	// 只从现存账号写入，账号不存在时连同密钥变更一起回滚。
	res, err := conn.ExecContext(ctx, `
		INSERT INTO api_key_fileops_grants
			(api_key_id, account_id, allowed_root_cids_json, allowed_actions_json, created_at, updated_at)
		SELECT ?, id, ?, ?, ?, ? FROM accounts WHERE id = ?
		ON CONFLICT(api_key_id) DO UPDATE SET
			account_id = excluded.account_id,
			allowed_root_cids_json = excluded.allowed_root_cids_json,
			allowed_actions_json = excluded.allowed_actions_json,
			updated_at = excluded.updated_at`,
		keyID, string(rootsJSON), string(actionsJSON), now, now, grant.AccountID)
	if err != nil {
		return fmt.Errorf("save api key fileops grant: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%w: fileops_grant account does not exist", ErrInvalidInput)
	}
	return nil
}

// CreateAPIKey 签发新的分级 API Key：数据库仅落盘前缀与 SHA-256 摘要，明文 rawKey 仅在本次返回。
func (s *Service) CreateAPIKey(ctx context.Context, in CreateAPIKeyInput) (APIKeyView, string, error) {
	if s.db == nil {
		return APIKeyView{}, "", errors.New("database is not configured")
	}

	name, err := validateAPIKeyName(in.Name)
	if err != nil {
		return APIKeyView{}, "", err
	}

	scopes, err := NormalizeScopes(in.Scopes)
	if err != nil {
		return APIKeyView{}, "", err
	}
	actions := fileOpsActions(scopes)
	grant, err := normalizeFileOpsGrant(in.FileOpsGrant, actions)
	if err != nil {
		return APIKeyView{}, "", err
	}

	now := s.now().UTC()
	expiresAt, err := resolveAPIKeyExpiration(now, in.ExpiresAt, in.ExpiresInDays)
	if err != nil {
		return APIKeyView{}, "", err
	}

	rawKey, keyPrefix, err := generateAPIKeyMaterial()
	if err != nil {
		return APIKeyView{}, "", err
	}
	keyHash := hashToken(rawKey)

	scopesBytes, err := json.Marshal(scopes)
	if err != nil {
		return APIKeyView{}, "", fmt.Errorf("marshal api key scopes: %w", err)
	}

	id := uuid.NewString()
	nowStr := formatTimestamp(now)
	expVal := formatOptionalTimestamp(expiresAt)

	details := map[string]any{
		"api_key_id": id,
		"key_prefix": keyPrefix,
		"scopes":     scopes,
	}
	if expiresAt != nil {
		details["expires_at"] = formatTimestamp(*expiresAt)
	}
	detailsJSON := mustMarshalAuditJSON(details)
	summary := fmt.Sprintf("创建 API Key：%s（ID=%s，权限=%s）", redact.Text(name), id, formatScopeList(scopes, ","))

	if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(
			ctx,
			`INSERT INTO api_keys (id, name, key_prefix, key_hash, scopes_json, expires_at, revoked_at, last_used_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, NULL, NULL, ?)`,
			id,
			name,
			keyPrefix,
			keyHash,
			string(scopesBytes),
			expVal,
			nowStr,
		); err != nil {
			return fmt.Errorf("insert api key: %w", err)
		}
		if grant != nil {
			if err := upsertFileOpsGrant(ctx, conn, id, grant, actions, nowStr); err != nil {
				return err
			}
		}
		if err := insertSecurityAudit(ctx, conn, auditEventKeyCreated, summary, detailsJSON, nowStr); err != nil {
			return fmt.Errorf("record api key created audit: %w", err)
		}
		return nil
	}); err != nil {
		return APIKeyView{}, "", err
	}

	createdAt, _ := time.Parse(time.RFC3339Nano, nowStr)
	var expCopy *time.Time
	if expiresAt != nil {
		parsedExp, _ := time.Parse(time.RFC3339Nano, formatTimestamp(*expiresAt))
		expCopy = &parsedExp
	}

	view := APIKeyView{
		ID:           id,
		Name:         name,
		KeyPrefix:    keyPrefix,
		Scopes:       append([]Scope(nil), scopes...),
		FileOpsGrant: grant,
		ExpiresAt:    expCopy,
		CreatedAt:    createdAt.UTC(),
		Active:       true,
	}
	return view, rawKey, nil
}

// 用账号表的 ID 核验绑定账号仍存在。保留无绑定行，以便旧密钥正常使用、失效密钥仍可管理。
const apiKeyGrantJoin = `
	FROM api_keys k
	LEFT JOIN api_key_fileops_grants g ON g.api_key_id = k.id
	LEFT JOIN accounts a ON a.id = g.account_id`

const apiKeyViewQuery = `
	SELECT k.id, k.name, k.key_prefix, k.scopes_json, k.expires_at, k.revoked_at, k.last_used_at, k.created_at,
		a.id, g.allowed_root_cids_json, g.allowed_actions_json` + apiKeyGrantJoin

type storedFileOpsGrant struct {
	accountID, rootsJSON, actionsJSON sql.NullString
}

func (row storedFileOpsGrant) decode(scopes []Scope) (*FileOpsGrant, bool) {
	expected := fileOpsActions(scopes)
	if len(expected) == 0 {
		return nil, true
	}
	grant := &FileOpsGrant{AccountID: row.accountID.String}
	var actions []string
	if json.Unmarshal([]byte(row.rootsJSON.String), &grant.AllowedRootCIDs) != nil || !grant.valid() ||
		json.Unmarshal([]byte(row.actionsJSON.String), &actions) != nil || !slices.Equal(actions, expected) {
		return nil, false
	}
	return grant, true
}

// ListAPIKeys 返回全部 API Key 的脱敏元数据列表（按创建时间倒序，不含 key_hash 或明文）。
func (s *Service) ListAPIKeys(ctx context.Context) ([]APIKeyView, error) {
	if s.db == nil {
		return nil, errors.New("database is not configured")
	}
	rows, err := s.db.QueryContext(ctx, apiKeyViewQuery+` ORDER BY k.created_at DESC, k.id DESC`)
	if err != nil {
		return nil, fmt.Errorf("list api keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	now := s.now().UTC()
	out := make([]APIKeyView, 0)
	for rows.Next() {
		view, scanErr := scanAPIKeyRow(rows, now)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, view)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate api keys: %w", err)
	}
	return out, nil
}

// GetAPIKey 按 ID 查询单个 API Key 元数据视图；不存在返回 ErrAPIKeyNotFound。
func (s *Service) GetAPIKey(ctx context.Context, id string) (APIKeyView, error) {
	if s.db == nil {
		return APIKeyView{}, errors.New("database is not configured")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return APIKeyView{}, ErrAPIKeyNotFound
	}
	return queryAPIKey(ctx, s.db, id, s.now().UTC())
}

type apiKeyQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func queryAPIKey(ctx context.Context, db apiKeyQuerier, id string, now time.Time) (APIKeyView, error) {
	row := db.QueryRowContext(ctx, apiKeyViewQuery+` WHERE k.id = ?`, id)
	view, err := scanAPIKeyRow(row, now)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKeyView{}, ErrAPIKeyNotFound
	}
	return view, err
}

// UpdateAPIKeyPermissions 在同一写事务内检查有效性、替换权限和目录绑定并记录审计。
func (s *Service) UpdateAPIKeyPermissions(ctx context.Context, id string, in APIKeyPermissions) (APIKeyView, error) {
	if s.db == nil {
		return APIKeyView{}, errors.New("database is not configured")
	}
	if len(in.Scopes) == 0 {
		return APIKeyView{}, fmt.Errorf("%w: scopes must not be empty", ErrInvalidInput)
	}
	scopes, err := NormalizeScopes(in.Scopes)
	if err != nil {
		return APIKeyView{}, err
	}
	actions := fileOpsActions(scopes)
	grant, err := normalizeFileOpsGrant(in.FileOpsGrant, actions)
	if err != nil {
		return APIKeyView{}, err
	}
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return APIKeyView{}, fmt.Errorf("marshal api key scopes: %w", err)
	}

	var result APIKeyView
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		now := s.now().UTC()
		view, err := queryAPIKey(ctx, conn, strings.TrimSpace(id), now)
		if err != nil {
			return err
		}
		if !view.Active {
			return ErrAPIKeyInactive
		}
		sameGrant := view.FileOpsGrant.equal(grant)
		if sameGrant && slices.Equal(view.Scopes, scopes) {
			result = view
			return nil
		}

		nowStr := formatTimestamp(now)
		if _, err := conn.ExecContext(ctx, `UPDATE api_keys SET scopes_json = ? WHERE id = ?`, string(scopesJSON), view.ID); err != nil {
			return fmt.Errorf("update api key scopes: %w", err)
		}
		if grant != nil {
			if err := upsertFileOpsGrant(ctx, conn, view.ID, grant, actions, nowStr); err != nil {
				return err
			}
		} else if _, err := conn.ExecContext(ctx, `DELETE FROM api_key_fileops_grants WHERE api_key_id = ?`, view.ID); err != nil {
			return fmt.Errorf("remove api key fileops grant: %w", err)
		}

		details := mustMarshalAuditJSON(map[string]any{
			"api_key_id":            view.ID,
			"key_prefix":            view.KeyPrefix,
			"previous_scopes":       view.Scopes,
			"scopes":                scopes,
			"fileops_grant_changed": !sameGrant,
		})
		summary := fmt.Sprintf("修改 API Key 权限：%s（ID=%s，权限=%s）", redact.Text(view.Name), view.ID, formatScopeList(scopes, ","))
		if err := insertSecurityAudit(ctx, conn, auditEventKeyPermissionsUpdated, summary, details, nowStr); err != nil {
			return fmt.Errorf("record api key permissions audit: %w", err)
		}
		view.Scopes, view.FileOpsGrant = scopes, grant
		result = view
		return nil
	})
	if err != nil {
		return APIKeyView{}, err
	}
	return result, nil
}

// RevokeAPIKey 立即吊销指定 API Key（对已吊销密钥幂等返回当前状态），并写入安全审计事件。
func (s *Service) RevokeAPIKey(ctx context.Context, id string) (APIKeyView, error) {
	if s.db == nil {
		return APIKeyView{}, errors.New("database is not configured")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return APIKeyView{}, ErrAPIKeyNotFound
	}

	now := s.now().UTC()
	nowStr := formatTimestamp(now)
	var result APIKeyView

	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		view, err := queryAPIKey(ctx, conn, id, now)
		if err != nil {
			return err
		}

		// 已吊销时保持幂等，不覆盖既有 revoked_at 也不重复写审计事件。
		if view.RevokedAt != nil {
			view.Active = false
			result = view
			return nil
		}

		if _, err := conn.ExecContext(ctx, `UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, nowStr, id); err != nil {
			return fmt.Errorf("revoke api key: %w", err)
		}

		detailsJSON := mustMarshalAuditJSON(map[string]any{
			"api_key_id": view.ID,
			"key_prefix": view.KeyPrefix,
		})
		summary := fmt.Sprintf("吊销 API Key：%s（ID=%s）", redact.Text(view.Name), view.ID)
		if err := insertSecurityAudit(ctx, conn, auditEventKeyRevoked, summary, detailsJSON, nowStr); err != nil {
			return fmt.Errorf("record api key revoked audit: %w", err)
		}

		revokedAt, _ := time.Parse(time.RFC3339Nano, nowStr)
		revUTC := revokedAt.UTC()
		view.RevokedAt = &revUTC
		view.Active = false
		result = view
		return nil
	})
	if err != nil {
		return APIKeyView{}, err
	}
	return result, nil
}

// DeleteAPIKey 永久删除指定 API Key 并写入安全审计事件；不存在返回 ErrAPIKeyNotFound。
func (s *Service) DeleteAPIKey(ctx context.Context, id string) error {
	if s.db == nil {
		return errors.New("database is not configured")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrAPIKeyNotFound
	}

	nowStr := formatTimestamp(s.now().UTC())
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var name, keyPrefix string
		err := conn.QueryRowContext(ctx, `SELECT name, key_prefix FROM api_keys WHERE id = ?`, id).Scan(&name, &keyPrefix)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAPIKeyNotFound
		}
		if err != nil {
			return fmt.Errorf("lookup api key before delete: %w", err)
		}

		res, err := conn.ExecContext(ctx, `DELETE FROM api_keys WHERE id = ?`, id)
		if err != nil {
			return fmt.Errorf("delete api key: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			return ErrAPIKeyNotFound
		}

		detailsJSON := mustMarshalAuditJSON(map[string]any{
			"api_key_id": id,
			"key_prefix": keyPrefix,
		})
		summary := fmt.Sprintf("删除 API Key：%s（ID=%s）", redact.Text(name), id)
		if err := insertSecurityAudit(ctx, conn, auditEventKeyDeleted, summary, detailsJSON, nowStr); err != nil {
			return fmt.Errorf("record api key deleted audit: %w", err)
		}
		return nil
	})
}

// ValidateAPIKey 校验 Bearer API Key 有效性并更新 last_used_at；
// 缺失、非法前缀、不存在、已吊销、已过期或权限记录损坏均统一返回 ErrUnauthorized。
func (s *Service) ValidateAPIKey(ctx context.Context, rawKey string) (Principal, error) {
	if s.db == nil {
		return Principal{}, errors.New("database is not configured")
	}
	if strings.TrimSpace(rawKey) == "" || !strings.HasPrefix(rawKey, APIKeyPrefix) || len(rawKey) <= len(APIKeyPrefix) {
		return Principal{}, ErrUnauthorized
	}

	keyHash := hashToken(rawKey)
	now := s.now().UTC()

	var (
		id, name, keyPrefix, scopesJSON string
		expiresAtNS, revokedAtNS        sql.NullString
		stored                          storedFileOpsGrant
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT k.id, k.name, k.key_prefix, k.scopes_json, k.expires_at, k.revoked_at,
			a.id, g.allowed_root_cids_json, g.allowed_actions_json`+apiKeyGrantJoin+` WHERE k.key_hash = ?`, keyHash).
		Scan(&id, &name, &keyPrefix, &scopesJSON, &expiresAtNS, &revokedAtNS, &stored.accountID, &stored.rootsJSON, &stored.actionsJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, ErrUnauthorized
	}
	if err != nil {
		return Principal{}, fmt.Errorf("lookup api key: %w", err)
	}

	if revokedAtNS.Valid && strings.TrimSpace(revokedAtNS.String) != "" {
		return Principal{}, ErrUnauthorized
	}

	expiresAt, err := parseOptionalTimestamp(expiresAtNS)
	if err != nil {
		return Principal{}, ErrUnauthorized
	}
	if expiresAt != nil && !expiresAt.After(now) {
		return Principal{}, ErrUnauthorized
	}

	scopes, err := parseStoredScopes(scopesJSON)
	if err != nil {
		return Principal{}, ErrUnauthorized
	}
	grant, ok := stored.decode(scopes)
	if !ok {
		return Principal{}, ErrUnauthorized
	}

	// 轻量更新最近使用时间，更新失败不影响本次鉴权成功。
	_, _ = s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ? AND revoked_at IS NULL`, formatTimestamp(now), id)

	return Principal{
		Kind:         AuthKindAPIKey,
		APIKeyID:     id,
		APIKeyName:   name,
		KeyPrefix:    keyPrefix,
		Scopes:       scopes,
		FileOpsGrant: grant,
	}, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAPIKeyRow(scanner rowScanner, now time.Time) (APIKeyView, error) {
	var (
		id, name, keyPrefix, scopesJSON, createdAtStr string
		expiresAtNS, revokedAtNS, lastUsedAtNS        sql.NullString
		stored                                        storedFileOpsGrant
	)
	if err := scanner.Scan(
		&id,
		&name,
		&keyPrefix,
		&scopesJSON,
		&expiresAtNS,
		&revokedAtNS,
		&lastUsedAtNS,
		&createdAtStr,
		&stored.accountID,
		&stored.rootsJSON,
		&stored.actionsJSON,
	); err != nil {
		return APIKeyView{}, err
	}

	createdAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(createdAtStr))
	if err != nil {
		return APIKeyView{}, fmt.Errorf("parse api key created_at: %w", err)
	}
	expiresAt, err := parseOptionalTimestamp(expiresAtNS)
	if err != nil {
		return APIKeyView{}, fmt.Errorf("parse api key expires_at: %w", err)
	}
	revokedAt, err := parseOptionalTimestamp(revokedAtNS)
	if err != nil {
		return APIKeyView{}, fmt.Errorf("parse api key revoked_at: %w", err)
	}
	lastUsedAt, err := parseOptionalTimestamp(lastUsedAtNS)
	if err != nil {
		return APIKeyView{}, fmt.Errorf("parse api key last_used_at: %w", err)
	}

	scopes, err := parseStoredScopes(scopesJSON)
	if err != nil {
		return APIKeyView{}, fmt.Errorf("parse api key scopes: %w", err)
	}

	grant, valid := stored.decode(scopes)
	active := valid && revokedAt == nil && (expiresAt == nil || expiresAt.After(now))
	return APIKeyView{
		ID:           id,
		Name:         name,
		KeyPrefix:    keyPrefix,
		Scopes:       scopes,
		FileOpsGrant: grant,
		ExpiresAt:    expiresAt,
		RevokedAt:    revokedAt,
		LastUsedAt:   lastUsedAt,
		CreatedAt:    createdAt.UTC(),
		Active:       active,
	}, nil
}

func (s *Service) withImmediateTx(ctx context.Context, fn func(conn *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire db conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin immediate transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	if err := fn(conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit immediate transaction: %w", err)
	}
	committed = true
	return nil
}

func insertSecurityAudit(ctx context.Context, conn *sql.Conn, eventType, summary, detailsJSON, createdAt string) error {
	_, err := conn.ExecContext(
		ctx,
		`INSERT INTO audit_events (id, category, severity, event_type, summary, details_json, created_at)
		 VALUES (?, ?, 'info', ?, ?, ?, ?)`,
		uuid.NewString(),
		auditCategorySecurity,
		eventType,
		summary,
		detailsJSON,
		createdAt,
	)
	return err
}

func generateAPIKeyMaterial() (rawKey string, keyPrefix string, err error) {
	rawBytes := make([]byte, APIKeyRandomBytes)
	if _, err := io.ReadFull(rand.Reader, rawBytes); err != nil {
		return "", "", fmt.Errorf("generate api key random bytes: %w", err)
	}
	rawKey = APIKeyPrefix + base64.RawURLEncoding.EncodeToString(rawBytes)
	if len(rawKey) < APIKeyDisplayPrefixLen {
		return "", "", errors.New("generated api key shorter than display prefix length")
	}
	keyPrefix = rawKey[:APIKeyDisplayPrefixLen]
	return rawKey, keyPrefix, nil
}

func validateAPIKeyName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(name)
	if n < MinAPIKeyNameLen || n > MaxAPIKeyNameLen {
		return "", fmt.Errorf("%w: api key name must be between %d and %d characters", ErrInvalidInput, MinAPIKeyNameLen, MaxAPIKeyNameLen)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: api key name must not contain control characters", ErrInvalidInput)
		}
	}
	return name, nil
}

func resolveAPIKeyExpiration(now time.Time, expiresAt *time.Time, expiresInDays *int) (*time.Time, error) {
	if expiresAt != nil && expiresInDays != nil {
		return nil, fmt.Errorf("%w: expires_at and expires_in_days cannot both be set", ErrInvalidInput)
	}
	if expiresAt != nil {
		exp := expiresAt.UTC()
		if exp.IsZero() || !exp.After(now) {
			return nil, fmt.Errorf("%w: expires_at must be in the future", ErrInvalidInput)
		}
		return &exp, nil
	}
	if expiresInDays != nil {
		days := *expiresInDays
		if days < MinAPIKeyExpiresDays || days > MaxAPIKeyExpiresDays {
			return nil, fmt.Errorf("%w: expires_in_days must be between %d and %d", ErrInvalidInput, MinAPIKeyExpiresDays, MaxAPIKeyExpiresDays)
		}
		exp := now.Add(time.Duration(days) * 24 * time.Hour)
		return &exp, nil
	}
	return nil, nil
}

func parseStoredScopes(scopesJSON string) ([]Scope, error) {
	var raw []Scope
	if err := json.Unmarshal([]byte(scopesJSON), &raw); err != nil {
		return nil, fmt.Errorf("%w: decode scopes_json: %v", ErrInvalidScope, err)
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty stored scopes", ErrInvalidScope)
	}
	return NormalizeScopes(raw)
}

func parseOptionalTimestamp(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ns.String))
	if err != nil {
		return nil, err
	}
	utc := t.UTC()
	return &utc, nil
}

func formatOptionalTimestamp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTimestamp(*t)
}

func formatScopeList(scopes []Scope, sep string) string {
	parts := make([]string, len(scopes))
	for i, s := range scopes {
		parts[i] = string(s)
	}
	return strings.Join(parts, sep)
}

func mustMarshalAuditJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
