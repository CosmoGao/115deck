package authweb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/google/uuid"
)

const (
	SessionCookieName = "deck_session"
	DefaultSessionTTL = 7 * 24 * time.Hour
	MinUsernameLen    = 3
	MaxUsernameLen    = 64
	MinPasswordLen    = 8

	// 定宽 UTC 纳秒时间戳格式，确保 SQLite 字符串字典序与真实时间序严格一致。
	utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"
)

var (
	ErrAlreadyInitialized = errors.New("admin account is already initialized")
	ErrNotInitialized     = errors.New("admin account has not been initialized yet")
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrUnauthorized       = errors.New("authentication required")
	ErrInvalidInput       = errors.New("invalid credentials input")
)

type ctxKey struct{}

// User 表示当前已认证的管理员信息。
type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
}

// Service 管理内网轻量管理员认证与会话生命周期。
type Service struct {
	db                *db.DB
	allowInsecureHTTP bool
	sessionTTL        time.Duration
	now               func() time.Time
}

// NewService 创建管理员认证服务。
func NewService(database *db.DB, allowInsecureHTTP bool) *Service {
	return &Service{
		db:                database,
		allowInsecureHTTP: allowInsecureHTTP,
		sessionTTL:        DefaultSessionTTL,
		now:               func() time.Time { return time.Now().UTC() },
	}
}

// AllowInsecureHTTP 返回是否允许非 HTTPS 下发会话 Cookie。
func (s *Service) AllowInsecureHTTP() bool {
	return s.allowInsecureHTTP
}

// IsInitialized 返回是否已完成首次管理员初始化。
func (s *Service) IsInitialized(ctx context.Context) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM admin_users`).Scan(&count); err != nil {
		return false, fmt.Errorf("count admin users: %w", err)
	}
	return count > 0, nil
}

// SetupAdmin 执行首次管理员账号初始化；若已存在管理员则返回 ErrAlreadyInitialized。
func (s *Service) SetupAdmin(ctx context.Context, username, password string) (User, error) {
	username = strings.TrimSpace(username)
	if err := validateUsername(username); err != nil {
		return User{}, err
	}
	if err := validatePassword(password); err != nil {
		return User{}, err
	}

	hash, err := HashPassword(password)
	if err != nil {
		return User{}, fmt.Errorf("hash password: %w", err)
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return User{}, fmt.Errorf("acquire db conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return User{}, fmt.Errorf("begin setup transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var count int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(1) FROM admin_users`).Scan(&count); err != nil {
		return User{}, fmt.Errorf("check existing admin users: %w", err)
	}
	if count > 0 {
		return User{}, ErrAlreadyInitialized
	}

	nowStr := formatTimestamp(s.now())
	user := User{
		ID:       uuid.NewString(),
		Username: username,
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO admin_users (id, username, password_hash, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		user.ID,
		user.Username,
		hash,
		nowStr,
		nowStr,
	); err != nil {
		return User{}, fmt.Errorf("insert admin user: %w", err)
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return User{}, fmt.Errorf("commit admin setup: %w", err)
	}
	committed = true
	return user, nil
}

// EnsureBootstrapAdmin 在环境变量提供了初始管理员且尚未初始化时自动创建管理员。
func (s *Service) EnsureBootstrapAdmin(ctx context.Context, username, password string) error {
	if strings.TrimSpace(username) == "" && password == "" {
		return nil
	}
	_, err := s.SetupAdmin(ctx, username, password)
	if errors.Is(err, ErrAlreadyInitialized) {
		return nil
	}
	return err
}

// Authenticate 校验管理员用户名与密码。
func (s *Service) Authenticate(ctx context.Context, username, password string) (User, error) {
	initialized, err := s.IsInitialized(ctx)
	if err != nil {
		return User{}, err
	}
	if !initialized {
		return User{}, ErrNotInitialized
	}

	username = strings.TrimSpace(username)
	var user User
	var hash string
	err = s.db.QueryRowContext(
		ctx,
		`SELECT id, username, password_hash FROM admin_users WHERE username = ?`,
		username,
	).Scan(&user.ID, &user.Username, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, fmt.Errorf("query admin user: %w", err)
	}

	ok, err := VerifyPassword(password, hash)
	if err != nil || !ok {
		return User{}, ErrInvalidCredentials
	}
	return user, nil
}

// CreateSession 为指定管理员签发高熵随机 Session Token 并落库其 SHA-256 摘要。
func (s *Service) CreateSession(ctx context.Context, userID string) (string, time.Time, error) {
	rawBytes := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, rawBytes); err != nil {
		return "", time.Time{}, fmt.Errorf("generate session token: %w", err)
	}
	rawToken := base64.RawURLEncoding.EncodeToString(rawBytes)
	tokenHash := hashToken(rawToken)

	now := s.now()
	expiresAt := now.Add(s.sessionTTL)
	nowStr := formatTimestamp(now)
	expStr := formatTimestamp(expiresAt)

	// 顺带清理已过期会话，保持表整洁。
	_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, nowStr)

	if _, err := s.db.ExecContext(
		ctx,
		`INSERT INTO sessions (id, user_id, token_hash, expires_at, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?)`,
		uuid.NewString(),
		userID,
		tokenHash,
		expStr,
		nowStr,
		nowStr,
	); err != nil {
		return "", time.Time{}, fmt.Errorf("insert session: %w", err)
	}

	return rawToken, expiresAt, nil
}

// ValidateSession 根据原始 Token 校验会话有效性并返回管理员信息。
func (s *Service) ValidateSession(ctx context.Context, rawToken string) (User, error) {
	if strings.TrimSpace(rawToken) == "" {
		return User{}, ErrUnauthorized
	}
	tokenHash := hashToken(rawToken)
	now := s.now()

	var user User
	var sessionID string
	var expiresAtStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT s.id, u.id, u.username, s.expires_at
		FROM sessions s
		JOIN admin_users u ON u.id = s.user_id
		WHERE s.token_hash = ?
	`, tokenHash).Scan(&sessionID, &user.ID, &user.Username, &expiresAtStr)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, fmt.Errorf("lookup session: %w", err)
	}

	expiresAt, err := time.Parse(time.RFC3339Nano, expiresAtStr)
	if err != nil || !expiresAt.After(now) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID)
		return User{}, ErrUnauthorized
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ?`, formatTimestamp(now), sessionID)
	return user, nil
}

// DeleteSession 注销指定 Token 对应的会话。
func (s *Service) DeleteSession(ctx context.Context, rawToken string) error {
	if strings.TrimSpace(rawToken) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, hashToken(rawToken))
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	return nil
}

// ChangePassword 校验旧密码后更新管理员密码，并注销除当前会话外的其他会话。
func (s *Service) ChangePassword(ctx context.Context, userID, currentPassword, newPassword, keepRawToken string) error {
	if err := validatePassword(newPassword); err != nil {
		return err
	}
	var currentHash string
	if err := s.db.QueryRowContext(ctx, `SELECT password_hash FROM admin_users WHERE id = ?`, userID).Scan(&currentHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnauthorized
		}
		return fmt.Errorf("load admin password hash: %w", err)
	}
	ok, err := VerifyPassword(currentPassword, currentHash)
	if err != nil || !ok {
		return ErrInvalidCredentials
	}
	newHash, err := HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}
	nowStr := formatTimestamp(s.now())
	if _, err := s.db.ExecContext(ctx, `UPDATE admin_users SET password_hash = ?, updated_at = ? WHERE id = ?`, newHash, nowStr, userID); err != nil {
		return fmt.Errorf("update admin password: %w", err)
	}
	if keepRawToken != "" {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash != ?`, userID, hashToken(keepRawToken))
	} else {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	}
	return nil
}

// BuildSessionCookie 构造遵循 HttpOnly + SameSite=Lax + 默认 Secure 的会话 Cookie。
func (s *Service) BuildSessionCookie(rawToken string, expiresAt time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    rawToken,
		Path:     "/",
		Expires:  expiresAt.UTC(),
		MaxAge:   int(time.Until(expiresAt).Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   !s.allowInsecureHTTP,
	}
}

// BuildClearCookie 构造用于登出清理浏览器会话的 Cookie。
func (s *Service) BuildClearCookie() *http.Cookie {
	return &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   !s.allowInsecureHTTP,
	}
}

// UserFromContext 从请求上下文读取已认证的管理员对象。
// 对 API Key 认证的请求严格返回 false，避免误触发仅限管理员会话的逻辑。
func UserFromContext(ctx context.Context) (User, bool) {
	if ctx == nil {
		return User{}, false
	}
	if p, ok := PrincipalFromContext(ctx); ok {
		if p.IsAdminSession() {
			return *p.User, true
		}
		return User{}, false
	}
	u, ok := ctx.Value(ctxKey{}).(User)
	return u, ok
}

func withUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func hashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(utcTimestampLayout)
}

func validateUsername(username string) error {
	if len(username) < MinUsernameLen || len(username) > MaxUsernameLen {
		return fmt.Errorf("%w: username must be between %d and %d characters", ErrInvalidInput, MinUsernameLen, MaxUsernameLen)
	}
	if strings.ContainsAny(username, " \t\r\n") {
		return fmt.Errorf("%w: username must not contain whitespace", ErrInvalidInput)
	}
	return nil
}

func validatePassword(password string) error {
	if len(password) < MinPasswordLen {
		return fmt.Errorf("%w: password must be at least %d characters", ErrInvalidInput, MinPasswordLen)
	}
	return nil
}
