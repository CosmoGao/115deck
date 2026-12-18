package provider

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/risk"
)

type mockCloudProvider struct {
	channel ChannelType
	mu      sync.Mutex
	calls   atomic.Int32
	err     error
}

func (m *mockCloudProvider) setErr(err error) {
	m.mu.Lock()
	m.err = err
	m.mu.Unlock()
}

func (m *mockCloudProvider) nextErr() error {
	m.calls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.err
}

func (m *mockCloudProvider) UserInfo(_ context.Context) (*UserInfo, error) {
	if err := m.nextErr(); err != nil {
		return nil, err
	}
	return &UserInfo{UserID: "u-1", SpaceTotal: 1000, SpaceUsed: 100, ChannelUsed: m.channel}, nil
}

func (m *mockCloudProvider) ListDir(_ context.Context, cid string, offset, limit int64) (*DirListing, error) {
	if err := m.nextErr(); err != nil {
		return nil, err
	}
	return &DirListing{CID: cid, Offset: offset, Limit: limit, ChannelUsed: m.channel}, nil
}

func (m *mockCloudProvider) Mkdir(_ context.Context, _, name string) (*MkdirResult, error) {
	if err := m.nextErr(); err != nil {
		return nil, err
	}
	return &MkdirResult{CID: "99", Name: name, ChannelUsed: m.channel}, nil
}

func (m *mockCloudProvider) UploadInit(_ context.Context, _ UploadInitRequest) (*UploadInitResult, error) {
	if err := m.nextErr(); err != nil {
		return nil, err
	}
	return &UploadInitResult{Status: StatusRapidHit, FileID: "f-1", ChannelUsed: m.channel}, nil
}

func (m *mockCloudProvider) UploadResumeToken(_ context.Context, _ ResumeTokenRequest) (*ResumeTokenResult, error) {
	if err := m.nextErr(); err != nil {
		return nil, err
	}
	return &ResumeTokenResult{OSS: OSSUploadParams{Bucket: "bkt"}, ChannelUsed: m.channel}, nil
}

func (m *mockCloudProvider) Capabilities() Capabilities {
	return Capabilities{
		Channel:    m.channel,
		UserInfo:   true,
		ListDir:    true,
		Mkdir:      true,
		UploadInit: true,
		ExportDir:  m.channel == ChannelCookie,
	}
}

func TestRouter_StrictModesAndDisabledFallbackNeverCrossesChannel(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockCloudProvider{channel: ChannelCookie}

	// 1. openapi_only：即使 allow_cookie_fallback=true 且 OpenAPI 连续不可用也绝不切到 Cookie。
	oa.setErr(ErrOpenAPIUnavailable)
	rOnly := NewRouter(RouterConfig{
		AccountID:            "acc-1",
		RoutingMode:          RoutingOpenAPIOnly,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		UnavailableThreshold: 1,
	})
	if _, err := rOnly.UserInfo(context.Background()); !errors.Is(err, ErrOpenAPIUnavailable) {
		t.Fatalf("expected ErrOpenAPIUnavailable, got %v", err)
	}
	if ck.calls.Load() != 0 {
		t.Fatalf("openapi_only must never call cookie provider, got %d calls", ck.calls.Load())
	}

	// 2. cookie_only：绝不调用 OpenAPI。
	oa.calls.Store(0)
	rCookie := NewRouter(RouterConfig{
		AccountID:   "acc-2",
		RoutingMode: RoutingCookieOnly,
		OpenAPI:     oa,
		Cookie:      ck,
	})
	info, err := rCookie.UserInfo(context.Background())
	if err != nil || info.ChannelUsed != ChannelCookie {
		t.Fatalf("cookie_only failed: %+v err=%v", info, err)
	}
	if oa.calls.Load() != 0 || rCookie.AccountStatus() != StatusActiveCookie {
		t.Fatalf("cookie_only unexpected state: oaCalls=%d status=%s", oa.calls.Load(), rCookie.AccountStatus())
	}

	// 3. openapi_preferred 且 allow_cookie_fallback=false：OpenAPI 连续不可用时绝不越权切换至 Cookie。
	ck.calls.Store(0)
	oa.setErr(ErrOpenAPIUnavailable)
	rNoFallback := NewRouter(RouterConfig{
		AccountID:            "acc-3",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  false,
		OpenAPI:              oa,
		Cookie:               ck,
		UnavailableThreshold: 2,
	})
	for i := 0; i < 4; i++ {
		if _, err := rNoFallback.ListDir(context.Background(), "0", 0, 50); !errors.Is(err, ErrOpenAPIUnavailable) {
			t.Fatalf("attempt %d: expected ErrOpenAPIUnavailable, got %v", i, err)
		}
	}
	if ck.calls.Load() != 0 {
		t.Fatalf("allow_cookie_fallback=false must never call cookie, got %d calls", ck.calls.Load())
	}
	if rNoFallback.AccountStatus() != StatusActiveOpenAPI {
		t.Fatalf("expected status to remain active_openapi when fallback disabled, got %s", rNoFallback.AccountStatus())
	}
}

func TestRouter_OpenAPIPreferredFallbackAndPeriodicRecovery(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockCloudProvider{channel: ChannelCookie}
	bus := events.NewMemoryBus()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var transitions []StatusTransition

	router := NewRouter(RouterConfig{
		AccountID:            "acc-dual",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		EventBus:             bus,
		UnavailableThreshold: 2,
		RecoveryProbeEvery:   5 * time.Minute,
		Clock:                func() time.Time { return now },
		OnStatusChange: func(tr StatusTransition) {
			transitions = append(transitions, tr)
		},
	})

	// 正常请求走 OpenAPI。
	res, err := router.UploadInit(context.Background(), UploadInitRequest{FileName: "a.bin"})
	if err != nil || res.ChannelUsed != ChannelOpenAPI || router.AccountStatus() != StatusActiveOpenAPI {
		t.Fatalf("expected openapi success, got res=%+v err=%v status=%s", res, err, router.AccountStatus())
	}

	// OpenAPI 连续不可用：第 1 次失败未达阈值（2），不降级；第 2 次达到阈值显式降级至 Cookie 并完成请求。
	oa.setErr(ErrOpenAPIUnavailable)
	if _, err := router.Mkdir(context.Background(), "0", "dir1"); !errors.Is(err, ErrOpenAPIUnavailable) {
		t.Fatalf("1st failure expected ErrOpenAPIUnavailable, got %v", err)
	}
	if router.AccountStatus() != StatusActiveOpenAPI || ck.calls.Load() != 0 {
		t.Fatalf("should not degrade before threshold")
	}

	dirRes, err := router.Mkdir(context.Background(), "0", "dir1")
	if err != nil {
		t.Fatalf("2nd failure should degrade to cookie and succeed, got %v", err)
	}
	if dirRes.ChannelUsed != ChannelCookie || router.AccountStatus() != StatusDegradedCookie || router.ActiveChannel() != ChannelCookie {
		t.Fatalf("expected degraded_cookie state, got res=%+v state=%+v", dirRes, router.State())
	}

	// 降级后未到探测周期，直接走 Cookie（不再消耗 OpenAPI 请求）。
	oaCallsBefore := oa.calls.Load()
	now = now.Add(2 * time.Minute)
	listRes, err := router.ListDir(context.Background(), "0", 0, 20)
	if err != nil || listRes.ChannelUsed != ChannelCookie || oa.calls.Load() != oaCallsBefore {
		t.Fatalf("expected direct cookie execution before probe interval")
	}

	// 推进超过探测周期且 OpenAPI 恢复正常：自动探测恢复并切回 active_openapi。
	oa.setErr(nil)
	now = now.Add(4 * time.Minute)
	resRecovered, err := router.UploadResumeToken(context.Background(), ResumeTokenRequest{PickCode: "pc"})
	if err != nil || resRecovered.ChannelUsed != ChannelOpenAPI || router.AccountStatus() != StatusActiveOpenAPI {
		t.Fatalf("expected recovery back to openapi, got res=%+v err=%v state=%+v", resRecovered, err, router.State())
	}
	if len(transitions) < 2 || transitions[0].To != StatusDegradedCookie || transitions[1].To != StatusActiveOpenAPI {
		t.Fatalf("unexpected status transitions: %+v", transitions)
	}
}

func TestRouter_RiskCircuitBreakerDoesNotFallbackAndCanResume(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockCloudProvider{channel: ChannelCookie}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		Clock:             func() time.Time { return now },
	})

	router := NewRouter(RouterConfig{
		AccountID:            "acc-risk",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		RiskGuard:            guard,
		UnavailableThreshold: 1,
		Clock:                func() time.Time { return now },
	})

	// 遭遇 429 限流时严禁切 Cookie，立即触发全局熔断并转入 risk_paused。
	oa.setErr(ErrRateLimited)
	if _, err := router.UserInfo(context.Background()); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if ck.calls.Load() != 0 {
		t.Fatalf("rate limit must NOT fall back to cookie")
	}
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected status risk_paused, got %s", router.AccountStatus())
	}

	// 熔断窗口内再次请求直接被风险守卫拦截（不再打上游）。
	oaBefore := oa.calls.Load()
	if _, err := router.UserInfo(context.Background()); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatalf("expected risk.ErrCircuitOpen during pause, got %v", err)
	}
	if oa.calls.Load() != oaBefore {
		t.Fatalf("blocked request must not hit upstream")
	}

	// 人工解除熔断后立即恢复可用。
	oa.setErr(nil)
	router.ResumeFromRisk()
	if router.AccountStatus() != StatusActiveOpenAPI {
		t.Fatalf("expected active_openapi after ResumeFromRisk, got %s", router.AccountStatus())
	}
	if info, err := router.UserInfo(context.Background()); err != nil || info.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("expected successful call after manual resume, got %+v err=%v", info, err)
	}
}

func TestRouter_RecoveryProbeRiskTriggerAndCancelStopCookie(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockCloudProvider{channel: ChannelCookie}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		Clock:             func() time.Time { return now },
	})

	router := NewRouter(RouterConfig{
		AccountID:            "acc-probe-risk",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		RiskGuard:            guard,
		UnavailableThreshold: 1,
		RecoveryProbeEvery:   5 * time.Minute,
		Clock:                func() time.Time { return now },
	})

	// 1. OpenAPI 不可用 -> 降级至 Cookie。
	oa.setErr(ErrOpenAPIUnavailable)
	if res, err := router.ListDir(context.Background(), "0", 0, 10); err != nil || res.ChannelUsed != ChannelCookie {
		t.Fatalf("expected degraded cookie, got res=%+v err=%v", res, err)
	}

	// 2. 推进到达探测周期，探测遇到 ErrRateLimited：必须立即中止、严禁再打 Cookie 且保持 risk_paused。
	now = now.Add(6 * time.Minute)
	oa.setErr(ErrRateLimited)
	ckBefore := ck.calls.Load()
	if _, err := router.ListDir(context.Background(), "0", 0, 10); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited from recovery probe, got %v", err)
	}
	if ck.calls.Load() != ckBefore {
		t.Fatalf("cookie provider must NOT be called after recovery probe hit rate limit, extra calls=%d", ck.calls.Load()-ckBefore)
	}
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected status risk_paused, got %s", router.AccountStatus())
	}

	// 3. 解除熔断后再测试探测期间调用方 ctx 取消：同样不得继续调用 Cookie。
	router.ResumeFromRisk()
	now = now.Add(6 * time.Minute)
	cancelCtx, cancel := context.WithCancel(context.Background())
	oa.setErr(context.Canceled)
	cancel()
	ckBefore = ck.calls.Load()
	if _, err := router.ListDir(cancelCtx, "0", 0, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if ck.calls.Load() != ckBefore {
		t.Fatalf("cookie provider must NOT be called when ctx cancelled")
	}
}

type slowProbeProvider struct {
	mockCloudProvider
	probeDelay time.Duration
	probeCalls atomic.Int32
}

func (s *slowProbeProvider) UserInfo(ctx context.Context) (*UserInfo, error) {
	s.probeCalls.Add(1)
	if s.probeDelay > 0 {
		time.Sleep(s.probeDelay)
	}
	return s.mockCloudProvider.UserInfo(ctx)
}

func TestRouter_RecoveryProbeNoConcurrentStormAndGuardsPolicyAndRisk(t *testing.T) {
	oa := &slowProbeProvider{
		mockCloudProvider: mockCloudProvider{channel: ChannelOpenAPI},
		probeDelay:        25 * time.Millisecond,
	}
	ck := &mockCloudProvider{channel: ChannelCookie}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		Clock:             clock,
	})

	router := NewRouter(RouterConfig{
		AccountID:            "acc-storm",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		RiskGuard:            guard,
		UnavailableThreshold: 1,
		RecoveryProbeEvery:   5 * time.Minute,
		Clock:                clock,
	})

	// 进入 degraded_cookie。
	oa.setErr(ErrOpenAPIUnavailable)
	if _, err := router.ListDir(context.Background(), "0", 0, 10); err != nil {
		t.Fatalf("initial fallback failed: %v", err)
	}

	// 20 个并发请求同时到达探测窗口，仅应触发 1 次恢复探测。
	advance(6 * time.Minute)
	const workers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _ = router.ListDir(context.Background(), "0", 0, 10)
		}()
	}
	close(start)
	wg.Wait()

	if got := oa.probeCalls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 recovery probe under concurrent traffic, got %d", got)
	}

	// 验证策略切换为 cookie_only 后，显式调用 ProbeOpenAPIRecovery 成功也不会覆盖 active_cookie。
	oa.setErr(nil)
	router.UpdatePolicy(RoutingCookieOnly, false)
	if recovered, err := router.ProbeOpenAPIRecovery(context.Background()); err != nil || recovered {
		t.Fatalf("expected recovered=false in cookie_only mode, got recovered=%v err=%v", recovered, err)
	}
	if router.AccountStatus() != StatusActiveCookie {
		t.Fatalf("expected status to stay active_cookie, got %s", router.AccountStatus())
	}

	// 验证处于 riskGuard 熔断期内时，并发晚到 recordSuccess 不得覆盖 risk_paused。
	router.UpdatePolicy(RoutingOpenAPIPreferred, true)
	guard.TriggerCircuit("acc-storm", risk.TriggerRateLimit, "429")
	router.recordSuccess(ChannelOpenAPI, StatusActiveOpenAPI)
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected recordSuccess during active circuit window to preserve risk_paused, got %s", router.AccountStatus())
	}
}

type mockExportDirProvider struct {
	mockCloudProvider
	exportCalls atomic.Int32
	pollCalls   atomic.Int32
	exportErr   error
	pollErr     error
	muExport    sync.Mutex
}

func (m *mockExportDirProvider) setExportErr(err error) {
	m.muExport.Lock()
	m.exportErr = err
	m.muExport.Unlock()
}

func (m *mockExportDirProvider) setPollErr(err error) {
	m.muExport.Lock()
	m.pollErr = err
	m.muExport.Unlock()
}

func (m *mockExportDirProvider) StartExportDir(_ context.Context, _ ExportDirRequest) (*ExportDirTask, error) {
	m.exportCalls.Add(1)
	m.muExport.Lock()
	err := m.exportErr
	m.muExport.Unlock()
	if err != nil {
		return nil, err
	}
	return &ExportDirTask{ExportID: "exp-1", ChannelUsed: m.channel}, nil
}

func (m *mockExportDirProvider) PollExportDir(_ context.Context, exportID string) (*ExportDirStatus, error) {
	m.pollCalls.Add(1)
	m.muExport.Lock()
	err := m.pollErr
	m.muExport.Unlock()
	if err != nil {
		return nil, err
	}
	return &ExportDirStatus{
		ExportID:    exportID,
		Completed:   true,
		FileID:      "f-exp",
		FileName:    "tree.txt",
		PickCode:    "pc-exp",
		ChannelUsed: m.channel,
	}, nil
}

func TestRouter_ExportDirCapabilitiesMatrix(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockExportDirProvider{mockCloudProvider: mockCloudProvider{channel: ChannelCookie}}

	cases := []struct {
		name          string
		mode          RoutingMode
		allowFallback bool
		openAPI       CloudProvider
		cookie        CloudProvider
		wantChannel   ChannelType
		wantExportDir bool
	}{
		{"openapi_only_with_cookie_and_fallback_true", RoutingOpenAPIOnly, true, oa, ck, ChannelOpenAPI, false},
		{"openapi_only_without_openapi_never_leaks_cookie", RoutingOpenAPIOnly, true, nil, ck, "", false},
		{"cookie_only_with_cookie", RoutingCookieOnly, false, oa, ck, ChannelCookie, true},
		{"cookie_only_without_cookie", RoutingCookieOnly, true, oa, nil, "", false},
		{"openapi_preferred_fallback_enabled_with_cookie", RoutingOpenAPIPreferred, true, oa, ck, ChannelOpenAPI, true},
		{"openapi_preferred_fallback_disabled_with_cookie", RoutingOpenAPIPreferred, false, oa, ck, ChannelOpenAPI, false},
		{"openapi_preferred_fallback_enabled_without_cookie", RoutingOpenAPIPreferred, true, oa, nil, ChannelOpenAPI, false},
		{"openapi_preferred_only_cookie_fallback_enabled", RoutingOpenAPIPreferred, true, nil, ck, ChannelCookie, true},
		{"openapi_preferred_only_cookie_fallback_disabled", RoutingOpenAPIPreferred, false, nil, ck, "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter(RouterConfig{
				AccountID:           "acc-cap",
				RoutingMode:         tc.mode,
				AllowCookieFallback: tc.allowFallback,
				OpenAPI:             tc.openAPI,
				Cookie:              tc.cookie,
			})
			caps := r.Capabilities()
			if caps.Channel != tc.wantChannel || caps.ExportDir != tc.wantExportDir {
				t.Fatalf("Capabilities()=%+v, want channel=%q export_dir=%v", caps, tc.wantChannel, tc.wantExportDir)
			}
		})
	}

	// 动态切换策略时 Capabilities().ExportDir 实时更新。
	r := NewRouter(RouterConfig{
		AccountID:           "acc-dyn",
		RoutingMode:         RoutingOpenAPIPreferred,
		AllowCookieFallback: false,
		OpenAPI:             oa,
		Cookie:              ck,
	})
	if r.Capabilities().ExportDir {
		t.Fatalf("expected ExportDir=false initially")
	}
	r.UpdatePolicy(RoutingOpenAPIPreferred, true)
	if !r.Capabilities().ExportDir || r.Capabilities().Channel != ChannelOpenAPI {
		t.Fatalf("expected ExportDir=true on openapi channel after enabling fallback, got %+v", r.Capabilities())
	}
	r.UpdatePolicy(RoutingOpenAPIOnly, true)
	if r.Capabilities().ExportDir {
		t.Fatalf("expected ExportDir=false in openapi_only mode")
	}
}

func TestRouter_ExportDirRoutingIsolationAndNoPermanentDegrade(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockExportDirProvider{mockCloudProvider: mockCloudProvider{channel: ChannelCookie}}

	// 1. openapi_only：直接返回 ErrUnsupportedCapability 且绝不触碰 Cookie。
	rOnly := NewRouter(RouterConfig{
		AccountID:           "acc-only",
		RoutingMode:         RoutingOpenAPIOnly,
		AllowCookieFallback: true,
		OpenAPI:             oa,
		Cookie:              ck,
	})
	if _, err := rOnly.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"}); !IsUnsupportedCapability(err) {
		t.Fatalf("openapi_only StartExportDir expected ErrUnsupportedCapability, got %v", err)
	}
	if _, err := rOnly.PollExportDir(context.Background(), "exp-1"); !IsUnsupportedCapability(err) {
		t.Fatalf("openapi_only PollExportDir expected ErrUnsupportedCapability, got %v", err)
	}
	if ck.exportCalls.Load() != 0 || ck.pollCalls.Load() != 0 {
		t.Fatalf("openapi_only must never call cookie exporter")
	}

	// 2. openapi_preferred + allow_cookie_fallback=false：返回 ErrFallbackDisabled 且绝不触碰 Cookie。
	rNoFallback := NewRouter(RouterConfig{
		AccountID:           "acc-nofb",
		RoutingMode:         RoutingOpenAPIPreferred,
		AllowCookieFallback: false,
		OpenAPI:             oa,
		Cookie:              ck,
	})
	if _, err := rNoFallback.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"}); !errors.Is(err, ErrFallbackDisabled) {
		t.Fatalf("expected ErrFallbackDisabled when fallback disabled, got %v", err)
	}
	if ck.exportCalls.Load() != 0 {
		t.Fatalf("fallback disabled must not invoke cookie exporter")
	}

	// 3. openapi_preferred + allow_cookie_fallback=true + 无 Cookie：返回 ErrUnsupportedCapability。
	rNoCookie := NewRouter(RouterConfig{
		AccountID:           "acc-nock",
		RoutingMode:         RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
		OpenAPI:             oa,
		Cookie:              nil,
	})
	if _, err := rNoCookie.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"}); !IsUnsupportedCapability(err) {
		t.Fatalf("expected ErrUnsupportedCapability without cookie, got %v", err)
	}

	// 4. openapi_preferred + allow_cookie_fallback=true + Cookie 存在：
	//    仅当次只读能力定向路由至 Cookie，绝不把常规 OpenAPI 状态永久降级为 degraded_cookie！
	var transitions []StatusTransition
	rDual := NewRouter(RouterConfig{
		AccountID:           "acc-dual-exp",
		RoutingMode:         RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
		OpenAPI:             oa,
		Cookie:              ck,
		OnStatusChange: func(tr StatusTransition) {
			transitions = append(transitions, tr)
		},
	})
	task, err := rDual.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"})
	if err != nil || task.ChannelUsed != ChannelCookie || task.ExportID != "exp-1" {
		t.Fatalf("StartExportDir targeted cookie failed: task=%+v err=%v", task, err)
	}
	st, err := rDual.PollExportDir(context.Background(), task.ExportID)
	if err != nil || !st.Completed || st.ChannelUsed != ChannelCookie {
		t.Fatalf("PollExportDir targeted cookie failed: st=%+v err=%v", st, err)
	}
	if rDual.AccountStatus() != StatusActiveOpenAPI || rDual.ActiveChannel() != ChannelOpenAPI || rDual.State().Degraded {
		t.Fatalf("targeted export_dir must NOT permanently degrade openapi router, state=%+v", rDual.State())
	}
	if len(transitions) != 0 {
		t.Fatalf("targeted export_dir should not emit degraded transition, got %+v", transitions)
	}
	// 后续常规 ListDir 仍走 OpenAPI 通道。
	list, err := rDual.ListDir(context.Background(), "0", 0, 100)
	if err != nil || list.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("subsequent ListDir expected OpenAPI channel, got list=%+v err=%v", list, err)
	}

	// 5. cookie_only 直接走 Cookie。
	rCookie := NewRouter(RouterConfig{
		AccountID:   "acc-ck-only",
		RoutingMode: RoutingCookieOnly,
		Cookie:      ck,
	})
	if task, err := rCookie.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"}); err != nil || task.ChannelUsed != ChannelCookie {
		t.Fatalf("cookie_only StartExportDir failed: task=%+v err=%v", task, err)
	}
}

func TestRouter_ExportDirEnforcesRiskQuotaAndCircuitBreaker(t *testing.T) {
	oa := &mockCloudProvider{channel: ChannelOpenAPI}
	ck := &mockExportDirProvider{mockCloudProvider: mockCloudProvider{channel: ChannelCookie}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		Clock:             func() time.Time { return now },
	})

	router := NewRouter(RouterConfig{
		AccountID:           "acc-exp-risk",
		RoutingMode:         RoutingOpenAPIPreferred,
		AllowCookieFallback: true,
		OpenAPI:             oa,
		Cookie:              ck,
		RiskGuard:           guard,
		Clock:               func() time.Time { return now },
	})

	// 1. StartExportDir 遭遇 429 立即触发全局单账号风控熔断。
	ck.setExportErr(ErrRateLimited)
	if _, err := router.StartExportDir(context.Background(), ExportDirRequest{RootCID: "0"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected StatusRiskPaused after export_dir 429, got %s", router.AccountStatus())
	}

	// 2. 熔断期间再次调用 PollExportDir 与常规 ListDir 均直接返回 risk.ErrCircuitOpen，不打上游。
	pollBefore := ck.pollCalls.Load()
	if _, err := router.PollExportDir(context.Background(), "exp-1"); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatalf("expected risk.ErrCircuitOpen during pause, got %v", err)
	}
	if ck.pollCalls.Load() != pollBefore {
		t.Fatalf("PollExportDir must not hit upstream while circuit is open")
	}

	// 3. 人工解除后，PollExportDir 遇验证码同样触发熔断。
	ck.setExportErr(nil)
	ck.setPollErr(ErrCaptchaRequired)
	router.ResumeFromRisk()
	if _, err := router.PollExportDir(context.Background(), "exp-1"); !errors.Is(err, ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired, got %v", err)
	}
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected StatusRiskPaused after captcha, got %s", router.AccountStatus())
	}
}

type mockDownloadOfflineProvider struct {
	mockCloudProvider
	supportDownload bool
	supportOffline  bool

	dlCalls    atomic.Int32
	addCalls   atomic.Int32
	listCalls  atomic.Int32
	quotaCalls atomic.Int32

	muCap  sync.Mutex
	capErr error
}

func (m *mockDownloadOfflineProvider) setCapErr(err error) {
	m.muCap.Lock()
	m.capErr = err
	m.muCap.Unlock()
}

func (m *mockDownloadOfflineProvider) nextCapErr() error {
	m.muCap.Lock()
	defer m.muCap.Unlock()
	return m.capErr
}

func (m *mockDownloadOfflineProvider) Capabilities() Capabilities {
	caps := m.mockCloudProvider.Capabilities()
	caps.DownloadURL = m.supportDownload
	caps.OfflineTask = m.supportOffline
	return caps
}

func (m *mockDownloadOfflineProvider) GetDownloadURL(_ context.Context, pickCode string) (*DownloadURLResult, error) {
	m.dlCalls.Add(1)
	if err := m.nextCapErr(); err != nil {
		return nil, err
	}
	return &DownloadURLResult{
		URL:         "https://cdn.example.com/file?t=1789000000",
		PickCode:    pickCode,
		Headers:     map[string]string{"User-Agent": "TestUA"},
		ChannelUsed: m.channel,
	}, nil
}

func (m *mockDownloadOfflineProvider) AddOfflineTasks(_ context.Context, req AddOfflineTasksRequest) (*AddOfflineTasksResult, error) {
	m.addCalls.Add(1)
	if err := m.nextCapErr(); err != nil {
		return nil, err
	}
	items := make([]OfflineTaskSubmitItem, 0, len(req.URLs))
	for _, u := range req.URLs {
		items = append(items, OfflineTaskSubmitItem{URL: u, State: true, InfoHash: "hash-1"})
	}
	return &AddOfflineTasksResult{Items: items, ChannelUsed: m.channel}, nil
}

func (m *mockDownloadOfflineProvider) ListOfflineTasks(_ context.Context, page int) (*OfflineTaskList, error) {
	m.listCalls.Add(1)
	if err := m.nextCapErr(); err != nil {
		return nil, err
	}
	return &OfflineTaskList{
		Page:        page,
		PageCount:   1,
		Total:       1,
		Tasks:       []OfflineTask{{InfoHash: "hash-1", StatusCode: 2, Status: OfflineStatusCompleted, PercentDone: 100}},
		ChannelUsed: m.channel,
	}, nil
}

func (m *mockDownloadOfflineProvider) OfflineQuota(_ context.Context) (*OfflineQuotaInfo, error) {
	m.quotaCalls.Add(1)
	if err := m.nextCapErr(); err != nil {
		return nil, err
	}
	return &OfflineQuotaInfo{Total: 100, Used: 10, Remain: 90, ChannelUsed: m.channel}, nil
}

func TestRouter_DownloadAndOfflineCapabilitiesAndRouting(t *testing.T) {
	oaFull := &mockDownloadOfflineProvider{
		mockCloudProvider: mockCloudProvider{channel: ChannelOpenAPI},
		supportDownload:   true,
		supportOffline:    true,
	}
	ckFull := &mockDownloadOfflineProvider{
		mockCloudProvider: mockCloudProvider{channel: ChannelCookie},
		supportDownload:   true,
		supportOffline:    true,
	}
	oaNoV03 := &mockCloudProvider{channel: ChannelOpenAPI}

	// 1. Capabilities 矩阵：按 routing_mode 与 allow_cookie_fallback 精确聚合 DownloadURL / OfflineTask。
	capCases := []struct {
		name          string
		mode          RoutingMode
		allowFallback bool
		openAPI       CloudProvider
		cookie        CloudProvider
		wantDL        bool
		wantOffline   bool
	}{
		{"openapi_only_full", RoutingOpenAPIOnly, false, oaFull, ckFull, true, true},
		{"openapi_only_without_v03_never_leaks_cookie", RoutingOpenAPIOnly, true, oaNoV03, ckFull, false, false},
		{"cookie_only_full", RoutingCookieOnly, false, oaNoV03, ckFull, true, true},
		{"preferred_oa_full_no_fallback", RoutingOpenAPIPreferred, false, oaFull, ckFull, true, true},
		{"preferred_oa_no_v03_fallback_disabled", RoutingOpenAPIPreferred, false, oaNoV03, ckFull, false, false},
		{"preferred_oa_no_v03_fallback_enabled", RoutingOpenAPIPreferred, true, oaNoV03, ckFull, true, true},
		{"preferred_cookie_only_fallback_enabled", RoutingOpenAPIPreferred, true, nil, ckFull, true, true},
		{"preferred_cookie_only_fallback_disabled", RoutingOpenAPIPreferred, false, nil, ckFull, false, false},
	}
	for _, tc := range capCases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter(RouterConfig{
				AccountID:           "acc-v03-cap",
				RoutingMode:         tc.mode,
				AllowCookieFallback: tc.allowFallback,
				OpenAPI:             tc.openAPI,
				Cookie:              tc.cookie,
			})
			caps := r.Capabilities()
			if caps.DownloadURL != tc.wantDL || caps.OfflineTask != tc.wantOffline {
				t.Fatalf("Capabilities()=%+v, want download_url=%v offline_task=%v", caps, tc.wantDL, tc.wantOffline)
			}
		})
	}

	// 2. openapi_preferred 正常走 OpenAPI；OpenAPI 连续不可用且开启 fallback 时显式降级至 Cookie。
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	rDual := NewRouter(RouterConfig{
		AccountID:            "acc-v03-dual",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oaFull,
		Cookie:               ckFull,
		UnavailableThreshold: 1,
		RecoveryProbeEvery:   5 * time.Minute,
		Clock:                func() time.Time { return now },
	})

	dlRes, err := rDual.GetDownloadURL(context.Background(), "pc-1")
	if err != nil || dlRes.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("expected OpenAPI download URL, got res=%+v err=%v", dlRes, err)
	}
	addRes, err := rDual.AddOfflineTasks(context.Background(), AddOfflineTasksRequest{URLs: []string{"magnet:?xt=urn:btih:abc"}})
	if err != nil || addRes.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("expected OpenAPI AddOfflineTasks, got res=%+v err=%v", addRes, err)
	}
	listRes, err := rDual.ListOfflineTasks(context.Background(), 1)
	if err != nil || listRes.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("expected OpenAPI ListOfflineTasks, got res=%+v err=%v", listRes, err)
	}
	quotaRes, err := rDual.OfflineQuota(context.Background())
	if err != nil || quotaRes.ChannelUsed != ChannelOpenAPI {
		t.Fatalf("expected OpenAPI OfflineQuota, got res=%+v err=%v", quotaRes, err)
	}

	// OpenAPI 不可用 -> 自动降级至 Cookie 并完成调用。
	oaFull.setCapErr(ErrOpenAPIUnavailable)
	dlFallback, err := rDual.GetDownloadURL(context.Background(), "pc-2")
	if err != nil || dlFallback.ChannelUsed != ChannelCookie || rDual.AccountStatus() != StatusDegradedCookie {
		t.Fatalf("expected degraded cookie fallback, got res=%+v err=%v status=%s", dlFallback, err, rDual.AccountStatus())
	}

	// 3. openapi_only 遇不支持能力返回 ErrUnsupportedCapability 且绝不触碰 Cookie。
	ckCallsBefore := ckFull.dlCalls.Load()
	rUnsupported := NewRouter(RouterConfig{
		AccountID:           "acc-unsup",
		RoutingMode:         RoutingOpenAPIOnly,
		AllowCookieFallback: true,
		OpenAPI:             oaNoV03,
		Cookie:              ckFull,
	})
	if _, err := rUnsupported.GetDownloadURL(context.Background(), "pc-x"); !IsUnsupportedCapability(err) {
		t.Fatalf("expected ErrUnsupportedCapability, got %v", err)
	}
	if _, err := rUnsupported.OfflineQuota(context.Background()); !IsUnsupportedCapability(err) {
		t.Fatalf("expected ErrUnsupportedCapability for OfflineQuota, got %v", err)
	}
	if ckFull.dlCalls.Load() != ckCallsBefore {
		t.Fatalf("openapi_only must never call cookie provider")
	}
}

func TestRouter_DownloadAndOfflineEnforceRiskCircuitNeverFallbackOn405Or429(t *testing.T) {
	oa := &mockDownloadOfflineProvider{
		mockCloudProvider: mockCloudProvider{channel: ChannelOpenAPI},
		supportDownload:   true,
		supportOffline:    true,
	}
	ck := &mockDownloadOfflineProvider{
		mockCloudProvider: mockCloudProvider{channel: ChannelCookie},
		supportDownload:   true,
		supportOffline:    true,
	}
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	guard := risk.NewGuard(risk.Config{
		RequestsPerSecond: 1000,
		Burst:             100,
		Clock:             func() time.Time { return now },
	})

	router := NewRouter(RouterConfig{
		AccountID:            "acc-v03-risk",
		RoutingMode:          RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oa,
		Cookie:               ck,
		RiskGuard:            guard,
		UnavailableThreshold: 1,
		Clock:                func() time.Time { return now },
	})

	// 1. GetDownloadURL 遇 429 严禁偷偷切 Cookie，立即熔断。
	oa.setCapErr(ErrRateLimited)
	if _, err := router.GetDownloadURL(context.Background(), "pc-rate"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if ck.dlCalls.Load() != 0 {
		t.Fatalf("GetDownloadURL rate limit must NOT fall back to cookie, got %d calls", ck.dlCalls.Load())
	}
	if router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("expected StatusRiskPaused after GetDownloadURL 429, got %s", router.AccountStatus())
	}

	// 2. 熔断期内离线查询同样被全局风险守卫直接阻断，零上游调用。
	oaListBefore := oa.listCalls.Load()
	if _, err := router.ListOfflineTasks(context.Background(), 1); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatalf("expected risk.ErrCircuitOpen during pause, got %v", err)
	}
	if oa.listCalls.Load() != oaListBefore || ck.listCalls.Load() != 0 {
		t.Fatalf("ListOfflineTasks must not hit upstream while circuit is open")
	}

	// 3. 人工解除熔断后，AddOfflineTasks 遇 911 验证码同样立即全局熔断且不切 Cookie。
	router.ResumeFromRisk()
	oa.setCapErr(ErrCaptchaRequired)
	if _, err := router.AddOfflineTasks(context.Background(), AddOfflineTasksRequest{URLs: []string{"magnet:?xt=urn:btih:abcd"}}); !errors.Is(err, ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired, got %v", err)
	}
	if ck.addCalls.Load() != 0 || router.AccountStatus() != StatusRiskPaused {
		t.Fatalf("AddOfflineTasks captcha must NOT fall back to cookie and must open circuit, ckCalls=%d status=%s", ck.addCalls.Load(), router.AccountStatus())
	}
}
