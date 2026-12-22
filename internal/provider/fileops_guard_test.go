package provider_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
)

// 在凭据返回前确定性地插入一次同账号事件，无需依赖时间或外网。
type credentialWindow struct {
	reviewSource
	channel provider.ChannelType
	during  func()
}

func (s *credentialWindow) GetAccessToken(ctx context.Context) (string, int64, error) {
	if s.channel == provider.ChannelOpenAPI {
		s.during()
	}
	return s.reviewSource.GetAccessToken(ctx)
}

func (s *credentialWindow) GetCookie(ctx context.Context) (cookie.CookieSet, error) {
	if s.channel == provider.ChannelCookie {
		s.during()
	}
	return s.reviewSource.GetCookie(ctx)
}

func TestFileOpsGuardBeforeFirstWrite(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		for _, mode := range []string{"正常", "另一端收到429", "原路由失效"} {
			t.Run(string(ch)+"/"+mode, func(t *testing.T) {
				var writes atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					writes.Add(1)
					fmt.Fprint(w, `{"state":true}`)
				}))
				t.Cleanup(srv.Close)
				g := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 10})
				src := &credentialWindow{channel: ch}
				router := provider.NewRouter(provider.RouterConfig{
					AccountID: "demo", RiskGuard: g, RoutingMode: provider.RoutingOpenAPIPreferred, AllowCookieFallback: true,
					OpenAPI: openapi.NewClient(openapi.Config{APIBaseURL: srv.URL, TokenSource: src}),
					Cookie:  cookie.NewClient(cookie.Config{WebAPIBaseURL: srv.URL, CookieSource: src}),
				})
				p, err := router.PinnedChannel(ch)
				if err != nil {
					t.Fatal(err)
				}
				var want error
				wantWrites := int32(1)
				src.during = func() {
					switch mode {
					case "原路由失效":
						router.InvalidatePinnedChannels()
						want, wantWrites = provider.ErrChannelNotConfigured, 0
					case "另一端收到429":
						other := provider.ChannelCookie
						if ch == provider.ChannelCookie {
							other = provider.ChannelOpenAPI
						}
						q, err := router.PinnedChannel(other)
						if err != nil {
							t.Fatal(err)
						}
						_, err = q.ListRecycleBin(t.Context(), 0, 1)
						if !provider.IsRateLimited(err) || !g.State("demo").Paused {
							t.Fatalf("未成功触发熔断 %v", err)
						}
						want, wantWrites = risk.ErrCircuitOpen, 0
					}
				}
				_, err = p.Rename(t.Context(), "7", "demo.mkv")
				if !errors.Is(err, want) || writes.Load() != wantWrites {
					t.Errorf("实际写入请求=%d，预期=%d，实际错误=%v，预期=%v，熔断=%v", writes.Load(), wantWrites, err, want, g.State("demo").Paused)
				}
			})
		}
	}
}

func TestFileOpsGuardDetailStatus(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		t.Run(string(ch), func(t *testing.T) {
			body := `{"state":true,"data":{"state":false,"errno":911,"file_id":7,"file_category":1,"parent_id":12,"file_name":"demo.mkv","file_size":24,"paths":[{"cid":0},{"cid":12}]}}`
			_, p, g := reviewChannel(t, ch, reviewBody(body), reviewSource{})
			info, err := p.GetFileInfo(t.Context(), "7")
			if info != nil || !provider.IsCaptchaRequired(err) || !g.State("demo").Paused {
				t.Errorf("详情内层失败仍返回详情=%+v，错误=%v，熔断=%t", info, err, g.State("demo").Paused)
			}
		})
	}
}

func TestFileOpsGuardRecycleWarning(t *testing.T) {
	for _, body := range []string{
		`{"state":true,"data":{"warn_code":1,"7":{"state":true}}}`,
		`{"state":true,"warn":0,"warn_code":1}`,
	} {
		_, p, _ := reviewChannel(t, provider.ChannelCookie, reviewBody(body), reviewSource{})
		v, err := p.Recycle(t.Context(), "7", "12")
		if v != nil || !errors.Is(err, provider.ErrRecycleWarning) {
			t.Errorf("回收警告丢失，响应=%s，结果=%+v，错误=%v", body, v, err)
		}
	}
}

func TestFileOpsGuardUnknownLock(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		t.Run(string(ch), func(t *testing.T) {
			body := `{"state":true,"rb_pass":"unknown","data":{"rb_pass":0,"count":0,"list":[]}}`
			_, p, _ := reviewChannel(t, ch, reviewBody(body), reviewSource{})
			bin, err := p.ListRecycleBin(t.Context(), 0, 1)
			if err == nil && bin != nil && !bin.PasswordLocked {
				t.Errorf("外层锁状态非法却报告未锁定 %+v", bin)
			}
		})
	}
}
