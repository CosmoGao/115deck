package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/provider/openapi"
)

const (
	// DefaultPKCESessionTTL PKCE 内存会话默认短 TTL（严禁将 code_verifier 落盘）。
	DefaultPKCESessionTTL = 5 * time.Minute
)

// OpenAPIAuthClient 定义 PKCE 扫码授权所需的上游 OpenAPI 接口（由 openapi.Client 实现）。
type OpenAPIAuthClient interface {
	AuthDeviceCode(ctx context.Context, clientID, codeChallenge, method string) (*openapi.DeviceCodeResult, error)
	QRCodeStatus(ctx context.Context, uid string, ts int64, sign string) (*openapi.QRCodeStatusResult, error)
	DeviceCodeToToken(ctx context.Context, uid, codeVerifier string) (*openapi.TokenResult, error)
}

// PKCEStartResult 返回给上层/前端用于展示扫码二维码的会话视图（绝不包含 code_verifier）。
type PKCEStartResult struct {
	SessionID string    `json:"session_id"`
	AccountID string    `json:"account_id"`
	UID       string    `json:"uid"`
	QRCode    string    `json:"qrcode"`
	ExpiresAt time.Time `json:"expires_at"`
}

// PKCEPollResult 返回 PKCE 扫码轮询状态。
type PKCEPollResult struct {
	SessionID    string    `json:"session_id"`
	Status       QRStatus  `json:"status"`
	Message      string    `json:"message,omitempty"`
	TokenVersion int64     `json:"token_version,omitempty"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
}

type pkceSession struct {
	id        string
	accountID string
	appID     string
	uid       string
	qrTime    int64
	sign      string
	verifier  []byte // 仅驻留内存，换票完成/过期/取消后立即覆写清零并删除。
	expiresAt time.Time
}

// wipe 覆写擦除内存中的 code_verifier 字节切片。
func (s *pkceSession) wipe() {
	if s == nil {
		return
	}
	clear(s.verifier)
	s.verifier = nil
}

// PKCEManager 管理 115 OpenAPI OAuth PKCE 扫码授权生命周期。
type PKCEManager struct {
	client       OpenAPIAuthClient
	tokenManager *TokenManager
	sessionTTL   time.Duration
	now          func() time.Time

	mu       sync.Mutex
	sessions map[string]*pkceSession
}

// NewPKCEManager 创建 PKCE 授权管理器。
func NewPKCEManager(client OpenAPIAuthClient, tokenManager *TokenManager, ttl time.Duration, clock func() time.Time) *PKCEManager {
	if ttl <= 0 {
		ttl = DefaultPKCESessionTTL
	}
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &PKCEManager{
		client:       client,
		tokenManager: tokenManager,
		sessionTTL:   ttl,
		now:          clock,
		sessions:     make(map[string]*pkceSession),
	}
}

// ComputeCodeChallenge 按 RFC 7636 计算 base64url(SHA256(code_verifier))（无 padding）。
func ComputeCodeChallenge(codeVerifier string) string {
	sum := sha256.Sum256([]byte(codeVerifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// GenerateCodeVerifier 使用加密安全随机源生成 86 字符高熵 URL-safe code_verifier（满足 RFC 7636 43~128 长度要求）。
func GenerateCodeVerifier() ([]byte, error) {
	raw := make([]byte, 64)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("generate pkce code_verifier: %w", err)
	}
	encoded := make([]byte, base64.RawURLEncoding.EncodedLen(len(raw)))
	base64.RawURLEncoding.Encode(encoded, raw)
	clear(raw)
	return encoded, nil
}

// Start 发起 PKCE 设备码扫码授权；appID 必须由用户在运行时显式提供，严禁使用硬编码公共 AppID。
func (m *PKCEManager) Start(ctx context.Context, accountID, appID string) (*PKCEStartResult, error) {
	trimmedAppID := strings.TrimSpace(appID)
	if trimmedAppID == "" {
		return nil, ErrInvalidAppID
	}
	if err := ValidateAccountIDForFilename(accountID); err != nil {
		return nil, err
	}

	verifier, err := GenerateCodeVerifier()
	if err != nil {
		return nil, err
	}
	challenge := ComputeCodeChallenge(string(verifier))

	devResp, err := m.client.AuthDeviceCode(ctx, trimmedAppID, challenge, "sha256")
	if err != nil {
		clear(verifier)
		return nil, err
	}

	now := m.now()
	sessionID := uuid.NewString()
	expiresAt := now.Add(m.sessionTTL)

	m.mu.Lock()
	m.purgeExpiredLocked(now)
	m.sessions[sessionID] = &pkceSession{
		id:        sessionID,
		accountID: accountID,
		appID:     trimmedAppID,
		uid:       devResp.UID,
		qrTime:    devResp.Time,
		sign:      devResp.Sign,
		verifier:  verifier,
		expiresAt: expiresAt,
	}
	m.mu.Unlock()

	return &PKCEStartResult{
		SessionID: sessionID,
		AccountID: accountID,
		UID:       devResp.UID,
		QRCode:    devResp.QRCode,
		ExpiresAt: expiresAt,
	}, nil
}

// Poll 轮询指定 PKCE 会话状态；用户确认后自动换票、落盘加密并立刻擦除内存中的 code_verifier。
func (m *PKCEManager) Poll(ctx context.Context, sessionID string) (*PKCEPollResult, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return nil, ErrQRSessionNotFound
	}
	now := m.now()
	if !now.Before(sess.expiresAt) {
		delete(m.sessions, sessionID)
		sess.wipe()
		m.mu.Unlock()
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusExpired,
			Message:   "pkce authorization session expired",
		}, nil
	}
	uid, qrTime, sign := sess.uid, sess.qrTime, sess.sign
	m.mu.Unlock()

	statusResp, err := m.client.QRCodeStatus(ctx, uid, qrTime, sign)
	if err != nil {
		return nil, err
	}

	switch statusResp.Status {
	case 0:
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusWaiting,
			Message:   statusResp.Message,
		}, nil
	case 1:
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusScanned,
			Message:   statusResp.Message,
		}, nil
	case -1:
		m.deleteAndWipe(sessionID)
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusExpired,
			Message:   statusResp.Message,
		}, nil
	case -2:
		m.deleteAndWipe(sessionID)
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusCancelled,
			Message:   statusResp.Message,
		}, nil
	case 2:
		// 取出并立刻移出活跃会话表，无论换票成功或失败都在 defer 中擦除 code_verifier。
		consumed := m.takeSession(sessionID)
		if consumed == nil {
			return nil, ErrQRSessionNotFound
		}
		defer consumed.wipe()

		tok, err := m.client.DeviceCodeToToken(ctx, consumed.uid, string(consumed.verifier))
		if err != nil {
			return nil, err
		}
		snap, err := m.tokenManager.SaveInitialTokens(ctx, consumed.accountID, consumed.appID, tok)
		if err != nil {
			return nil, err
		}
		return &PKCEPollResult{
			SessionID:    sessionID,
			Status:       QRStatusAuthorized,
			Message:      "authorized",
			TokenVersion: snap.TokenVersion,
			ExpiresAt:    snap.ExpiresAt,
		}, nil
	default:
		return &PKCEPollResult{
			SessionID: sessionID,
			Status:    QRStatusWaiting,
			Message:   statusResp.Message,
		}, nil
	}
}

// Cancel 主动取消并擦除指定 PKCE 授权会话。
func (m *PKCEManager) Cancel(sessionID string) {
	m.deleteAndWipe(sessionID)
}

// ActiveSessionCount 返回当前内存中尚未结束的 PKCE 会话数量。
func (m *PKCEManager) ActiveSessionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purgeExpiredLocked(m.now())
	return len(m.sessions)
}

func (m *PKCEManager) takeSession(sessionID string) *pkceSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	return sess
}

func (m *PKCEManager) deleteAndWipe(sessionID string) {
	if sess := m.takeSession(sessionID); sess != nil {
		sess.wipe()
	}
}

func (m *PKCEManager) purgeExpiredLocked(now time.Time) {
	for id, sess := range m.sessions {
		if !now.Before(sess.expiresAt) {
			delete(m.sessions, id)
			sess.wipe()
		}
	}
}
