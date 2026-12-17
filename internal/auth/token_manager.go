package auth

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
)

const (
	// DefaultKeepaliveRatio 当 access_token 剩余寿命低于 20% 时主动静默续期。
	DefaultKeepaliveRatio = 0.20
	// DefaultMinRefreshCooldown 后台主动续期的最小冷却窗口，防止频繁刷票。
	DefaultMinRefreshCooldown = 60 * time.Second
	// DefaultKeepaliveInterval 后台保活守护协程的默认扫描周期。
	DefaultKeepaliveInterval = 1 * time.Minute
	// DefaultMaxRefreshFailures 连续刷新失败达到阈值后转入 auth_expired 并告警。
	DefaultMaxRefreshFailures = 3
	// DefaultRefreshTimeout 单次上游换票请求脱离调用方取消后的独立超时上限。
	DefaultRefreshTimeout = 30 * time.Second
	// defaultTokenTTLSeconds 上游未返回 expires_in 时的安全兜底值（2 小时）。
	defaultTokenTTLSeconds = 7200
)

// OpenAPIRefresher 定义向上游提交一次性 refresh_token 的最小接口（由 openapi.Client 实现）。
type OpenAPIRefresher interface {
	RefreshToken(ctx context.Context, refreshToken string) (*openapi.TokenResult, error)
}

// TokenManagerConfig 配置 OpenAPI refresh_token 四重防作废管理器。
type TokenManagerConfig struct {
	Store              *Store
	Refresher          OpenAPIRefresher
	FileLock           *lock.FileLock
	EventBus           events.Bus
	KeepaliveRatio     float64
	MinRefreshCooldown time.Duration
	KeepaliveInterval  time.Duration
	RefreshTimeout     time.Duration
	MaxRefreshFailures int
	Clock              func() time.Time
}

// TokenManager 实现 OpenAPI 一次性滚动 refresh_token 的四重防作废锁控与主动保活守护。
type TokenManager struct {
	store              *Store
	refresher          OpenAPIRefresher
	fileLock           *lock.FileLock
	eventBus           events.Bus
	keepaliveRatio     float64
	minRefreshCooldown time.Duration
	keepaliveInterval  time.Duration
	refreshTimeout     time.Duration
	maxRefreshFailures int
	now                func() time.Time

	locksMu      sync.Mutex
	accountLocks map[string]*sync.Mutex
	failCounts   map[string]int
}

// NewTokenManager 创建四重防作废 TokenManager。
func NewTokenManager(cfg TokenManagerConfig) *TokenManager {
	ratio := cfg.KeepaliveRatio
	if ratio <= 0 || ratio >= 1 {
		ratio = DefaultKeepaliveRatio
	}
	cooldown := cfg.MinRefreshCooldown
	if cooldown < 0 {
		cooldown = DefaultMinRefreshCooldown
	}
	if cfg.MinRefreshCooldown == 0 {
		cooldown = DefaultMinRefreshCooldown
	}
	interval := cfg.KeepaliveInterval
	if interval <= 0 {
		interval = DefaultKeepaliveInterval
	}
	refreshTimeout := cfg.RefreshTimeout
	if refreshTimeout <= 0 {
		refreshTimeout = DefaultRefreshTimeout
	}
	maxFails := cfg.MaxRefreshFailures
	if maxFails <= 0 {
		maxFails = DefaultMaxRefreshFailures
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &TokenManager{
		store:              cfg.Store,
		refresher:          cfg.Refresher,
		fileLock:           cfg.FileLock,
		eventBus:           cfg.EventBus,
		keepaliveRatio:     ratio,
		minRefreshCooldown: cooldown,
		keepaliveInterval:  interval,
		refreshTimeout:     refreshTimeout,
		maxRefreshFailures: maxFails,
		now:                clock,
		accountLocks:       make(map[string]*sync.Mutex),
		failCounts:         make(map[string]int),
	}
}

func (m *TokenManager) accountLock(accountID string) *sync.Mutex {
	m.locksMu.Lock()
	defer m.locksMu.Unlock()
	mu, ok := m.accountLocks[accountID]
	if !ok {
		mu = &sync.Mutex{}
		m.accountLocks[accountID] = mu
	}
	return mu
}

// ReconcileOnStartup 在服务启动时自动比对 SQLite 与所有 auth_state.<account_id>.enc 备份文件的 token_version，
// 取更高版本自愈回写，确保崩溃后绝不回退到已作废的旧 refresh_token。
func (m *TokenManager) ReconcileOnStartup(ctx context.Context) (int, error) {
	seen := make(map[string]struct{})
	dbIDs, err := m.store.ListOpenAPIAccountIDs(ctx)
	if err != nil {
		return 0, fmt.Errorf("list sqlite openapi credentials: %w", err)
	}
	for _, id := range dbIDs {
		seen[id] = struct{}{}
	}
	backupIDs, err := m.store.ListBackupAccountIDs()
	if err != nil {
		return 0, fmt.Errorf("list backup auth_state files: %w", err)
	}
	for _, id := range backupIDs {
		seen[id] = struct{}{}
	}

	healed := 0
	for accountID := range seen {
		didHeal, err := m.ReconcileAccount(ctx, accountID)
		if err != nil {
			if errors.Is(err, ErrCredentialNotFound) {
				continue
			}
			return healed, err
		}
		if didHeal {
			healed++
		}
	}
	return healed, nil
}

// ReconcileAccount 持账号锁比对单个账号的 SQLite 与 .enc 备份版本并执行高版本自愈。
func (m *TokenManager) ReconcileAccount(ctx context.Context, accountID string) (bool, error) {
	mu := m.accountLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	_, healed, err := m.loadAndReconcileLocked(ctx, accountID)
	return healed, err
}

// SaveInitialTokens 在 PKCE 首次换票成功后原子写入 SQLite（BEGIN IMMEDIATE）并双写应急 .enc 备份。
func (m *TokenManager) SaveInitialTokens(ctx context.Context, accountID, appID string, tok *openapi.TokenResult) (TokenSnapshot, error) {
	if tok == nil || tok.AccessToken == "" || tok.RefreshToken == "" {
		return TokenSnapshot{}, errors.New("initial token pair must not be empty")
	}
	mu := m.accountLock(accountID)
	mu.Lock()
	defer mu.Unlock()

	now := m.now()
	ttl := tok.ExpiresIn
	if ttl <= 0 {
		ttl = defaultTokenTTLSeconds
	}
	expiresAt := now.Add(time.Duration(ttl) * time.Second)

	nextVersion := int64(1)
	if existing, _, err := m.loadAndReconcileLocked(ctx, accountID); err == nil && existing != nil {
		nextVersion = existing.TokenVersion + 1
	}

	payload := OpenAPITokenPayload{
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		ExpiresAt:    expiresAt,
		TTLSeconds:   ttl,
		UpdatedAt:    now,
	}
	encrypted, err := m.store.vault.EncryptJSON(payload)
	if err != nil {
		return TokenSnapshot{}, fmt.Errorf("encrypt initial token payload: %w", err)
	}
	rec := openAPICredentialRecord{
		AccountID:        accountID,
		EncryptedPayload: encrypted,
		Payload:          payload,
		TokenVersion:     nextVersion,
		AccessExpiresAt:  expiresAt,
		RefreshStatus:    RefreshStatusIdle,
		LastRefreshedAt:  now,
		UpdatedAt:        now,
	}

	if err := m.store.SaveOpenAPICredentialImmediate(ctx, rec, appID, true); err != nil {
		return TokenSnapshot{}, err
	}
	if err := m.store.WriteOpenAPIBackup(rec); err != nil {
		return TokenSnapshot{}, fmt.Errorf("dual-write initial auth backup: %w", err)
	}
	m.resetFailCount(accountID)

	return snapshotFromRecord(&rec), nil
}

// GetToken 返回账号当前令牌快照；若 access_token 已过期则经账号互斥锁 + Double-Check 串行刷新一次。
func (m *TokenManager) GetToken(ctx context.Context, accountID string) (TokenSnapshot, error) {
	mu := m.accountLock(accountID)
	mu.Lock()
	rec, _, err := m.loadAndReconcileLocked(ctx, accountID)
	mu.Unlock()
	if err != nil {
		if errors.Is(err, ErrCredentialNotFound) {
			return TokenSnapshot{}, provider.ErrChannelNotConfigured
		}
		return TokenSnapshot{}, err
	}

	now := m.now()
	if rec.RefreshStatus == RefreshStatusExpired {
		return TokenSnapshot{}, provider.ErrAuthExpired
	}
	if !rec.AccessExpiresAt.After(now) {
		return m.Refresh(ctx, accountID, rec.TokenVersion)
	}
	return snapshotFromRecord(rec), nil
}

// Refresh 执行一次性滚动 refresh_token 的并发安全刷新。
// 必须传入调用方持有的 expectedVersion：持锁后若库中 token_version > expectedVersion，
// 直接返回最新 access_token，严禁重复提交旧 refresh_token。
func (m *TokenManager) Refresh(ctx context.Context, accountID string, expectedVersion int64) (TokenSnapshot, error) {
	return m.refreshInternal(ctx, accountID, expectedVersion, true)
}

func (m *TokenManager) refreshInternal(ctx context.Context, accountID string, expectedVersion int64, bypassCooldown bool) (TokenSnapshot, error) {
	// 第一重防线：若绑定了 T1 进程级 flock，刷新前确认独占锁仍处于持有状态。
	if m.fileLock != nil && !m.fileLock.Held() {
		return TokenSnapshot{}, ErrProcessLockNotHeld
	}
	if m.refresher == nil {
		return TokenSnapshot{}, errors.New("openapi token refresher is not configured")
	}

	// 第二重防线：按 account_id 持有独立互斥锁 + token_version Double-Check。
	mu := m.accountLock(accountID)
	mu.Lock()
	defer mu.Unlock()

	cur, _, err := m.loadAndReconcileLocked(ctx, accountID)
	if err != nil {
		if errors.Is(err, ErrCredentialNotFound) {
			return TokenSnapshot{}, provider.ErrChannelNotConfigured
		}
		return TokenSnapshot{}, err
	}

	// 若凭据已标记为 expired（例如先到并发协程已触发失效），严禁重放旧 refresh_token 或重复告警。
	if cur.RefreshStatus == RefreshStatusExpired {
		return TokenSnapshot{}, provider.ErrAuthExpired
	}

	// Double-Check：其他并发协程已先一步刷新成功，直接复用最新令牌，严禁重放旧 refresh_token。
	if cur.TokenVersion > expectedVersion {
		return snapshotFromRecord(cur), nil
	}
	if cur.TokenVersion < expectedVersion {
		return TokenSnapshot{}, fmt.Errorf("%w: db=%d expected=%d", ErrStaleTokenVersion, cur.TokenVersion, expectedVersion)
	}

	now := m.now()
	if !bypassCooldown && !cur.LastRefreshedAt.IsZero() && now.Sub(cur.LastRefreshedAt) < m.minRefreshCooldown {
		return snapshotFromRecord(cur), nil
	}

	// 发起上游一次性换票请求前检查调用方上下文是否已取消。
	if err := ctx.Err(); err != nil {
		return TokenSnapshot{}, err
	}

	// 一旦进入上游刷新流程，使用脱离调用方取消的独立超时上下文，防止上游已轮换旧票但调用方中途取消导致丢票。
	upstreamCtx, cancelUpstream := context.WithTimeout(context.WithoutCancel(ctx), m.refreshTimeout)
	defer cancelUpstream()

	// 第三重防线：刷新前标记 refresh_status='refreshing'。
	if err := m.store.MarkRefreshStatus(upstreamCtx, accountID, AuthTypeOpenAPI, RefreshStatusRefreshing, "", now); err != nil {
		return TokenSnapshot{}, fmt.Errorf("mark refreshing status: %w", err)
	}

	refreshed, refErr := m.refresher.RefreshToken(upstreamCtx, cur.Payload.RefreshToken)
	if refErr != nil {
		return m.handleRefreshFailureLocked(upstreamCtx, accountID, cur.TokenVersion, refErr)
	}

	afterNow := m.now()
	ttl := refreshed.ExpiresIn
	if ttl <= 0 {
		ttl = cur.Payload.TTLSeconds
	}
	if ttl <= 0 {
		ttl = defaultTokenTTLSeconds
	}
	newExpiresAt := afterNow.Add(time.Duration(ttl) * time.Second)
	newVersion := cur.TokenVersion + 1

	newPayload := OpenAPITokenPayload{
		AccessToken:  refreshed.AccessToken,
		RefreshToken: refreshed.RefreshToken,
		ExpiresAt:    newExpiresAt,
		TTLSeconds:   ttl,
		UpdatedAt:    afterNow,
	}
	encrypted, encErr := m.store.vault.EncryptJSON(newPayload)
	if encErr != nil {
		return TokenSnapshot{}, fmt.Errorf("encrypt refreshed token: %w", encErr)
	}

	newRec := openAPICredentialRecord{
		ID:               cur.ID,
		AccountID:        accountID,
		EncryptedPayload: encrypted,
		Payload:          newPayload,
		TokenVersion:     newVersion,
		AccessExpiresAt:  newExpiresAt,
		RefreshStatus:    RefreshStatusIdle,
		LastRefreshedAt:  afterNow,
		UpdatedAt:        afterNow,
	}

	// 单个 SQLite BEGIN IMMEDIATE 事务写回并递增 token_version；
	// 上游一次性 refresh_token 已轮换，必须脱离调用方可能已取消的 ctx 以防中途丢票；
	// 同时原子双写应急密文文件（即使 SQLite 写入失败也先抢救双写 .enc 备份）。
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancelPersist()

	dbErr := m.store.SaveOpenAPICredentialImmediate(persistCtx, newRec, "", true)
	backupErr := m.store.WriteOpenAPIBackup(newRec)
	if dbErr != nil {
		return TokenSnapshot{}, fmt.Errorf("persist refreshed token to sqlite (backup_err=%v): %w", backupErr, dbErr)
	}
	if backupErr != nil {
		return TokenSnapshot{}, fmt.Errorf("dual-write refreshed auth backup: %w", backupErr)
	}

	m.resetFailCount(accountID)
	if m.eventBus != nil {
		m.eventBus.Publish(events.Event{
			Type:      EventTokenRefreshed,
			Timestamp: afterNow,
			Payload: AlertPayload{
				AccountID:    accountID,
				AuthType:     AuthTypeOpenAPI,
				TokenVersion: newVersion,
				Reason:       "token refreshed",
				OccurredAt:   afterNow,
			},
		})
	}

	return snapshotFromRecord(&newRec), nil
}

// RunKeepaliveOnce 执行一轮保活扫描：对剩余寿命 < 20% 且满足冷却窗口的账号静默续期。
func (m *TokenManager) RunKeepaliveOnce(ctx context.Context) error {
	ids, err := m.store.ListOpenAPIAccountIDs(ctx)
	if err != nil {
		return fmt.Errorf("keepalive list accounts: %w", err)
	}
	var firstErr error
	for _, accountID := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mu := m.accountLock(accountID)
		mu.Lock()
		rec, _, loadErr := m.loadAndReconcileLocked(ctx, accountID)
		mu.Unlock()
		if loadErr != nil {
			if firstErr == nil {
				firstErr = loadErr
			}
			continue
		}
		if rec.RefreshStatus == RefreshStatusExpired {
			continue
		}
		if !m.shouldKeepalive(rec) {
			continue
		}
		if _, refErr := m.refreshInternal(ctx, accountID, rec.TokenVersion, false); refErr != nil && firstErr == nil {
			firstErr = refErr
		}
	}
	return firstErr
}

// StartKeepalive 启动第四重防线后台保活守护协程，直至 ctx 取消。
func (m *TokenManager) StartKeepalive(ctx context.Context) {
	ticker := time.NewTicker(m.keepaliveInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = m.RunKeepaliveOnce(ctx)
			}
		}
	}()
}

// AccountTokenSource 返回绑定到单个账号的 openapi.TokenSource 适配器。
func (m *TokenManager) AccountTokenSource(accountID string) openapi.TokenSource {
	return &accountTokenSource{
		manager:   m,
		accountID: accountID,
	}
}

type accountTokenSource struct {
	manager   *TokenManager
	accountID string
}

func (s *accountTokenSource) GetAccessToken(ctx context.Context) (string, int64, error) {
	snap, err := s.manager.GetToken(ctx, s.accountID)
	if err != nil {
		return "", 0, err
	}
	return snap.AccessToken, snap.TokenVersion, nil
}

func (s *accountTokenSource) RefreshAccessToken(ctx context.Context, expectedVersion int64) (string, int64, error) {
	snap, err := s.manager.Refresh(ctx, s.accountID, expectedVersion)
	if err != nil {
		return "", 0, err
	}
	return snap.AccessToken, snap.TokenVersion, nil
}

func (m *TokenManager) shouldKeepalive(rec *openAPICredentialRecord) bool {
	now := m.now()
	if !rec.LastRefreshedAt.IsZero() && now.Sub(rec.LastRefreshedAt) < m.minRefreshCooldown {
		return false
	}
	ttl := time.Duration(rec.Payload.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultTokenTTLSeconds * time.Second
	}
	remaining := rec.AccessExpiresAt.Sub(now)
	threshold := time.Duration(float64(ttl) * m.keepaliveRatio)
	return remaining < threshold
}

func (m *TokenManager) loadAndReconcileLocked(ctx context.Context, accountID string) (*openAPICredentialRecord, bool, error) {
	dbRec, dbErr := m.store.GetOpenAPICredential(ctx, accountID)
	if dbErr != nil && !errors.Is(dbErr, ErrCredentialNotFound) {
		return nil, false, dbErr
	}
	backupRec, backupErr := m.store.ReadOpenAPIBackup(accountID)
	// 若备份损坏但 DB 有可用记录，优先使用 DB 并在下方覆写修复备份。
	if backupErr != nil && dbRec == nil {
		return nil, false, backupErr
	}

	if dbRec == nil && backupRec == nil {
		return nil, false, ErrCredentialNotFound
	}

	// 备份版本高于 SQLite：自愈回写至 SQLite（单次 BEGIN IMMEDIATE 事务）。
	if backupRec != nil && (dbRec == nil || backupRec.TokenVersion > dbRec.TokenVersion) {
		if dbRec == nil {
			exists, existErr := m.store.AccountExists(ctx, accountID)
			if existErr != nil {
				return nil, false, existErr
			}
			if !exists {
				return nil, false, ErrCredentialNotFound
			}
		}
		healed := *backupRec
		if dbRec != nil {
			healed.ID = dbRec.ID
		}
		healed.RefreshStatus = RefreshStatusIdle
		if healed.UpdatedAt.IsZero() {
			healed.UpdatedAt = m.now()
		}
		if err := m.store.SaveOpenAPICredentialImmediate(ctx, healed, "", false); err != nil {
			return nil, false, fmt.Errorf("self-heal sqlite from auth backup: %w", err)
		}
		now := m.now()
		_ = m.store.RecordAuditEvent(ctx, accountID, "auth", "warning", EventTokenReconciled,
			fmt.Sprintf("reconciled openapi token from emergency backup (version=%d)", healed.TokenVersion), now)
		if m.eventBus != nil {
			m.eventBus.Publish(events.Event{
				Type:      EventTokenReconciled,
				Timestamp: now,
				Payload: AlertPayload{
					AccountID:    accountID,
					AuthType:     AuthTypeOpenAPI,
					TokenVersion: healed.TokenVersion,
					Reason:       "healed sqlite from higher-version emergency backup",
					OccurredAt:   now,
				},
			})
		}
		return &healed, true, nil
	}

	// SQLite 版本更高或备份缺失：补写备份保持双份一致。
	if dbRec != nil && (backupRec == nil || dbRec.TokenVersion > backupRec.TokenVersion) {
		_ = m.store.WriteOpenAPIBackup(*dbRec)
	}
	return dbRec, false, nil
}

func (m *TokenManager) handleRefreshFailureLocked(ctx context.Context, accountID string, tokenVersion int64, refErr error) (TokenSnapshot, error) {
	now := m.now()
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelPersist()

	m.locksMu.Lock()
	m.failCounts[accountID]++
	fails := m.failCounts[accountID]
	m.locksMu.Unlock()

	if errors.Is(refErr, provider.ErrAuthExpired) || fails >= m.maxRefreshFailures {
		_ = m.store.MarkAccountAuthExpired(persistCtx, accountID, AuthTypeOpenAPI, refErr.Error(), now)
		if m.eventBus != nil {
			m.eventBus.Publish(events.Event{
				Type:      EventAuthExpired,
				Timestamp: now,
				Payload: AlertPayload{
					AccountID:    accountID,
					AuthType:     AuthTypeOpenAPI,
					TokenVersion: tokenVersion,
					Reason:       fmt.Sprintf("openapi refresh failed (%d/%d): %v", fails, m.maxRefreshFailures, refErr),
					OccurredAt:   now,
				},
			})
		}
		return TokenSnapshot{}, fmt.Errorf("%w: %v", provider.ErrAuthExpired, refErr)
	}

	_ = m.store.MarkRefreshStatus(persistCtx, accountID, AuthTypeOpenAPI, RefreshStatusFailed, refErr.Error(), now)
	return TokenSnapshot{}, refErr
}

func (m *TokenManager) resetFailCount(accountID string) {
	m.locksMu.Lock()
	delete(m.failCounts, accountID)
	m.locksMu.Unlock()
}

func snapshotFromRecord(rec *openAPICredentialRecord) TokenSnapshot {
	return TokenSnapshot{
		AccountID:       rec.AccountID,
		AccessToken:     rec.Payload.AccessToken,
		TokenVersion:    rec.TokenVersion,
		ExpiresAt:       rec.AccessExpiresAt,
		TTLSeconds:      rec.Payload.TTLSeconds,
		RefreshStatus:   rec.RefreshStatus,
		LastRefreshedAt: rec.LastRefreshedAt,
	}
}
