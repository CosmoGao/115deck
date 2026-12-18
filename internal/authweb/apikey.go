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

	auditCategorySecurity = "security"
	auditEventKeyCreated  = "api_key.created"
	auditEventKeyRevoked  = "api_key.revoked"
	auditEventKeyDeleted  = "api_key.deleted"
)

// CreateAPIKeyInput 定义创建分级 API Key 的入参。
type CreateAPIKeyInput struct {
	Name          string     `json:"name"`
	Scopes        []Scope    `json:"scopes"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	ExpiresInDays *int       `json:"expires_in_days,omitempty"`
}

// APIKeyView 为对外暴露的 API Key 元数据视图（绝不包含 key_hash 或明文密钥）。
type APIKeyView struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	KeyPrefix  string     `json:"key_prefix"`
	Scopes     []Scope    `json:"scopes"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	Active     bool       `json:"active"`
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
	summary := fmt.Sprintf("创建 API Key：%s（ID=%s，权限=%s）", redact.Text(name), id, formatScopeList(scopes))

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
		ID:        id,
		Name:      name,
		KeyPrefix: keyPrefix,
		Scopes:    append([]Scope(nil), scopes...),
		ExpiresAt: expCopy,
		CreatedAt: createdAt.UTC(),
		Active:    true,
	}
	return view, rawKey, nil
}

// ListAPIKeys 返回全部 API Key 的脱敏元数据列表（按创建时间倒序，不含 key_hash 或明文）。
func (s *Service) ListAPIKeys(ctx context.Context) ([]APIKeyView, error) {
	if s.db == nil {
		return nil, errors.New("database is not configured")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, key_prefix, scopes_json, expires_at, revoked_at, last_used_at, created_at
		FROM api_keys
		ORDER BY created_at DESC, id DESC
	`)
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
	now := s.now().UTC()
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, key_prefix, scopes_json, expires_at, revoked_at, last_used_at, created_at
		FROM api_keys
		WHERE id = ?
	`, id)
	view, err := scanAPIKeyRow(row, now)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKeyView{}, ErrAPIKeyNotFound
	}
	if err != nil {
		return APIKeyView{}, err
	}
	return view, nil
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
		row := conn.QueryRowContext(ctx, `
			SELECT id, name, key_prefix, scopes_json, expires_at, revoked_at, last_used_at, created_at
			FROM api_keys
			WHERE id = ?
		`, id)
		view, err := scanAPIKeyRow(row, now)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAPIKeyNotFound
		}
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
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, name, key_prefix, scopes_json, expires_at, revoked_at
		FROM api_keys
		WHERE key_hash = ?
	`, keyHash).Scan(&id, &name, &keyPrefix, &scopesJSON, &expiresAtNS, &revokedAtNS)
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

	// 轻量更新最近使用时间，更新失败不影响本次鉴权成功。
	_, _ = s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ? AND revoked_at IS NULL`, formatTimestamp(now), id)

	return Principal{
		Kind:       AuthKindAPIKey,
		APIKeyID:   id,
		APIKeyName: name,
		KeyPrefix:  keyPrefix,
		Scopes:     scopes,
	}, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAPIKeyRow(scanner rowScanner, now time.Time) (APIKeyView, error) {
	var (
		id, name, keyPrefix, scopesJSON, createdAtStr string
		expiresAtNS, revokedAtNS, lastUsedAtNS        sql.NullString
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

	active := revokedAt == nil && (expiresAt == nil || expiresAt.After(now))
	return APIKeyView{
		ID:         id,
		Name:       name,
		KeyPrefix:  keyPrefix,
		Scopes:     scopes,
		ExpiresAt:  expiresAt,
		RevokedAt:  revokedAt,
		LastUsedAt: lastUsedAt,
		CreatedAt:  createdAt.UTC(),
		Active:     active,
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

func formatScopeList(scopes []Scope) string {
	parts := make([]string, len(scopes))
	for i, s := range scopes {
		parts[i] = string(s)
	}
	return strings.Join(parts, ",")
}

func mustMarshalAuditJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}
