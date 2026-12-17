package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
)

func TestEndToEnd_OpenAPIConcurrent401RefreshAndCookieFallback(t *testing.T) {
	database, _, _, store := setupTestEnv(t)
	insertTestAccount(t, database, "acc-e2e", "E2E", string(provider.StatusActiveOpenAPI))

	var refreshHTTPCalls atomic.Int32
	var openAPIDown atomic.Bool

	oaMux := http.NewServeMux()
	oaMux.HandleFunc("/open/refreshToken", func(w http.ResponseWriter, r *http.Request) {
		refreshHTTPCalls.Add(1)
		time.Sleep(20 * time.Millisecond)
		_ = r.ParseForm()
		if r.Form.Get("refresh_token") != "rt-initial" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"access_token":"at-refreshed","refresh_token":"rt-v2","expires_in":7200}}`))
	})
	oaMux.HandleFunc("/open/user/info", func(w http.ResponseWriter, r *http.Request) {
		if openAPIDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at-refreshed" {
			_, _ = w.Write([]byte(`{"state":false,"code":40140125,"message":"expired"}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"user_id":888,"user_name":"oa-user","rt_space_info":{"all_total":{"size":1000},"all_use":{"size":200}}}}`))
	})
	oaSrv := httptest.NewServer(oaMux)
	defer oaSrv.Close()

	ckMux := http.NewServeMux()
	ckMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"data":{"user_id":888,"user_name":"ck-user"}}`))
	})
	ckMux.HandleFunc("/files/index_info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"data":{"space_info":{"all_total":{"size":1000},"all_use":{"size":200}}}}`))
	})
	ckSrv := httptest.NewServer(ckMux)
	defer ckSrv.Close()

	authClient := openapi.NewClient(openapi.Config{PassportBaseURL: oaSrv.URL})
	tm := NewTokenManager(TokenManagerConfig{
		Store:     store,
		Refresher: authClient,
	})
	if _, err := tm.SaveInitialTokens(context.Background(), "acc-e2e", "10028888", &openapi.TokenResult{
		AccessToken:  "at-stale-still-unexpired-locally",
		RefreshToken: "rt-initial",
		ExpiresIn:    7200,
	}); err != nil {
		t.Fatalf("SaveInitialTokens: %v", err)
	}

	cm := NewCookieManager(CookieManagerConfig{Store: store})
	if _, err := cm.ImportCookie(context.Background(), "acc-e2e", "UID=888_A1_1; CID=cid-e2e; SEID=seid-e2e", ChannelAlipayMini); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	oaProvider := openapi.NewClient(openapi.Config{
		APIBaseURL:      oaSrv.URL,
		PassportBaseURL: oaSrv.URL,
		TokenSource:     tm.AccountTokenSource("acc-e2e"),
	})
	ckProvider := cookie.NewClient(cookie.Config{
		MyBaseURL:     ckSrv.URL,
		WebAPIBaseURL: ckSrv.URL,
		CookieSource:  cm.AccountCookieSource("acc-e2e"),
	})

	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100})
	router := provider.NewRouter(provider.RouterConfig{
		AccountID:            "acc-e2e",
		RoutingMode:          provider.RoutingOpenAPIPreferred,
		AllowCookieFallback:  true,
		OpenAPI:              oaProvider,
		Cookie:               ckProvider,
		RiskGuard:            guard,
		UnavailableThreshold: 1,
	})

	// 25 个并发业务请求同时遇到上游 40140125：经 TokenManager 串行锁控后严格只发起 1 次 /open/refreshToken。
	const workers = 25
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			info, err := router.UserInfo(context.Background())
			if err == nil && info.ChannelUsed != provider.ChannelOpenAPI {
				t.Errorf("worker %d expected openapi channel, got %s", idx, info.ChannelUsed)
			}
			errs[idx] = err
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	if got := refreshHTTPCalls.Load(); got != 1 {
		t.Fatalf("expected strictly 1 HTTP /open/refreshToken call, got %d", got)
	}

	// OpenAPI 暂停服务（503）后自动显式降级至独立端 Cookie 通道完成请求。
	openAPIDown.Store(true)
	info, err := router.UserInfo(context.Background())
	if err != nil {
		t.Fatalf("expected degraded cookie fallback to succeed, got %v", err)
	}
	if info.ChannelUsed != provider.ChannelCookie || router.AccountStatus() != provider.StatusDegradedCookie {
		t.Fatalf("expected cookie degraded result, got info=%+v status=%s", info, router.AccountStatus())
	}
}
