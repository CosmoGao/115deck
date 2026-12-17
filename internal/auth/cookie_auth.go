package auth

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
)

const (
	// DefaultCookieQRTTL 独立端扫码会话默认 TTL。
	DefaultCookieQRTTL = 5 * time.Minute
	// DefaultCookieProbeInterval 独立端 Cookie 低频探活默认周期（每 6 小时）。
	DefaultCookieProbeInterval = 6 * time.Hour
)

// CookieAuthClient 定义独立端扫码登录所需协议接口（由 cookie.Client 实现）。
type CookieAuthClient interface {
	StartQRCode(ctx context.Context, channel string) (*cookie.QRCodeStartResult, error)
	PollQRCode(ctx context.Context, uid string, ts int64, sign string) (*cookie.QRCodePollResult, error)
	ExchangeQRCode(ctx context.Context, channel, uid string) (*cookie.CookieSet, error)
}

// CookieQRStartResult 返回给前端渲染独立端登录二维码的会话信息。
type CookieQRStartResult struct {
	SessionID     string    `json:"session_id"`
	AccountID     string    `json:"account_id"`
	ClientChannel string    `json:"client_channel"`
	UID           string    `json:"uid"`
	QRCode        string    `json:"qrcode"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// CookieQRPollResult 返回独立端扫码轮询状态。
type CookieQRPollResult struct {
	SessionID     string   `json:"session_id"`
	ClientChannel string   `json:"client_channel"`
	Status        QRStatus `json:"status"`
	Message       string   `json:"message,omitempty"`
	UserID        string   `json:"user_id,omitempty"`
}

type cookieQRSession struct {
	id            string
	accountID     string
	clientChannel string
	uid           string
	qrTime        int64
	sign          string
	expiresAt     time.Time
}

// CookieManagerConfig 配置独立端扫码 Cookie 认证与低频探活守护。
type CookieManagerConfig struct {
	Store          *Store
	AuthClient     CookieAuthClient
	EventBus       events.Bus
	QRSessionTTL   time.Duration
	ProbeInterval  time.Duration
	Clock          func() time.Time
	ValidateCookie func(ctx context.Context, cs cookie.CookieSet) (*provider.UserInfo, error)
}

// CookieManager 管理独立端二维码扫码登录、应急 Cookie 导入校验与低频探活守护。
type CookieManager struct {
	store          *Store
	authClient     CookieAuthClient
	eventBus       events.Bus
	qrTTL          time.Duration
	probeInterval  time.Duration
	now            func() time.Time
	validateCookie func(ctx context.Context, cs cookie.CookieSet) (*provider.UserInfo, error)

	mu       sync.Mutex
	sessions map[string]*cookieQRSession
}

// NewCookieManager 创建独立端 Cookie 认证守护管理器。
func NewCookieManager(cfg CookieManagerConfig) *CookieManager {
	qrTTL := cfg.QRSessionTTL
	if qrTTL <= 0 {
		qrTTL = DefaultCookieQRTTL
	}
	probeInterval := cfg.ProbeInterval
	if probeInterval <= 0 {
		probeInterval = DefaultCookieProbeInterval
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &CookieManager{
		store:          cfg.Store,
		authClient:     cfg.AuthClient,
		eventBus:       cfg.EventBus,
		qrTTL:          qrTTL,
		probeInterval:  probeInterval,
		now:            clock,
		validateCookie: cfg.ValidateCookie,
		sessions:       make(map[string]*cookieQRSession),
	}
}

// StartQR 发起指定独立端（默认 alipaymini）的二维码扫码登录会话。
func (m *CookieManager) StartQR(ctx context.Context, accountID, channel string) (*CookieQRStartResult, error) {
	if err := ValidateAccountIDForFilename(accountID); err != nil {
		return nil, err
	}
	ch, err := ValidateClientChannel(channel)
	if err != nil {
		return nil, err
	}
	if m.authClient == nil {
		return nil, errors.New("cookie auth client is not configured")
	}

	res, err := m.authClient.StartQRCode(ctx, ch)
	if err != nil {
		return nil, err
	}

	now := m.now()
	sessionID := uuid.NewString()
	expiresAt := now.Add(m.qrTTL)

	m.mu.Lock()
	m.purgeExpiredLocked(now)
	m.sessions[sessionID] = &cookieQRSession{
		id:            sessionID,
		accountID:     accountID,
		clientChannel: ch,
		uid:           res.UID,
		qrTime:        res.Time,
		sign:          res.Sign,
		expiresAt:     expiresAt,
	}
	m.mu.Unlock()

	return &CookieQRStartResult{
		SessionID:     sessionID,
		AccountID:     accountID,
		ClientChannel: ch,
		UID:           res.UID,
		QRCode:        res.QRCode,
		ExpiresAt:     expiresAt,
	}, nil
}

// PollQR 轮询独立端扫码登录状态；确认后自动换取 Cookie 并 AES-256-GCM 加密落盘。
func (m *CookieManager) PollQR(ctx context.Context, sessionID string) (*CookieQRPollResult, error) {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return nil, ErrQRSessionNotFound
	}
	now := m.now()
	if !now.Before(sess.expiresAt) {
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: sess.clientChannel,
			Status:        QRStatusExpired,
			Message:       "cookie qr session expired",
		}, nil
	}
	uid, qrTime, sign, ch := sess.uid, sess.qrTime, sess.sign, sess.clientChannel
	m.mu.Unlock()

	pollResp, err := m.authClient.PollQRCode(ctx, uid, qrTime, sign)
	if err != nil {
		return nil, err
	}

	switch pollResp.Status {
	case 0:
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: ch,
			Status:        QRStatusWaiting,
			Message:       pollResp.Message,
		}, nil
	case 1:
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: ch,
			Status:        QRStatusScanned,
			Message:       pollResp.Message,
		}, nil
	case -1:
		m.deleteSession(sessionID)
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: ch,
			Status:        QRStatusExpired,
			Message:       pollResp.Message,
		}, nil
	case -2:
		m.deleteSession(sessionID)
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: ch,
			Status:        QRStatusCancelled,
			Message:       pollResp.Message,
		}, nil
	case 2:
		consumed := m.takeSession(sessionID)
		if consumed == nil {
			return nil, ErrQRSessionNotFound
		}
		cs, err := m.authClient.ExchangeQRCode(ctx, consumed.clientChannel, consumed.uid)
		if err != nil {
			return nil, err
		}
		userID := ExtractUserIDFromUID(cs.UID)
		payload := CookieCredentialPayload{
			UID:           cs.UID,
			CID:           cs.CID,
			SEID:          cs.SEID,
			KID:           cs.KID,
			ClientChannel: consumed.clientChannel,
			UserID:        userID,
			UpdatedAt:     m.now(),
		}
		if err := m.store.SaveCookieCredential(ctx, consumed.accountID, payload, m.now()); err != nil {
			return nil, err
		}
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: consumed.clientChannel,
			Status:        QRStatusAuthorized,
			Message:       "authorized",
			UserID:        userID,
		}, nil
	default:
		return &CookieQRPollResult{
			SessionID:     sessionID,
			ClientChannel: ch,
			Status:        QRStatusWaiting,
			Message:       pollResp.Message,
		}, nil
	}
}

// ImportCookie 解析、校验并加密保存应急导入的 Cookie 凭据。
func (m *CookieManager) ImportCookie(ctx context.Context, accountID, rawCookie, channel string) (*provider.UserInfo, error) {
	if err := ValidateAccountIDForFilename(accountID); err != nil {
		return nil, err
	}
	ch, err := ValidateClientChannel(channel)
	if err != nil {
		return nil, err
	}
	cs, err := ParseRawCookie(rawCookie)
	if err != nil {
		return nil, err
	}
	cs.ClientChannel = ch

	var userInfo *provider.UserInfo
	if m.validateCookie != nil {
		info, err := m.validateCookie(ctx, cs)
		if err != nil {
			return nil, err
		}
		userInfo = info
	}

	userID := ExtractUserIDFromUID(cs.UID)
	if userInfo != nil && userInfo.UserID != "" {
		userID = userInfo.UserID
	}
	now := m.now()
	payload := CookieCredentialPayload{
		UID:           cs.UID,
		CID:           cs.CID,
		SEID:          cs.SEID,
		KID:           cs.KID,
		ClientChannel: ch,
		UserID:        userID,
		UpdatedAt:     now,
	}
	if err := m.store.SaveCookieCredential(ctx, accountID, payload, now); err != nil {
		return nil, err
	}
	if userInfo != nil {
		_ = m.store.UpdateAccountProbeSuccess(ctx, accountID, AuthTypeCookie, userInfo, now)
	}
	return userInfo, nil
}

// ProbeAccount 对单个账号的 Cookie 通道执行按需探活；失效时将凭据与账号转 auth_expired 并发射告警事件。
func (m *CookieManager) ProbeAccount(ctx context.Context, accountID string, p provider.CloudProvider) (*provider.UserInfo, error) {
	if p == nil {
		return nil, provider.ErrChannelNotConfigured
	}
	now := m.now()
	info, err := p.UserInfo(ctx)
	if err != nil {
		if provider.IsAuthExpired(err) {
			_ = m.store.MarkAccountAuthExpired(ctx, accountID, AuthTypeCookie, err.Error(), now)
			if m.eventBus != nil {
				m.eventBus.Publish(events.Event{
					Type:      EventCookieExpired,
					Timestamp: now,
					Payload: AlertPayload{
						AccountID:  accountID,
						AuthType:   AuthTypeCookie,
						Reason:     err.Error(),
						OccurredAt: now,
					},
				})
			}
		} else {
			_ = m.store.MarkRefreshStatus(ctx, accountID, AuthTypeCookie, RefreshStatusFailed, err.Error(), now)
		}
		return nil, err
	}

	if err := m.store.UpdateAccountProbeSuccess(ctx, accountID, AuthTypeCookie, info, now); err != nil {
		return info, err
	}
	return info, nil
}

// RunProbeOnce 对全部已配置 Cookie 凭据的账号执行一轮低频探活。
func (m *CookieManager) RunProbeOnce(ctx context.Context, factory func(accountID string) provider.CloudProvider) error {
	if factory == nil {
		return nil
	}
	ids, err := m.store.ListCookieAccountIDs(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, accountID := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p := factory(accountID)
		if p == nil {
			continue
		}
		if _, err := m.ProbeAccount(ctx, accountID, p); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StartProbeLoop 启动低频探活守护协程（默认每 6 小时执行一次），直至 ctx 取消。
func (m *CookieManager) StartProbeLoop(ctx context.Context, factory func(accountID string) provider.CloudProvider) {
	ticker := time.NewTicker(m.probeInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = m.RunProbeOnce(ctx, factory)
			}
		}
	}()
}

// AccountCookieSource 返回绑定到指定账号的 cookie.CookieSource 适配器。
func (m *CookieManager) AccountCookieSource(accountID string) cookie.CookieSource {
	return &accountCookieSource{
		store:     m.store,
		accountID: accountID,
	}
}

type accountCookieSource struct {
	store     *Store
	accountID string
}

func (s *accountCookieSource) GetCookie(ctx context.Context) (cookie.CookieSet, error) {
	rec, err := s.store.GetCookieCredential(ctx, s.accountID)
	if err != nil {
		if errors.Is(err, ErrCredentialNotFound) {
			return cookie.CookieSet{}, provider.ErrChannelNotConfigured
		}
		return cookie.CookieSet{}, err
	}
	if rec.RefreshStatus == RefreshStatusExpired {
		return cookie.CookieSet{}, provider.ErrAuthExpired
	}
	return cookie.CookieSet{
		UID:           rec.Payload.UID,
		CID:           rec.Payload.CID,
		SEID:          rec.Payload.SEID,
		KID:           rec.Payload.KID,
		ClientChannel: rec.Payload.ClientChannel,
	}, nil
}

func (m *CookieManager) takeSession(sessionID string) *cookieQRSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	return sess
}

func (m *CookieManager) deleteSession(sessionID string) {
	m.mu.Lock()
	delete(m.sessions, sessionID)
	m.mu.Unlock()
}

func (m *CookieManager) purgeExpiredLocked(now time.Time) {
	for id, sess := range m.sessions {
		if !now.Before(sess.expiresAt) {
			delete(m.sessions, id)
		}
	}
}
