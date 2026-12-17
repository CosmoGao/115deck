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
