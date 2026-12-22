package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/auth"
	"github.com/CosmoGao/115deck/internal/crypto"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

const utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"

var (
	// ErrAccountNotFound 表示指定账号不存在。
	ErrAccountNotFound = errors.New("account not found")
	// ErrInvalidInput 表示账号参数或路由策略非法。
	ErrInvalidInput = errors.New("invalid account input")
)

// OpenAPICredentialView 对外暴露 OpenAPI 凭据元数据（绝不返回 access_token / refresh_token）。
type OpenAPICredentialView struct {
	Configured      bool       `json:"configured"`
	AppID           string     `json:"app_id,omitempty"`
	TokenVersion    int64      `json:"token_version,omitempty"`
	AccessExpiresAt *time.Time `json:"access_expires_at,omitempty"`
	RefreshStatus   string     `json:"refresh_status,omitempty"`
	LastRefreshedAt *time.Time `json:"last_refreshed_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
}

// CookieCredentialView 对外暴露独立端 Cookie 凭据元数据（绝不返回 UID/CID/SEID/KID）。
type CookieCredentialView struct {
	Configured    bool       `json:"configured"`
	ClientChannel string     `json:"client_channel,omitempty"`
	RefreshStatus string     `json:"refresh_status,omitempty"`
	UpdatedAt     *time.Time `json:"updated_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
}

// AccountView 聚合账号持久态与实时双模路由/风控状态，供 REST API 与 WebUI 展示。
type AccountView struct {
	ID                  string                 `json:"id"`
	Name                string                 `json:"name"`
	UserID115           string                 `json:"user_id_115,omitempty"`
	AppID               string                 `json:"app_id,omitempty"`
	RoutingMode         provider.RoutingMode   `json:"routing_mode"`
	AllowCookieFallback bool                   `json:"allow_cookie_fallback"`
	Status              provider.AccountStatus `json:"status"`
	ActiveChannel       provider.ChannelType   `json:"active_channel,omitempty"`
	LastChannel         provider.ChannelType   `json:"last_channel,omitempty"`
	Degraded            bool                   `json:"degraded"`
	SpaceTotal          int64                  `json:"space_total"`
	SpaceUsed           int64                  `json:"space_used"`
	LastProbedAt        *time.Time             `json:"last_probed_at,omitempty"`
	RiskPausedUntil     *time.Time             `json:"risk_paused_until,omitempty"`
	RiskReason          string                 `json:"risk_reason,omitempty"`
	OpenAPI             OpenAPICredentialView  `json:"openapi"`
	Cookie              CookieCredentialView   `json:"cookie"`
	Risk                risk.AccountState      `json:"risk"`
	Capabilities        provider.Capabilities  `json:"capabilities"`
	CreatedAt           time.Time              `json:"created_at"`
	UpdatedAt           time.Time              `json:"updated_at"`
}

// CapabilitySummary 为 /api/v1/capabilities 输出每个账号的实际能力摘要。
type CapabilitySummary struct {
	AccountID     string                 `json:"account_id"`
	Name          string                 `json:"name"`
	Status        provider.AccountStatus `json:"status"`
	RoutingMode   provider.RoutingMode   `json:"routing_mode"`
	ActiveChannel provider.ChannelType   `json:"active_channel,omitempty"`
	Capabilities  provider.Capabilities  `json:"capabilities"`
}

// CreateAccountInput 创建 115 账号的入参。
type CreateAccountInput struct {
	Name                string               `json:"name"`
	AppID               string               `json:"app_id,omitempty"`
	RoutingMode         provider.RoutingMode `json:"routing_mode,omitempty"`
	AllowCookieFallback bool                 `json:"allow_cookie_fallback"`
}

// UpdateAccountInput 更新账号配置与双模路由策略的入参。
type UpdateAccountInput struct {
	Name                *string               `json:"name,omitempty"`
	AppID               *string               `json:"app_id,omitempty"`
	RoutingMode         *provider.RoutingMode `json:"routing_mode,omitempty"`
	AllowCookieFallback *bool                 `json:"allow_cookie_fallback,omitempty"`
}

type accountRow struct {
	ID                  string
	Name                string
	UserID115           string
	AppID               string
	RoutingMode         provider.RoutingMode
	AllowCookieFallback bool
	Status              provider.AccountStatus
	SpaceTotal          int64
	SpaceUsed           int64
	LastProbedAt        *time.Time
	RiskPausedUntil     *time.Time
	RiskReason          string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type credMetaRow struct {
	AuthType        string
	ClientChannel   string
	TokenVersion    int64
	AccessExpiresAt *time.Time
	RefreshStatus   string
	LastRefreshedAt *time.Time
	LastError       string
	UpdatedAt       time.Time
}

// ManagerConfig 配置账号管理器及双模连接运行时。
type ManagerConfig struct {
	DB                     *db.DB
	Vault                  *crypto.Vault
	AuthStore              *auth.Store
	TokenManager           *auth.TokenManager
	PKCEManager            *auth.PKCEManager
	CookieManager          *auth.CookieManager
	RiskGuard              *risk.Guard
	EventBus               events.Bus
	OpenAPIProviderFactory func(accountID string) provider.CloudProvider
	CookieProviderFactory  func(accountID string) provider.CloudProvider
	UnavailableThreshold   int
	RecoveryProbeEvery     time.Duration
	Clock                  func() time.Time
}

type managedRouter struct {
	router     *provider.Router
	stopProber context.CancelFunc
}

// Manager 统一管理 115 账号 CRUD、双模认证流程、活体 Router 注册表与风控状态落库。
type Manager struct {
	db                   *db.DB
	vault                *crypto.Vault
	authStore            *auth.Store
	tokenManager         *auth.TokenManager
	pkceManager          *auth.PKCEManager
	cookieManager        *auth.CookieManager
	riskGuard            *risk.Guard
	eventBus             events.Bus
	openAPIFactory       func(accountID string) provider.CloudProvider
	cookieFactory        func(accountID string) provider.CloudProvider
	unavailableThreshold int
	recoveryProbeEvery   time.Duration
	now                  func() time.Time

	mu            sync.Mutex
	bgCtx         context.Context
	routers       map[string]*managedRouter
	authAlertSent map[string]bool
}

// NewManager 创建账号与双模连接运行时管理器。
func NewManager(cfg ManagerConfig) *Manager {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	m := &Manager{
		db:                   cfg.DB,
		vault:                cfg.Vault,
		authStore:            cfg.AuthStore,
		tokenManager:         cfg.TokenManager,
		pkceManager:          cfg.PKCEManager,
		cookieManager:        cfg.CookieManager,
		riskGuard:            cfg.RiskGuard,
		eventBus:             cfg.EventBus,
		openAPIFactory:       cfg.OpenAPIProviderFactory,
		cookieFactory:        cfg.CookieProviderFactory,
		unavailableThreshold: cfg.UnavailableThreshold,
		recoveryProbeEvery:   cfg.RecoveryProbeEvery,
		now:                  clock,
		routers:              make(map[string]*managedRouter),
		authAlertSent:        make(map[string]bool),
	}
	if m.openAPIFactory == nil && m.tokenManager != nil {
		m.openAPIFactory = func(accountID string) provider.CloudProvider {
			return openapi.NewClient(openapi.Config{
				TokenSource: m.tokenManager.AccountTokenSource(accountID),
			})
		}
	}
	if m.cookieFactory == nil && m.cookieManager != nil {
		m.cookieFactory = func(accountID string) provider.CloudProvider {
			return cookie.NewClient(cookie.Config{
				CookieSource: m.cookieManager.AccountCookieSource(accountID),
			})
		}
	}
	return m
}

// Start 启动时执行 OpenAPI 应急备份自愈、后台令牌保活与 Cookie 低频探活守护协程。
func (m *Manager) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	m.bgCtx = ctx
	m.mu.Unlock()

	if m.tokenManager != nil {
		if _, err := m.tokenManager.ReconcileOnStartup(ctx); err != nil {
			return fmt.Errorf("reconcile openapi tokens on startup: %w", err)
		}
		m.tokenManager.StartKeepalive(ctx)
	}

	if m.cookieManager != nil {
		m.cookieManager.StartProbeLoop(ctx, func(accountID string) provider.CloudProvider {
			if m.cookieFactory == nil {
				return nil
			}
			return m.cookieFactory(accountID)
		})
	}

	rows, err := m.listAccountRows(ctx)
	if err != nil {
		return fmt.Errorf("load accounts on startup: %w", err)
	}
	now := m.now()
	for _, row := range rows {
		// 若上次进程退出前存在已过期的风控暂停时间戳，自动清理过期标记。
		if row.Status == provider.StatusRiskPaused && (row.RiskPausedUntil == nil || !row.RiskPausedUntil.After(now)) {
			_, _ = m.db.ExecContext(ctx, `
				UPDATE accounts SET risk_paused_until = NULL, risk_reason = '', updated_at = ?
				WHERE id = ?`, formatTS(now), row.ID)
		}
		_, _ = m.RefreshRouter(ctx, row.ID)
	}
	return nil
}

// RiskGuard 返回全局单账号风控守卫。
func (m *Manager) RiskGuard() *risk.Guard {
	return m.riskGuard
}

// HandleRiskStateChange 由 risk.Guard.OnStateChange 回调触发，同步风控熔断状态至 SQLite 与审计日志。
func (m *Manager) HandleRiskStateChange(state risk.AccountState) {
	if m.db == nil || strings.TrimSpace(state.AccountID) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	now := m.now()
	nowStr := formatTS(now)
	if state.Paused {
		var until any
		if state.PausedUntil != nil {
			until = formatTS(*state.PausedUntil)
		}
		safeReason := redact.Text(state.Reason)
		_, _ = m.db.ExecContext(ctx, `
			UPDATE accounts
			SET status = ?, risk_paused_until = ?, risk_reason = ?, updated_at = ?
			WHERE id = ?`,
			string(provider.StatusRiskPaused), until, safeReason, nowStr, state.AccountID,
		)
		_ = m.recordAudit(ctx, state.AccountID, "risk", "warning", risk.EventCircuitOpened,
			fmt.Sprintf("account risk circuit opened (trigger=%s trip=%d): %s", state.Trigger, state.TripCount, safeReason))
		return
	}

	_, _ = m.db.ExecContext(ctx, `
		UPDATE accounts
		SET risk_paused_until = NULL, risk_reason = '', updated_at = ?
		WHERE id = ?`,
		nowStr, state.AccountID,
	)
}

// CreateAccount 创建新 115 账号（严禁填充默认第三方公共 AppID）。
func (m *Manager) CreateAccount(ctx context.Context, in CreateAccountInput) (*AccountView, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: account name is required", ErrInvalidInput)
	}
	mode := in.RoutingMode
	if mode == "" {
		mode = provider.RoutingOpenAPIPreferred
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("%w: invalid routing_mode %q", ErrInvalidInput, mode)
	}

	now := m.now()
	nowStr := formatTS(now)
	id := uuid.NewString()
	allowFallback := 0
	if in.AllowCookieFallback {
		allowFallback = 1
	}

	if _, err := m.db.ExecContext(ctx, `
		INSERT INTO accounts (
			id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
			status, space_total, space_used, risk_reason, created_at, updated_at
		) VALUES (?, ?, '', ?, ?, ?, ?, 0, 0, '', ?, ?)`,
		id, name, strings.TrimSpace(in.AppID), string(mode), allowFallback,
		string(provider.StatusUnconfigured), nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("insert account: %w", err)
	}

	_, _ = m.RefreshRouter(ctx, id)
	return m.GetAccount(ctx, id)
}

// UpdateAccount 更新账号名称、用户自配 AppID 与双模路由/降级策略。
func (m *Manager) UpdateAccount(ctx context.Context, id string, in UpdateAccountInput) (*AccountView, error) {
	row, err := m.getAccountRow(ctx, id)
	if err != nil {
		return nil, err
	}

	name := row.Name
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: account name must not be empty", ErrInvalidInput)
		}
		name = trimmed
	}
	appID := row.AppID
	if in.AppID != nil {
		appID = strings.TrimSpace(*in.AppID)
	}
	mode := row.RoutingMode
	if in.RoutingMode != nil {
		if !in.RoutingMode.Valid() {
			return nil, fmt.Errorf("%w: invalid routing_mode %q", ErrInvalidInput, *in.RoutingMode)
		}
		mode = *in.RoutingMode
	}
	allowFallback := row.AllowCookieFallback
	if in.AllowCookieFallback != nil {
		allowFallback = *in.AllowCookieFallback
	}
	fbInt := 0
	if allowFallback {
		fbInt = 1
	}

	nowStr := formatTS(m.now())
	if _, err := m.db.ExecContext(ctx, `
		UPDATE accounts
		SET name = ?, app_id = ?, routing_mode = ?, allow_cookie_fallback = ?, updated_at = ?
		WHERE id = ?`,
		name, appID, string(mode), fbInt, nowStr, id,
	); err != nil {
		return nil, fmt.Errorf("update account %s: %w", id, err)
	}

	policyChanged := mode != row.RoutingMode || allowFallback != row.AllowCookieFallback
	m.mu.Lock()
	_, exists := m.routers[id]
	m.mu.Unlock()
	if policyChanged || !exists {
		// 统一经 RefreshRouter 按最新凭据与活跃风控状态重建路由，避免覆写 risk_paused / auth_expired。
		_, _ = m.RefreshRouter(ctx, id)
	}

	return m.GetAccount(ctx, id)
}

// DeleteAccount 删除账号及其加密备份文件与运行时路由器。
func (m *Manager) DeleteAccount(ctx context.Context, id string) error {
	res, err := m.db.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete account %s: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrAccountNotFound
	}

	m.removeRouter(id)
	if m.authStore != nil {
		_ = m.authStore.DeleteOpenAPIBackup(id)
	}
	return nil
}

// ListAccounts 返回全部账号及实时状态视图。
func (m *Manager) ListAccounts(ctx context.Context) ([]AccountView, error) {
	rows, err := m.listAccountRows(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AccountView, 0, len(rows))
	for _, row := range rows {
		view, err := m.buildAccountView(ctx, row)
		if err != nil {
			return nil, err
		}
		out = append(out, *view)
	}
	return out, nil
}

// GetAccount 返回单个账号完整视图。
func (m *Manager) GetAccount(ctx context.Context, id string) (*AccountView, error) {
	row, err := m.getAccountRow(ctx, id)
	if err != nil {
		return nil, err
	}
	return m.buildAccountView(ctx, *row)
}

// ListCapabilitySummaries 返回供 /api/v1/capabilities 消费的账号能力清单。
func (m *Manager) ListCapabilitySummaries(ctx context.Context) ([]CapabilitySummary, error) {
	views, err := m.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CapabilitySummary, 0, len(views))
	for _, v := range views {
		out = append(out, CapabilitySummary{
			AccountID:     v.ID,
			Name:          v.Name,
			Status:        v.Status,
			RoutingMode:   v.RoutingMode,
			ActiveChannel: v.ActiveChannel,
			Capabilities:  v.Capabilities,
		})
	}
	return out, nil
}

// GetRouter 获取指定账号的双模通道路由器（若尚未初始化则即时构造）。
func (m *Manager) GetRouter(ctx context.Context, accountID string) (*provider.Router, error) {
	m.mu.Lock()
	mr, ok := m.routers[accountID]
	m.mu.Unlock()
	if ok && mr.router != nil {
		return mr.router, nil
	}
	return m.RefreshRouter(ctx, accountID)
}

// GetProvider 实现同步模块获取 CloudProvider 的统一入口。
func (m *Manager) GetProvider(ctx context.Context, accountID string) (provider.CloudProvider, error) {
	return m.GetRouter(ctx, accountID)
}

// RefreshRouter 依据 SQLite 最新账号与凭据状态重建双模路由器，并同步持久态状态机。
func (m *Manager) RefreshRouter(ctx context.Context, accountID string) (*provider.Router, error) {
	row, err := m.getAccountRow(ctx, accountID)
	if err != nil {
		return nil, err
	}
	creds, err := m.listCredentialMeta(ctx, accountID)
	if err != nil {
		return nil, err
	}

	var oaProv, ckProv provider.CloudProvider
	if meta, ok := creds[auth.AuthTypeOpenAPI]; ok && meta.RefreshStatus != auth.RefreshStatusExpired && m.openAPIFactory != nil {
		oaProv = m.openAPIFactory(accountID)
	}
	if meta, ok := creds[auth.AuthTypeCookie]; ok && meta.RefreshStatus != auth.RefreshStatusExpired && m.cookieFactory != nil {
		ckProv = m.cookieFactory(accountID)
	}

	router := provider.NewRouter(provider.RouterConfig{
		AccountID:            accountID,
		RoutingMode:          row.RoutingMode,
		AllowCookieFallback:  row.AllowCookieFallback,
		OpenAPI:              oaProv,
		Cookie:               ckProv,
		RiskGuard:            m.riskGuard,
		EventBus:             m.eventBus,
		UnavailableThreshold: m.unavailableThreshold,
		RecoveryProbeEvery:   m.recoveryProbeEvery,
		Clock:                m.now,
		OnStatusChange: func(tr provider.StatusTransition) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			m.syncStatusToDB(bgCtx, tr.AccountID, tr.To)
			_ = m.recordAudit(bgCtx, tr.AccountID, "auth", "info", provider.EventRouterStatusChanged,
				fmt.Sprintf("account status %s -> %s (channel=%s): %s", tr.From, tr.To, tr.Channel, redact.Text(tr.Reason)))
		},
	})

	var stopProber context.CancelFunc
	m.mu.Lock()
	if old, exists := m.routers[accountID]; exists {
		old.router.InvalidatePinnedChannels()
		if old.stopProber != nil {
			old.stopProber()
		}
	}
	if m.bgCtx != nil {
		pCtx, cancel := context.WithCancel(m.bgCtx)
		stopProber = cancel
		router.StartRecoveryProber(pCtx)
	}
	m.routers[accountID] = &managedRouter{
		router:     router,
		stopProber: stopProber,
	}
	m.mu.Unlock()

	// 若当前账号处于活跃风控熔断窗口，保持 risk_paused 不被覆盖；
	// 若无可用非过期凭据且存在已过期凭据（或原状态为 auth_expired），保持 auth_expired。
	targetStatus := router.AccountStatus()
	if m.riskGuard != nil && m.riskGuard.State(accountID).Paused {
		targetStatus = provider.StatusRiskPaused
	} else if targetStatus == provider.StatusUnconfigured && (hasExpiredCredential(creds) || row.Status == provider.StatusAuthExpired) {
		targetStatus = provider.StatusAuthExpired
	}
	if targetStatus == provider.StatusActiveOpenAPI || targetStatus == provider.StatusActiveCookie || targetStatus == provider.StatusDegradedCookie {
		m.mu.Lock()
		delete(m.authAlertSent, accountID)
		m.mu.Unlock()
	}
	m.syncStatusToDB(ctx, accountID, targetStatus)
	return router, nil
}

// StartOpenAPIQR 发起 OpenAPI PKCE 扫码授权（AppID 必须由用户显式提供或已配置在账号中）。
func (m *Manager) StartOpenAPIQR(ctx context.Context, accountID, appIDOverride string) (*auth.PKCEStartResult, error) {
	if m.pkceManager == nil {
		return nil, errors.New("openapi pkce manager is not configured")
	}
	row, err := m.getAccountRow(ctx, accountID)
	if err != nil {
		return nil, err
	}
	appID := strings.TrimSpace(appIDOverride)
	if appID != "" && appID != row.AppID {
		if _, err := m.db.ExecContext(ctx, `UPDATE accounts SET app_id = ?, updated_at = ? WHERE id = ?`,
			appID, formatTS(m.now()), accountID); err != nil {
			return nil, fmt.Errorf("persist account app_id: %w", err)
		}
	}
	if appID == "" {
		appID = strings.TrimSpace(row.AppID)
	}
	return m.pkceManager.Start(ctx, accountID, appID)
}

// PollOpenAPIQR 轮询 PKCE 扫码状态；授权完成后刷新该账号的双模路由器。
func (m *Manager) PollOpenAPIQR(ctx context.Context, accountID, sessionID string) (*auth.PKCEPollResult, error) {
	if m.pkceManager == nil {
		return nil, errors.New("openapi pkce manager is not configured")
	}
	if _, err := m.getAccountRow(ctx, accountID); err != nil {
		return nil, err
	}
	res, err := m.pkceManager.Poll(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if res.Status == auth.QRStatusAuthorized {
		_, _ = m.RefreshRouter(ctx, accountID)
	}
	return res, nil
}

// CancelOpenAPIQR 取消并擦除 PKCE 会话。
func (m *Manager) CancelOpenAPIQR(sessionID string) {
	if m.pkceManager != nil {
		m.pkceManager.Cancel(sessionID)
	}
}

// StartCookieQR 发起独立端（alipaymini/wechatmini/tv/qandroid）扫码登录。
func (m *Manager) StartCookieQR(ctx context.Context, accountID, channel string) (*auth.CookieQRStartResult, error) {
	if m.cookieManager == nil {
		return nil, errors.New("cookie auth manager is not configured")
	}
	if _, err := m.getAccountRow(ctx, accountID); err != nil {
		return nil, err
	}
	return m.cookieManager.StartQR(ctx, accountID, channel)
}

// PollCookieQR 轮询独立端扫码登录状态；授权成功后刷新双模路由器。
func (m *Manager) PollCookieQR(ctx context.Context, accountID, sessionID string) (*auth.CookieQRPollResult, error) {
	if m.cookieManager == nil {
		return nil, errors.New("cookie auth manager is not configured")
	}
	if _, err := m.getAccountRow(ctx, accountID); err != nil {
		return nil, err
	}
	res, err := m.cookieManager.PollQR(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if res.Status == auth.QRStatusAuthorized {
		_, _ = m.RefreshRouter(ctx, accountID)
	}
	return res, nil
}

// ImportCookie 校验并加密导入应急 Cookie，刷新路由器并返回更新后的账号视图。
func (m *Manager) ImportCookie(ctx context.Context, accountID, rawCookie, channel string) (*provider.UserInfo, *AccountView, error) {
	if m.cookieManager == nil {
		return nil, nil, errors.New("cookie auth manager is not configured")
	}
	if _, err := m.getAccountRow(ctx, accountID); err != nil {
		return nil, nil, err
	}
	info, err := m.cookieManager.ImportCookie(ctx, accountID, rawCookie, channel)
	if err != nil {
		return nil, nil, err
	}
	_, _ = m.RefreshRouter(ctx, accountID)
	view, err := m.GetAccount(ctx, accountID)
	if err != nil {
		return info, nil, err
	}
	return info, view, nil
}

// ProbeAccount 手动探活账号：查询用户信息与空间配额，若处于降级态顺带探测 OpenAPI 恢复。
func (m *Manager) ProbeAccount(ctx context.Context, accountID string) (*provider.UserInfo, *AccountView, error) {
	router, err := m.GetRouter(ctx, accountID)
	if err != nil {
		return nil, nil, err
	}

	st := router.State()
	if st.Degraded && st.RoutingMode == provider.RoutingOpenAPIPreferred {
		_, _ = router.ProbeOpenAPIRecovery(ctx)
	}

	info, err := router.UserInfo(ctx)
	if err != nil {
		if provider.IsAuthExpired(err) {
			ch := resolveAuthChannel(err, router)
			_ = m.MarkAuthExpired(ctx, accountID, ch, err.Error())
		}
		return nil, nil, err
	}

	now := m.now()
	if m.authStore != nil {
		authType := string(info.ChannelUsed)
		if authType == "" {
			authType = string(router.ActiveChannel())
		}
		_ = m.authStore.UpdateAccountProbeSuccess(ctx, accountID, authType, info, now)
	} else {
		nowStr := formatTS(now)
		_, _ = m.db.ExecContext(ctx, `
			UPDATE accounts
			SET user_id_115 = CASE WHEN ? <> '' THEN ? ELSE user_id_115 END,
			    space_total = ?, space_used = ?, last_probed_at = ?, updated_at = ?
			WHERE id = ?`,
			info.UserID, info.UserID, info.SpaceTotal, info.SpaceUsed, nowStr, nowStr, accountID,
		)
	}
	m.syncStatusToDB(ctx, accountID, router.AccountStatus())

	view, viewErr := m.GetAccount(ctx, accountID)
	if viewErr != nil {
		return info, nil, viewErr
	}
	return info, view, nil
}

// ResumeRisk 人工解除指定账号的风控熔断并同步状态至数据库。
func (m *Manager) ResumeRisk(ctx context.Context, accountID string) (*AccountView, error) {
	router, err := m.GetRouter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	router.ResumeFromRisk()

	nowStr := formatTS(m.now())
	_, _ = m.db.ExecContext(ctx, `
		UPDATE accounts
		SET risk_paused_until = NULL, risk_reason = '', updated_at = ?
		WHERE id = ?`,
		nowStr, accountID,
	)
	_, _ = m.RefreshRouter(ctx, accountID)
	_ = m.recordAudit(ctx, accountID, "risk", "info", risk.EventCircuitResumed, "risk circuit manually resumed by admin")
	return m.GetAccount(ctx, accountID)
}

// InspectRemoteFile 只读查询实时文件详情，认证失效时沿用列目录的状态更新与通知逻辑。
func (m *Manager) InspectRemoteFile(ctx context.Context, accountID, fileID string) (*provider.FileInfo, error) {
	router, err := m.GetRouter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	info, err := router.GetFileInfo(ctx, fileID)
	if provider.IsAuthExpired(err) {
		_ = m.MarkAuthExpired(ctx, accountID, resolveAuthChannel(err, router), err.Error())
	}
	return info, err
}

// ListRemoteDirs 经双模通道路由器列举 115 远端目录内容。
func (m *Manager) ListRemoteDirs(ctx context.Context, accountID, cid string, offset, limit int64, onlyDirs bool) (*provider.DirListing, error) {
	router, err := m.GetRouter(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cid) == "" {
		cid = "0"
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	listing, err := router.ListDir(ctx, cid, offset, limit)
	if err != nil {
		if provider.IsAuthExpired(err) {
			ch := resolveAuthChannel(err, router)
			_ = m.MarkAuthExpired(ctx, accountID, ch, err.Error())
		}
		return nil, err
	}

	if onlyDirs && listing != nil {
		filtered := make([]provider.DirEntry, 0, len(listing.Entries))
		for _, e := range listing.Entries {
			if e.IsDir {
				filtered = append(filtered, e)
			}
		}
		listing.Entries = filtered
	}
	return listing, nil
}

// MarkAuthExpired 在业务执行期间发现凭据过期时更新数据库状态并广播脱敏认证失效事件。
func (m *Manager) MarkAuthExpired(ctx context.Context, accountID, authType, reason string) error {
	now := m.now()
	safeReason := redact.Text(reason)
	if authType == "" {
		authType = auth.AuthTypeOpenAPI
	}

	// 若 TokenManager/CookieManager 已将对应凭据置为 expired 并发出过事件，避免重复发送通知。
	var credStatus string
	_ = m.db.QueryRowContext(ctx, `
		SELECT refresh_status FROM auth_credentials WHERE account_id = ? AND auth_type = ?`,
		accountID, authType,
	).Scan(&credStatus)

	m.mu.Lock()
	alreadyAlerted := m.authAlertSent[accountID] || credStatus == auth.RefreshStatusExpired
	m.authAlertSent[accountID] = true
	m.mu.Unlock()

	if m.authStore != nil {
		_ = m.authStore.MarkAccountAuthExpired(ctx, accountID, authType, safeReason, now)
	} else if m.db != nil {
		_, _ = m.db.ExecContext(ctx, `
			UPDATE auth_credentials
			SET refresh_status = ?, last_error = ?, updated_at = ?
			WHERE account_id = ? AND auth_type = ?`,
			auth.RefreshStatusExpired, safeReason, formatTS(now), accountID, authType,
		)
	}
	_, _ = m.db.ExecContext(ctx, `UPDATE accounts SET status = ?, updated_at = ? WHERE id = ?`,
		string(provider.StatusAuthExpired), formatTS(now), accountID)

	// 同步重建双模路由器，立即摘除已失效的协议通道（并保留 auth_expired 状态）。
	_, _ = m.RefreshRouter(ctx, accountID)

	if !alreadyAlerted && m.eventBus != nil {
		evType := auth.EventAuthExpired
		if authType == auth.AuthTypeCookie {
			evType = auth.EventCookieExpired
		}
		m.eventBus.Publish(events.Event{
			Type:      evType,
			Timestamp: now,
			Payload: auth.AlertPayload{
				AccountID:  accountID,
				AuthType:   authType,
				Reason:     safeReason,
				OccurredAt: now,
			},
		})
	}
	return nil
}

func (m *Manager) removeRouter(accountID string) {
	m.mu.Lock()
	mr, ok := m.routers[accountID]
	if ok {
		mr.router.InvalidatePinnedChannels()
	}
	delete(m.routers, accountID)
	m.mu.Unlock()
	if ok && mr.stopProber != nil {
		mr.stopProber()
	}
}

func (m *Manager) syncStatusToDB(ctx context.Context, accountID string, st provider.AccountStatus) {
	if m.db == nil || st == "" {
		return
	}
	_, _ = m.db.ExecContext(ctx, `UPDATE accounts SET status = ?, updated_at = ? WHERE id = ?`,
		string(st), formatTS(m.now()), accountID)
}

func (m *Manager) recordAudit(ctx context.Context, accountID, category, severity, eventType, summary string) error {
	if m.db == nil {
		return nil
	}
	_, err := m.db.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, category, severity, event_type, summary, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`,
		uuid.NewString(), accountID, category, severity, eventType, redact.Text(summary), formatTS(m.now()),
	)
	return err
}

func (m *Manager) listAccountRows(ctx context.Context) ([]accountRow, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
		       status, space_total, space_used, last_probed_at, risk_paused_until, risk_reason,
		       created_at, updated_at
		FROM accounts
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []accountRow
	for rows.Next() {
		r, scanErr := scanAccountRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *Manager) getAccountRow(ctx context.Context, id string) (*accountRow, error) {
	row := m.db.QueryRowContext(ctx, `
		SELECT id, name, user_id_115, app_id, routing_mode, allow_cookie_fallback,
		       status, space_total, space_used, last_probed_at, risk_paused_until, risk_reason,
		       created_at, updated_at
		FROM accounts
		WHERE id = ?`, id)
	r, err := scanAccountRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrAccountNotFound
		}
		return nil, fmt.Errorf("get account %s: %w", id, err)
	}
	return &r, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAccountRow(s rowScanner) (accountRow, error) {
	var (
		r                  accountRow
		modeStr, statusStr string
		fbInt              int
		lastProbed         sql.NullString
		riskUntil          sql.NullString
		createdStr         string
		updatedStr         string
	)
	err := s.Scan(
		&r.ID, &r.Name, &r.UserID115, &r.AppID, &modeStr, &fbInt,
		&statusStr, &r.SpaceTotal, &r.SpaceUsed, &lastProbed, &riskUntil, &r.RiskReason,
		&createdStr, &updatedStr,
	)
	if err != nil {
		return accountRow{}, err
	}
	r.RoutingMode = provider.RoutingMode(modeStr)
	r.AllowCookieFallback = fbInt == 1
	r.Status = provider.AccountStatus(statusStr)
	r.LastProbedAt = parseNullableTS(lastProbed)
	r.RiskPausedUntil = parseNullableTS(riskUntil)
	r.CreatedAt = parseTS(createdStr)
	r.UpdatedAt = parseTS(updatedStr)
	return r, nil
}

func (m *Manager) listCredentialMeta(ctx context.Context, accountID string) (map[string]credMetaRow, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT auth_type, client_channel, token_version, access_expires_at,
		       refresh_status, last_refreshed_at, last_error, updated_at
		FROM auth_credentials
		WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("list credentials for account %s: %w", accountID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]credMetaRow, 2)
	for rows.Next() {
		var (
			rec        credMetaRow
			expStr     sql.NullString
			refStr     sql.NullString
			updatedStr string
		)
		if err := rows.Scan(&rec.AuthType, &rec.ClientChannel, &rec.TokenVersion, &expStr,
			&rec.RefreshStatus, &refStr, &rec.LastError, &updatedStr); err != nil {
			return nil, err
		}
		rec.AccessExpiresAt = parseNullableTS(expStr)
		rec.LastRefreshedAt = parseNullableTS(refStr)
		rec.UpdatedAt = parseTS(updatedStr)
		out[rec.AuthType] = rec
	}
	return out, rows.Err()
}

func (m *Manager) buildAccountView(ctx context.Context, row accountRow) (*AccountView, error) {
	creds, err := m.listCredentialMeta(ctx, row.ID)
	if err != nil {
		return nil, err
	}

	view := &AccountView{
		ID:                  row.ID,
		Name:                row.Name,
		UserID115:           row.UserID115,
		AppID:               row.AppID,
		RoutingMode:         row.RoutingMode,
		AllowCookieFallback: row.AllowCookieFallback,
		Status:              row.Status,
		SpaceTotal:          row.SpaceTotal,
		SpaceUsed:           row.SpaceUsed,
		LastProbedAt:        row.LastProbedAt,
		RiskPausedUntil:     row.RiskPausedUntil,
		RiskReason:          redact.Text(row.RiskReason),
		CreatedAt:           row.CreatedAt,
		UpdatedAt:           row.UpdatedAt,
	}

	if oa, ok := creds[auth.AuthTypeOpenAPI]; ok {
		view.OpenAPI = OpenAPICredentialView{
			Configured:      true,
			AppID:           row.AppID,
			TokenVersion:    oa.TokenVersion,
			AccessExpiresAt: oa.AccessExpiresAt,
			RefreshStatus:   oa.RefreshStatus,
			LastRefreshedAt: oa.LastRefreshedAt,
			LastError:       redact.Text(oa.LastError),
		}
	} else {
		view.OpenAPI = OpenAPICredentialView{
			Configured: false,
			AppID:      row.AppID,
		}
	}

	if ck, ok := creds[auth.AuthTypeCookie]; ok {
		updated := ck.UpdatedAt
		view.Cookie = CookieCredentialView{
			Configured:    true,
			ClientChannel: ck.ClientChannel,
			RefreshStatus: ck.RefreshStatus,
			UpdatedAt:     &updated,
			LastError:     redact.Text(ck.LastError),
		}
	}

	m.mu.Lock()
	mr := m.routers[row.ID]
	m.mu.Unlock()
	if mr != nil && mr.router != nil {
		st := mr.router.State()
		view.ActiveChannel = st.ActiveChannel
		view.LastChannel = st.LastChannel
		view.Degraded = st.Degraded
		view.Capabilities = mr.router.Capabilities()
		// 若路由处于明确运行态，以更精准的状态对齐。
		if st.Status != "" && row.Status != provider.StatusAuthExpired && row.Status != provider.StatusRiskPaused {
			view.Status = st.Status
		}
	}

	if m.riskGuard != nil {
		rs := m.riskGuard.State(row.ID)
		rs.Reason = redact.Text(rs.Reason)
		view.Risk = rs
		if rs.Paused {
			view.Status = provider.StatusRiskPaused
			view.RiskPausedUntil = rs.PausedUntil
			view.RiskReason = rs.Reason
		}
	}

	return view, nil
}

func resolveAuthChannel(err error, router *provider.Router) string {
	var apiErr *provider.APIError
	if errors.As(err, &apiErr) && apiErr.Channel != "" {
		return string(apiErr.Channel)
	}
	if router != nil {
		if ch := router.LastChannel(); ch != "" {
			return string(ch)
		}
		if ch := router.ActiveChannel(); ch != "" {
			return string(ch)
		}
	}
	return auth.AuthTypeOpenAPI
}

func hasExpiredCredential(creds map[string]credMetaRow) bool {
	for _, c := range creds {
		if c.RefreshStatus == auth.RefreshStatusExpired {
			return true
		}
	}
	return false
}

func formatTS(t time.Time) string {
	return t.UTC().Format(utcTimestampLayout)
}

func parseTS(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC()
	}
	return time.Time{}
}

func parseNullableTS(ns sql.NullString) *time.Time {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	t := parseTS(ns.String)
	if t.IsZero() {
		return nil
	}
	return &t
}
