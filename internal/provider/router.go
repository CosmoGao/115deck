package provider

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/risk"
)

const (
	// DefaultOpenAPIUnavailableThreshold OpenAPI 连续不可用达到该次数后触发显式降级。
	DefaultOpenAPIUnavailableThreshold = 2
	// DefaultRecoveryProbeInterval 降级至 Cookie 后定期探测 OpenAPI 恢复的默认周期。
	DefaultRecoveryProbeInterval = 5 * time.Minute
	// EventRouterStatusChanged 账号双模路由与状态机变更事件类型。
	EventRouterStatusChanged = "provider.status_changed"
)

// StatusTransition 描述账号双模状态机的一次显式迁移。
type StatusTransition struct {
	AccountID  string        `json:"account_id"`
	From       AccountStatus `json:"from"`
	To         AccountStatus `json:"to"`
	Channel    ChannelType   `json:"channel,omitempty"`
	Reason     string        `json:"reason,omitempty"`
	OccurredAt time.Time     `json:"occurred_at"`
}

// RouterState 为双模路由器对外透出的实时运行态快照。
type RouterState struct {
	AccountID                  string        `json:"account_id"`
	RoutingMode                RoutingMode   `json:"routing_mode"`
	AllowCookieFallback        bool          `json:"allow_cookie_fallback"`
	Status                     AccountStatus `json:"status"`
	ActiveChannel              ChannelType   `json:"active_channel,omitempty"`
	LastChannel                ChannelType   `json:"last_channel,omitempty"`
	Degraded                   bool          `json:"degraded"`
	ConsecutiveOpenAPIFailures int           `json:"consecutive_openapi_failures"`
	LastOpenAPIProbeAt         *time.Time    `json:"last_openapi_probe_at,omitempty"`
}

// RouterConfig 配置双模通道路由器。
type RouterConfig struct {
	AccountID            string
	RoutingMode          RoutingMode
	AllowCookieFallback  bool
	OpenAPI              CloudProvider
	Cookie               CloudProvider
	RiskGuard            *risk.Guard
	EventBus             events.Bus
	UnavailableThreshold int
	RecoveryProbeEvery   time.Duration
	Clock                func() time.Time
	OnStatusChange       func(tr StatusTransition)
}

// Router 实现 OpenAPI 与独立端 Cookie 双模策略路由、显式降级、定期探测恢复与风控联动。
type Router struct {
	accountID        string
	openAPI          CloudProvider
	cookie           CloudProvider
	riskGuard        *risk.Guard
	eventBus         events.Bus
	unavailThreshold int
	probeInterval    time.Duration
	now              func() time.Time
	onStatusChange   func(tr StatusTransition)

	mu                sync.Mutex
	pinsInvalidated   bool
	mode              RoutingMode
	allowFallback     bool
	status            AccountStatus
	activeChannel     ChannelType
	lastChannel       ChannelType
	degraded          bool
	consecOpenAPIFail int
	lastProbeAt       time.Time
}

// NewRouter 创建双模通道路由器。
func NewRouter(cfg RouterConfig) *Router {
	mode := cfg.RoutingMode
	if !mode.Valid() {
		mode = RoutingOpenAPIPreferred
	}
	threshold := cfg.UnavailableThreshold
	if threshold <= 0 {
		threshold = DefaultOpenAPIUnavailableThreshold
	}
	probeEvery := cfg.RecoveryProbeEvery
	if probeEvery <= 0 {
		probeEvery = DefaultRecoveryProbeInterval
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}

	r := &Router{
		accountID:        cfg.AccountID,
		openAPI:          cfg.OpenAPI,
		cookie:           cfg.Cookie,
		riskGuard:        cfg.RiskGuard,
		eventBus:         cfg.EventBus,
		unavailThreshold: threshold,
		probeInterval:    probeEvery,
		now:              clock,
		onStatusChange:   cfg.OnStatusChange,
		mode:             mode,
		allowFallback:    cfg.AllowCookieFallback,
	}
	r.initStatusLocked()
	return r
}

func (r *Router) initStatusLocked() {
	switch r.mode {
	case RoutingOpenAPIOnly:
		if r.openAPI != nil {
			r.status = StatusActiveOpenAPI
			r.activeChannel = ChannelOpenAPI
		} else {
			r.status = StatusUnconfigured
			r.activeChannel = ""
		}
	case RoutingCookieOnly:
		if r.cookie != nil {
			r.status = StatusActiveCookie
			r.activeChannel = ChannelCookie
		} else {
			r.status = StatusUnconfigured
			r.activeChannel = ""
		}
	case RoutingOpenAPIPreferred:
		if r.openAPI != nil {
			r.status = StatusActiveOpenAPI
			r.activeChannel = ChannelOpenAPI
		} else if r.allowFallback && r.cookie != nil {
			r.status = StatusDegradedCookie
			r.activeChannel = ChannelCookie
			r.degraded = true
		} else {
			r.status = StatusUnconfigured
			r.activeChannel = ""
		}
	}
}

// UpdatePolicy 动态更新账号的双模路由策略与 Cookie 自动降级开关。
func (r *Router) UpdatePolicy(mode RoutingMode, allowCookieFallback bool) {
	if !mode.Valid() {
		return
	}
	r.mu.Lock()
	r.mode = mode
	r.allowFallback = allowCookieFallback
	if mode != RoutingOpenAPIPreferred || !allowCookieFallback {
		r.degraded = false
		r.consecOpenAPIFail = 0
	}
	prev := r.status
	r.initStatusLocked()
	tr := r.makeTransitionLocked(prev, r.status, r.activeChannel, "routing policy updated")
	r.mu.Unlock()

	r.emitTransition(tr)
}

// State 返回路由器当前策略、状态机状态与实际通道快照。
func (r *Router) State() RouterState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RouterState{
		AccountID:                  r.accountID,
		RoutingMode:                r.mode,
		AllowCookieFallback:        r.allowFallback,
		Status:                     r.status,
		ActiveChannel:              r.activeChannel,
		LastChannel:                r.lastChannel,
		Degraded:                   r.degraded,
		ConsecutiveOpenAPIFailures: r.consecOpenAPIFail,
	}
	if !r.lastProbeAt.IsZero() {
		t := r.lastProbeAt
		st.LastOpenAPIProbeAt = &t
	}
	return st
}

// ActiveChannel 返回当前规划使用的通道类型。
func (r *Router) ActiveChannel() ChannelType {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeChannel
}

// LastChannel 返回最近一次真实执行业务请求的通道类型。
func (r *Router) LastChannel() ChannelType {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastChannel
}

// AccountStatus 返回当前账号状态机状态。
func (r *Router) AccountStatus() AccountStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// Capabilities 返回当前路由策略下精准聚合的能力声明。
//   - openapi_only：仅返回 OpenAPI 能力（ExportDir=false，DownloadURL/OfflineTask 取决于 OpenAPI 通道）；
//   - cookie_only：仅返回 Cookie 能力；
//   - openapi_preferred：当前走 OpenAPI 且 allow_cookie_fallback=true 且 Cookie 具备某项扩展能力时，
//     汇总可用能力。文件管理计划必须单独校验 PinnedChannel 的实际能力。
func (r *Router) Capabilities() Capabilities {
	r.mu.Lock()
	mode := r.mode
	allowFallback := r.allowFallback
	degraded := r.degraded
	openAPI := r.openAPI
	ck := r.cookie
	r.mu.Unlock()

	switch mode {
	case RoutingOpenAPIOnly:
		if openAPI != nil {
			return channelCapabilities(openAPI)
		}
		return Capabilities{}
	case RoutingCookieOnly:
		if ck != nil {
			return channelCapabilities(ck)
		}
		return Capabilities{}
	case RoutingOpenAPIPreferred:
		if degraded && allowFallback && ck != nil {
			return channelCapabilities(ck)
		}
		if openAPI != nil {
			caps := channelCapabilities(openAPI)
			if allowFallback && ck != nil {
				ckCaps := channelCapabilities(ck)
				caps.FileInfo = caps.FileInfo || ckCaps.FileInfo
				caps.Rename = caps.Rename || ckCaps.Rename
				caps.Move = caps.Move || ckCaps.Move
				caps.Recycle = caps.Recycle || ckCaps.Recycle
				caps.RecycleList = caps.RecycleList || ckCaps.RecycleList
				caps.RecycleRevert = caps.RecycleRevert || ckCaps.RecycleRevert
				if ckCaps.ExportDir {
					caps.ExportDir = true
				}
				if ckCaps.DownloadURL {
					caps.DownloadURL = true
				}
				if ckCaps.OfflineTask {
					caps.OfflineTask = true
				}
			}
			return caps
		}
		if allowFallback && ck != nil {
			return channelCapabilities(ck)
		}
		return Capabilities{}
	default:
		return Capabilities{}
	}
}

// ProbeOpenAPIRecovery 主动探测 OpenAPI 是否恢复可用；若恢复则从 degraded_cookie 切回 active_openapi。
func (r *Router) ProbeOpenAPIRecovery(ctx context.Context) (bool, error) {
	r.mu.Lock()
	openAPI := r.openAPI
	r.lastProbeAt = r.now()
	r.mu.Unlock()

	if openAPI == nil {
		return false, ErrChannelNotConfigured
	}
	if err := r.waitRiskQuota(ctx); err != nil {
		return false, err
	}

	_, err := openAPI.UserInfo(ctx)
	if err != nil {
		r.handleRiskIfNeeded(err)
		return false, err
	}

	if r.riskGuard != nil {
		r.riskGuard.RecordSuccess(r.accountID)
		if circuitErr := r.riskGuard.CheckCircuit(r.accountID); circuitErr != nil {
			r.transitionTo(StatusRiskPaused, ChannelOpenAPI, circuitErr.Error())
			return false, circuitErr
		}
	}

	r.mu.Lock()
	// 探测期间若策略已被切换为 cookie_only，严禁覆写为 active_openapi。
	if r.mode == RoutingCookieOnly {
		r.mu.Unlock()
		return false, nil
	}
	prev := r.status
	r.degraded = false
	r.consecOpenAPIFail = 0
	r.activeChannel = ChannelOpenAPI
	r.lastChannel = ChannelOpenAPI
	r.status = StatusActiveOpenAPI
	tr := r.makeTransitionLocked(prev, r.status, ChannelOpenAPI, "openapi recovery probe succeeded")
	r.mu.Unlock()

	r.emitTransition(tr)
	return true, nil
}

// StartRecoveryProber 启动后台周期探测协程：当处于 degraded_cookie 时定期探测 OpenAPI 恢复。
func (r *Router) StartRecoveryProber(ctx context.Context) {
	ticker := time.NewTicker(r.probeInterval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				st := r.State()
				if st.Degraded && st.RoutingMode == RoutingOpenAPIPreferred {
					_, _ = r.ProbeOpenAPIRecovery(ctx)
				}
			}
		}
	}()
}

// ResumeFromRisk 解除风控熔断并同步恢复账号状态机。
func (r *Router) ResumeFromRisk() {
	if r.riskGuard != nil {
		r.riskGuard.ResumeAccount(r.accountID)
	}
	r.mu.Lock()
	prev := r.status
	if r.status == StatusRiskPaused {
		switch {
		case r.degraded && r.cookie != nil:
			r.status = StatusDegradedCookie
			r.activeChannel = ChannelCookie
		case r.mode == RoutingCookieOnly && r.cookie != nil:
			r.status = StatusActiveCookie
			r.activeChannel = ChannelCookie
		case r.openAPI != nil:
			r.status = StatusActiveOpenAPI
			r.activeChannel = ChannelOpenAPI
		default:
			r.status = StatusUnconfigured
		}
	}
	tr := r.makeTransitionLocked(prev, r.status, r.activeChannel, "risk circuit resumed")
	r.mu.Unlock()

	r.emitTransition(tr)
}

// UserInfo 按双模策略执行用户信息查询并标记实际使用通道。
func (r *Router) UserInfo(ctx context.Context) (*UserInfo, error) {
	var out *UserInfo
	ch, err := r.execute(ctx, func(p CloudProvider) error {
		res, callErr := p.UserInfo(ctx)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// ListDir 按双模策略执行分页目录列举并标记实际使用通道。
func (r *Router) ListDir(ctx context.Context, cid string, offset, limit int64) (*DirListing, error) {
	var out *DirListing
	ch, err := r.execute(ctx, func(p CloudProvider) error {
		res, callErr := p.ListDir(ctx, cid, offset, limit)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// Mkdir 按双模策略执行目录创建并标记实际使用通道。
func (r *Router) Mkdir(ctx context.Context, parentCID, name string) (*MkdirResult, error) {
	var out *MkdirResult
	ch, err := r.execute(ctx, func(p CloudProvider) error {
		res, callErr := p.Mkdir(ctx, parentCID, name)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// UploadInit 按双模策略执行上传初始化（三态结果）并标记实际使用通道。
func (r *Router) UploadInit(ctx context.Context, req UploadInitRequest) (*UploadInitResult, error) {
	var out *UploadInitResult
	ch, err := r.execute(ctx, func(p CloudProvider) error {
		res, callErr := p.UploadInit(ctx, req)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// UploadResumeToken 按双模策略执行分片续传 STS 换签并标记实际使用通道。
func (r *Router) UploadResumeToken(ctx context.Context, req ResumeTokenRequest) (*ResumeTokenResult, error) {
	var out *ResumeTokenResult
	ch, err := r.execute(ctx, func(p CloudProvider) error {
		res, callErr := p.UploadResumeToken(ctx, req)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

var (
	_ DirTreeExporter     = (*Router)(nil)
	_ DownloadURLProvider = (*Router)(nil)
	_ OfflineTaskProvider = (*Router)(nil)
)

// GetDownloadURL 按双模策略与全局风控守卫获取绑定 User-Agent 的临时下载直链。
func (r *Router) GetDownloadURL(ctx context.Context, pickCode string) (*DownloadURLResult, error) {
	var out *DownloadURLResult
	ch, err := r.executeCapability(
		ctx,
		"downloadURL",
		func(p CloudProvider) bool {
			_, ok := p.(DownloadURLProvider)
			return ok && p.Capabilities().DownloadURL
		},
		func(p CloudProvider) error {
			dp := p.(DownloadURLProvider)
			res, callErr := dp.GetDownloadURL(ctx, pickCode)
			if callErr != nil {
				return callErr
			}
			out = res
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// AddOfflineTasks 按双模策略与全局风控守卫批量提交离线下载链接（严格零云端删改）。
func (r *Router) AddOfflineTasks(ctx context.Context, req AddOfflineTasksRequest) (*AddOfflineTasksResult, error) {
	var out *AddOfflineTasksResult
	ch, err := r.executeCapability(
		ctx,
		"offlineAddTasks",
		func(p CloudProvider) bool {
			_, ok := p.(OfflineTaskProvider)
			return ok && p.Capabilities().OfflineTask
		},
		func(p CloudProvider) error {
			op := p.(OfflineTaskProvider)
			res, callErr := op.AddOfflineTasks(ctx, req)
			if callErr != nil {
				return callErr
			}
			out = res
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// ListOfflineTasks 按双模策略与全局风控守卫分页只读查询远端离线任务列表。
func (r *Router) ListOfflineTasks(ctx context.Context, page int) (*OfflineTaskList, error) {
	var out *OfflineTaskList
	ch, err := r.executeCapability(
		ctx,
		"offlineListTasks",
		func(p CloudProvider) bool {
			_, ok := p.(OfflineTaskProvider)
			return ok && p.Capabilities().OfflineTask
		},
		func(p CloudProvider) error {
			op := p.(OfflineTaskProvider)
			res, callErr := op.ListOfflineTasks(ctx, page)
			if callErr != nil {
				return callErr
			}
			out = res
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// OfflineQuota 按双模策略与全局风控守卫只读查询远端离线下载配额。
func (r *Router) OfflineQuota(ctx context.Context) (*OfflineQuotaInfo, error) {
	var out *OfflineQuotaInfo
	ch, err := r.executeCapability(
		ctx,
		"offlineQuota",
		func(p CloudProvider) bool {
			_, ok := p.(OfflineTaskProvider)
			return ok && p.Capabilities().OfflineTask
		},
		func(p CloudProvider) error {
			op := p.(OfflineTaskProvider)
			res, callErr := op.OfflineQuota(ctx)
			if callErr != nil {
				return callErr
			}
			out = res
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

func (r *Router) executeCapability(
	ctx context.Context,
	op string,
	supports func(CloudProvider) bool,
	fn func(CloudProvider) error,
) (ChannelType, error) {
	// 严格经由全局单账号风控守卫限流与熔断检查，绝不绕过 internal/risk。
	if err := r.waitRiskQuota(ctx); err != nil {
		return "", err
	}

	r.mu.Lock()
	mode := r.mode
	allowFallback := r.allowFallback
	degraded := r.degraded
	now := r.now()
	shouldProbe := degraded && mode == RoutingOpenAPIPreferred && r.openAPI != nil &&
		r.probeInterval > 0 && now.Sub(r.lastProbeAt) >= r.probeInterval
	if shouldProbe {
		r.lastProbeAt = now
	}
	r.mu.Unlock()

	if shouldProbe {
		_, probeErr := r.ProbeOpenAPIRecovery(ctx)
		if probeErr != nil {
			if IsRiskTrigger(probeErr) || errors.Is(probeErr, risk.ErrCircuitOpen) || ctx.Err() != nil {
				return ChannelOpenAPI, probeErr
			}
		}
		if r.riskGuard != nil {
			if circuitErr := r.riskGuard.CheckCircuit(r.accountID); circuitErr != nil {
				r.transitionTo(StatusRiskPaused, ChannelOpenAPI, circuitErr.Error())
				return ChannelOpenAPI, circuitErr
			}
		}
		r.mu.Lock()
		mode = r.mode
		allowFallback = r.allowFallback
		degraded = r.degraded
		r.mu.Unlock()
	}

	switch mode {
	case RoutingOpenAPIOnly:
		if r.openAPI == nil {
			return "", ErrChannelNotConfigured
		}
		if !supports(r.openAPI) {
			return ChannelOpenAPI, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelOpenAPI,
				Operation: op,
				Message:   "openapi provider does not support " + op,
			}
		}
		return r.execStrictOpenAPI(fn)

	case RoutingCookieOnly:
		if r.cookie == nil {
			return "", ErrChannelNotConfigured
		}
		if !supports(r.cookie) {
			return ChannelCookie, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelCookie,
				Operation: op,
				Message:   "cookie provider does not support " + op,
			}
		}
		return r.execStrictCookie(fn)

	case RoutingOpenAPIPreferred:
		if degraded {
			if !allowFallback || r.cookie == nil {
				return "", ErrChannelNotConfigured
			}
			if !supports(r.cookie) {
				return ChannelCookie, &APIError{
					Sentinel:  ErrUnsupportedCapability,
					Channel:   ChannelCookie,
					Operation: op,
					Message:   "cookie provider does not support " + op,
				}
			}
			return r.execDegradedCookie(fn)
		}

		if r.openAPI == nil {
			if allowFallback && r.cookie != nil {
				if !supports(r.cookie) {
					return ChannelCookie, &APIError{
						Sentinel:  ErrUnsupportedCapability,
						Channel:   ChannelCookie,
						Operation: op,
						Message:   "cookie provider does not support " + op,
					}
				}
				r.enterDegraded("openapi provider not configured; degraded to cookie")
				return r.execDegradedCookie(fn)
			}
			return "", ErrChannelNotConfigured
		}

		if supports(r.openAPI) {
			err := fn(r.openAPI)
			if err == nil {
				r.recordSuccess(ChannelOpenAPI, StatusActiveOpenAPI)
				return ChannelOpenAPI, nil
			}
			// 风控 405/429/验证码属于账号级限制，严禁切换 Cookie 规避，立即全局熔断。
			if r.handleRiskIfNeeded(err) {
				return ChannelOpenAPI, err
			}
			if IsOpenAPIUnavailable(err) {
				r.mu.Lock()
				r.consecOpenAPIFail++
				fails := r.consecOpenAPIFail
				threshold := r.unavailThreshold
				r.mu.Unlock()
				if !allowFallback || r.cookie == nil || !supports(r.cookie) {
					return ChannelOpenAPI, err
				}
				if fails >= threshold {
					r.enterDegraded("openapi consecutive unavailability reached threshold")
					if waitErr := r.waitRiskQuota(ctx); waitErr != nil {
						return ChannelCookie, waitErr
					}
					return r.execDegradedCookie(fn)
				}
				return ChannelOpenAPI, err
			}
			if IsAuthExpired(err) {
				if allowFallback && r.cookie != nil && supports(r.cookie) {
					r.enterDegraded("openapi auth expired; degraded to cookie fallback")
					if waitErr := r.waitRiskQuota(ctx); waitErr != nil {
						return ChannelCookie, waitErr
					}
					return r.execDegradedCookie(fn)
				}
				r.transitionTo(StatusAuthExpired, ChannelOpenAPI, "openapi auth expired without fallback")
				return ChannelOpenAPI, err
			}
			return ChannelOpenAPI, err
		}

		// OpenAPI 未实现该可选能力时，按策略决定是否单次定向路由至 Cookie。
		if !allowFallback {
			return ChannelOpenAPI, &APIError{
				Sentinel:  ErrFallbackDisabled,
				Channel:   ChannelOpenAPI,
				Operation: op,
				Message:   op + " requires cookie fallback, which is disabled for this account",
			}
		}
		if r.cookie == nil || !supports(r.cookie) {
			return ChannelOpenAPI, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelOpenAPI,
				Operation: op,
				Message:   op + " is unsupported on configured channels",
			}
		}
		err := fn(r.cookie)
		if err == nil {
			r.recordTargetedSuccess(ChannelCookie)
			return ChannelCookie, nil
		}
		r.handleRiskIfNeeded(err)
		return ChannelCookie, err

	default:
		return "", ErrChannelNotConfigured
	}
}

// StartExportDir 按双模路由策略与全局风控守卫执行只读目录树异步导出。
// 在 openapi_preferred 且开启 allow_cookie_fallback 时，仅本次只读能力调用定向路由至 Cookie 通道，
// 绝不将常规 OpenAPI 路由状态永久降级为 degraded_cookie。
func (r *Router) StartExportDir(ctx context.Context, req ExportDirRequest) (*ExportDirTask, error) {
	var out *ExportDirTask
	ch, err := r.executeDirExport(ctx, "exportDirStart", func(exp DirTreeExporter) error {
		res, callErr := exp.StartExportDir(ctx, req)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

// PollExportDir 按双模路由策略与全局风控守卫轮询目录树导出任务状态。
func (r *Router) PollExportDir(ctx context.Context, exportID string) (*ExportDirStatus, error) {
	var out *ExportDirStatus
	ch, err := r.executeDirExport(ctx, "exportDirPoll", func(exp DirTreeExporter) error {
		res, callErr := exp.PollExportDir(ctx, exportID)
		if callErr != nil {
			return callErr
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	if out != nil {
		out.ChannelUsed = ch
	}
	return out, nil
}

func (r *Router) executeDirExport(ctx context.Context, op string, fn func(exp DirTreeExporter) error) (ChannelType, error) {
	// 严格经由全局单账号风控守卫限流与熔断检查，绝不绕过 internal/risk。
	if err := r.waitRiskQuota(ctx); err != nil {
		return "", err
	}

	r.mu.Lock()
	mode := r.mode
	allowFallback := r.allowFallback
	degraded := r.degraded
	openAPI := r.openAPI
	ck := r.cookie
	r.mu.Unlock()

	switch mode {
	case RoutingOpenAPIOnly:
		if openAPI != nil {
			if exp, ok := openAPI.(DirTreeExporter); ok && openAPI.Capabilities().ExportDir {
				return r.execDirExportOnChannel(exp, ChannelOpenAPI, StatusActiveOpenAPI, false, fn)
			}
		}
		return ChannelOpenAPI, &APIError{
			Sentinel:  ErrUnsupportedCapability,
			Channel:   ChannelOpenAPI,
			Operation: op,
			Message:   "openapi_only routing mode does not support export_dir",
		}

	case RoutingCookieOnly:
		if ck == nil {
			return "", ErrChannelNotConfigured
		}
		exp, ok := ck.(DirTreeExporter)
		if !ok || !ck.Capabilities().ExportDir {
			return ChannelCookie, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelCookie,
				Operation: op,
				Message:   "cookie provider does not support export_dir",
			}
		}
		return r.execDirExportOnChannel(exp, ChannelCookie, StatusActiveCookie, false, fn)

	case RoutingOpenAPIPreferred:
		if degraded {
			if !allowFallback || ck == nil {
				return "", ErrChannelNotConfigured
			}
			exp, ok := ck.(DirTreeExporter)
			if !ok || !ck.Capabilities().ExportDir {
				return ChannelCookie, &APIError{
					Sentinel:  ErrUnsupportedCapability,
					Channel:   ChannelCookie,
					Operation: op,
					Message:   "cookie provider does not support export_dir",
				}
			}
			return r.execDirExportOnChannel(exp, ChannelCookie, StatusDegradedCookie, false, fn)
		}

		// 若 OpenAPI 通道自身声明支持（例如扩展实现或测试夹具），优先在 OpenAPI 上执行。
		if openAPI != nil {
			if exp, ok := openAPI.(DirTreeExporter); ok && openAPI.Capabilities().ExportDir {
				return r.execDirExportOnChannel(exp, ChannelOpenAPI, StatusActiveOpenAPI, false, fn)
			}
		}

		if !allowFallback {
			return ChannelOpenAPI, &APIError{
				Sentinel:  ErrFallbackDisabled,
				Channel:   ChannelOpenAPI,
				Operation: op,
				Message:   "export_dir requires cookie fallback, which is disabled for this account",
			}
		}
		if ck == nil {
			return ChannelOpenAPI, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelOpenAPI,
				Operation: op,
				Message:   "export_dir is unsupported on openapi and cookie channel is not configured",
			}
		}
		exp, ok := ck.(DirTreeExporter)
		if !ok || !ck.Capabilities().ExportDir {
			return ChannelCookie, &APIError{
				Sentinel:  ErrUnsupportedCapability,
				Channel:   ChannelCookie,
				Operation: op,
				Message:   "cookie provider does not support export_dir",
			}
		}
		// 仅本次只读能力调用定向路由至 Cookie，不将常规 OpenAPI 路由状态降级为 degraded_cookie。
		return r.execDirExportOnChannel(exp, ChannelCookie, StatusActiveOpenAPI, true, fn)

	default:
		return "", ErrChannelNotConfigured
	}
}

func (r *Router) execDirExportOnChannel(
	exp DirTreeExporter,
	ch ChannelType,
	nextStatus AccountStatus,
	preserveOpenAPIRoute bool,
	fn func(exp DirTreeExporter) error,
) (ChannelType, error) {
	err := fn(exp)
	if err == nil {
		if preserveOpenAPIRoute {
			r.recordTargetedSuccess(ChannelCookie)
		} else {
			r.recordSuccess(ch, nextStatus)
		}
		return ch, nil
	}
	if r.handleRiskIfNeeded(err) {
		return ch, err
	}
	if IsAuthExpired(err) && !preserveOpenAPIRoute {
		reason := "cookie auth expired during export_dir"
		if ch == ChannelOpenAPI {
			reason = "openapi auth expired during export_dir"
		}
		r.transitionTo(StatusAuthExpired, ch, reason)
	}
	return ch, err
}

func (r *Router) recordTargetedSuccess(ch ChannelType) {
	if r.riskGuard != nil {
		r.riskGuard.RecordSuccess(r.accountID)
		if r.riskGuard.State(r.accountID).Paused {
			r.transitionTo(StatusRiskPaused, ch, "preserving risk_paused during active circuit window")
			return
		}
	}
	r.mu.Lock()
	// 仅更新 lastChannel，不改变 activeChannel / degraded / active_openapi 常规路由状态。
	r.lastChannel = ch
	r.mu.Unlock()
}

func (r *Router) execute(ctx context.Context, fn func(p CloudProvider) error) (ChannelType, error) {
	if err := r.waitRiskQuota(ctx); err != nil {
		return "", err
	}

	r.mu.Lock()
	mode := r.mode
	allowFallback := r.allowFallback
	degraded := r.degraded
	now := r.now()
	shouldProbe := degraded && mode == RoutingOpenAPIPreferred && r.openAPI != nil &&
		r.probeInterval > 0 && now.Sub(r.lastProbeAt) >= r.probeInterval
	if shouldProbe {
		// 持锁立即推进 lastProbeAt，防止高并发降级请求在同一时间窗口触发探测风暴。
		r.lastProbeAt = now
	}
	r.mu.Unlock()

	if shouldProbe {
		_, probeErr := r.ProbeOpenAPIRecovery(ctx)
		if probeErr != nil {
			// 探测遭遇风控熔断、熔断未期满或调用方上下文已取消时立即中止，严禁回退继续调用 Cookie。
			if IsRiskTrigger(probeErr) || errors.Is(probeErr, risk.ErrCircuitOpen) || ctx.Err() != nil {
				return ChannelOpenAPI, probeErr
			}
		}
		if r.riskGuard != nil {
			if circuitErr := r.riskGuard.CheckCircuit(r.accountID); circuitErr != nil {
				r.transitionTo(StatusRiskPaused, ChannelOpenAPI, circuitErr.Error())
				return ChannelOpenAPI, circuitErr
			}
		}
		r.mu.Lock()
		mode = r.mode
		allowFallback = r.allowFallback
		degraded = r.degraded
		r.mu.Unlock()
	}

	switch mode {
	case RoutingOpenAPIOnly:
		return r.execStrictOpenAPI(fn)
	case RoutingCookieOnly:
		return r.execStrictCookie(fn)
	case RoutingOpenAPIPreferred:
		if degraded {
			return r.execDegradedCookie(fn)
		}
		return r.execOpenAPIPreferred(ctx, allowFallback, fn)
	default:
		return "", ErrChannelNotConfigured
	}
}

func (r *Router) execStrictOpenAPI(fn func(p CloudProvider) error) (ChannelType, error) {
	if r.openAPI == nil {
		return "", ErrChannelNotConfigured
	}
	err := fn(r.openAPI)
	if err == nil {
		r.recordSuccess(ChannelOpenAPI, StatusActiveOpenAPI)
		return ChannelOpenAPI, nil
	}
	if r.handleRiskIfNeeded(err) {
		return ChannelOpenAPI, err
	}
	if IsAuthExpired(err) {
		r.transitionTo(StatusAuthExpired, ChannelOpenAPI, "openapi auth expired")
	}
	return ChannelOpenAPI, err
}

func (r *Router) execStrictCookie(fn func(p CloudProvider) error) (ChannelType, error) {
	if r.cookie == nil {
		return "", ErrChannelNotConfigured
	}
	err := fn(r.cookie)
	if err == nil {
		r.recordSuccess(ChannelCookie, StatusActiveCookie)
		return ChannelCookie, nil
	}
	if r.handleRiskIfNeeded(err) {
		return ChannelCookie, err
	}
	if IsAuthExpired(err) {
		r.transitionTo(StatusAuthExpired, ChannelCookie, "cookie auth expired")
	}
	return ChannelCookie, err
}

func (r *Router) execDegradedCookie(fn func(p CloudProvider) error) (ChannelType, error) {
	if r.cookie == nil {
		return "", ErrChannelNotConfigured
	}
	err := fn(r.cookie)
	if err == nil {
		r.recordSuccess(ChannelCookie, StatusDegradedCookie)
		return ChannelCookie, nil
	}
	if r.handleRiskIfNeeded(err) {
		return ChannelCookie, err
	}
	if IsAuthExpired(err) {
		r.transitionTo(StatusAuthExpired, ChannelCookie, "cookie auth expired while degraded")
	}
	return ChannelCookie, err
}

func (r *Router) execOpenAPIPreferred(ctx context.Context, allowFallback bool, fn func(p CloudProvider) error) (ChannelType, error) {
	if r.openAPI == nil {
		if allowFallback && r.cookie != nil {
			r.enterDegraded("openapi provider not configured; degraded to cookie")
			return r.execDegradedCookie(fn)
		}
		return "", ErrChannelNotConfigured
	}

	err := fn(r.openAPI)
	if err == nil {
		r.recordSuccess(ChannelOpenAPI, StatusActiveOpenAPI)
		return ChannelOpenAPI, nil
	}

	// 风控 405/429/验证码属于账号级限制，严禁通过切换 Cookie 规避，必须立即全局熔断。
	if r.handleRiskIfNeeded(err) {
		return ChannelOpenAPI, err
	}

	if IsOpenAPIUnavailable(err) {
		r.mu.Lock()
		r.consecOpenAPIFail++
		fails := r.consecOpenAPIFail
		threshold := r.unavailThreshold
		r.mu.Unlock()

		// 未显式开启 allow_cookie_fallback 时严禁越权切换至 Cookie。
		if !allowFallback || r.cookie == nil {
			return ChannelOpenAPI, err
		}
		if fails >= threshold {
			r.enterDegraded("openapi consecutive unavailability reached threshold")
			if waitErr := r.waitRiskQuota(ctx); waitErr != nil {
				return ChannelCookie, waitErr
			}
			return r.execDegradedCookie(fn)
		}
		return ChannelOpenAPI, err
	}

	if IsAuthExpired(err) {
		if allowFallback && r.cookie != nil {
			r.enterDegraded("openapi auth expired; degraded to cookie fallback")
			if waitErr := r.waitRiskQuota(ctx); waitErr != nil {
				return ChannelCookie, waitErr
			}
			return r.execDegradedCookie(fn)
		}
		r.transitionTo(StatusAuthExpired, ChannelOpenAPI, "openapi auth expired without fallback")
		return ChannelOpenAPI, err
	}

	return ChannelOpenAPI, err
}

func (r *Router) waitRiskQuota(ctx context.Context) error {
	if r.riskGuard == nil {
		return nil
	}
	if err := r.riskGuard.WaitRequest(ctx, r.accountID); err != nil {
		if errors.Is(err, risk.ErrCircuitOpen) {
			r.transitionTo(StatusRiskPaused, r.ActiveChannel(), err.Error())
		}
		return err
	}
	return nil
}

func (r *Router) handleRiskIfNeeded(err error) bool {
	if !IsRiskTrigger(err) {
		return false
	}
	trigger := risk.TriggerRateLimit
	if IsCaptchaRequired(err) {
		trigger = risk.TriggerCaptcha
	}
	if r.riskGuard != nil {
		r.riskGuard.TriggerCircuit(r.accountID, trigger, err.Error())
	}
	r.transitionTo(StatusRiskPaused, r.ActiveChannel(), err.Error())
	return true
}

func (r *Router) enterDegraded(reason string) {
	r.mu.Lock()
	prev := r.status
	r.degraded = true
	r.lastProbeAt = r.now()
	r.activeChannel = ChannelCookie
	r.status = StatusDegradedCookie
	tr := r.makeTransitionLocked(prev, r.status, ChannelCookie, reason)
	r.mu.Unlock()

	r.emitTransition(tr)
}

func (r *Router) recordSuccess(ch ChannelType, nextStatus AccountStatus) {
	if r.riskGuard != nil {
		r.riskGuard.RecordSuccess(r.accountID)
		// 并发晚到响应不得覆写仍在熔断窗口内的 risk_paused 状态。
		if r.riskGuard.State(r.accountID).Paused {
			r.transitionTo(StatusRiskPaused, ch, "preserving risk_paused during active circuit window")
			return
		}
	}
	r.mu.Lock()
	if (ch == ChannelOpenAPI && r.mode == RoutingCookieOnly) || (ch == ChannelCookie && r.mode == RoutingOpenAPIOnly) {
		r.lastChannel = ch
		r.mu.Unlock()
		return
	}
	prev := r.status
	if ch == ChannelOpenAPI {
		r.consecOpenAPIFail = 0
		r.degraded = false
	}
	r.activeChannel = ch
	r.lastChannel = ch
	r.status = nextStatus
	tr := r.makeTransitionLocked(prev, r.status, ch, "request succeeded")
	r.mu.Unlock()

	r.emitTransition(tr)
}

func (r *Router) transitionTo(next AccountStatus, ch ChannelType, reason string) {
	r.mu.Lock()
	prev := r.status
	r.status = next
	if ch != "" {
		r.lastChannel = ch
	}
	tr := r.makeTransitionLocked(prev, next, ch, reason)
	r.mu.Unlock()

	r.emitTransition(tr)
}

func (r *Router) makeTransitionLocked(from, to AccountStatus, ch ChannelType, reason string) *StatusTransition {
	if from == to {
		return nil
	}
	return &StatusTransition{
		AccountID:  r.accountID,
		From:       from,
		To:         to,
		Channel:    ch,
		Reason:     reason,
		OccurredAt: r.now(),
	}
}

func (r *Router) emitTransition(tr *StatusTransition) {
	if tr == nil {
		return
	}
	if r.onStatusChange != nil {
		r.onStatusChange(*tr)
	}
	if r.eventBus != nil {
		r.eventBus.Publish(events.Event{
			Type:      EventRouterStatusChanged,
			Timestamp: tr.OccurredAt,
			Payload:   *tr,
		})
	}
}
