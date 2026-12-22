package provider_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/CosmoGao/115deck/internal/risk"
)

// 只使用本地模拟响应和虚构数据，无需账号或外部网络。
type reviewSource struct{ onRefresh func() }

func (s reviewSource) GetAccessToken(context.Context) (string, int64, error) {
	return "demo", 1, nil
}
func (s reviewSource) RefreshAccessToken(context.Context, int64) (string, int64, error) {
	if s.onRefresh != nil {
		s.onRefresh()
	}
	return "demo", 2, nil
}
func (s reviewSource) GetCookie(context.Context) (cookie.CookieSet, error) {
	return cookie.CookieSet{UID: "demo", CID: "demo", SEID: "demo"}, nil
}

func reviewChannel(t *testing.T, ch provider.ChannelType, handler http.HandlerFunc, src reviewSource) (*provider.Router, *provider.PinnedChannel, *risk.Guard) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	g := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 10})
	r := provider.NewRouter(provider.RouterConfig{
		AccountID: "demo", RiskGuard: g, AllowCookieFallback: true, RoutingMode: provider.RoutingOpenAPIPreferred, UnavailableThreshold: 1,
		OpenAPI: openapi.NewClient(openapi.Config{APIBaseURL: srv.URL, TokenSource: src}),
		Cookie:  cookie.NewClient(cookie.Config{WebAPIBaseURL: srv.URL, CookieSource: src}),
	})
	p, err := r.PinnedChannel(ch)
	if err != nil {
		t.Fatal(err)
	}
	return r, p, g
}

func reviewBody(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, s) }
}

func TestReviewRecycleProbe(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		t.Run(string(ch), func(t *testing.T) {
			body := `{"state":true,"data":{"state":false,"errno":911,"rb_pass":0,"count":0,"list":[]}}`
			_, p, g := reviewChannel(t, ch, reviewBody(body), reviewSource{})
			v, err := p.ListRecycleBin(t.Context(), 0, 1)
			if !provider.IsCaptchaRequired(err) || !g.State("demo").Paused {
				t.Errorf("探测内层失败，应拒绝并熔断，实际列表=%+v 错误=%v 熔断=%t", v, err, g.State("demo").Paused)
			}
		})
	}
}

func TestReviewRevertReceipt(t *testing.T) {
	for _, body := range []string{`{"state":true,"data":{"55":false}}`, `{"state":true,"data":{"55":null}}`} {
		_, p, _ := reviewChannel(t, provider.ChannelOpenAPI, reviewBody(body), reviewSource{})
		if v, err := p.RevertRecycleBin(t.Context(), "55"); err == nil {
			t.Errorf("无有效单项回执却报告还原成功，响应=%s 结果=%+v", body, v)
		}
	}
}

func TestReviewShortRateLimit(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		for _, status := range []int{http.StatusMethodNotAllowed, http.StatusTooManyRequests} {
			t.Run(fmt.Sprintf("%s/%d", ch, status), func(t *testing.T) {
				var calls atomic.Int32
				r, p, g := reviewChannel(t, ch, func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Length", "40")
					w.WriteHeader(status)
					fmt.Fprint(w, "{}")
				}, reviewSource{})
				_, err := p.Move(t.Context(), "1", "2")
				other := provider.ChannelCookie
				if ch == provider.ChannelCookie {
					other = provider.ChannelOpenAPI
				}
				second, e := r.PinnedChannel(other)
				if e != nil {
					t.Fatal(e)
				}
				_, next := second.ListRecycleBin(t.Context(), 0, 1)
				if !provider.IsRateLimited(err) || !g.State("demo").Paused || !errors.Is(next, risk.ErrCircuitOpen) || calls.Load() != 1 {
					t.Errorf("已收到 HTTP %d，应阻断后续请求，首错=%v 熔断=%t 后续=%v 请求数=%d", status, err, g.State("demo").Paused, next, calls.Load())
				}
			})
		}
	}
}

func TestReviewMkdirRiskCode(t *testing.T) {
	body := `{"state":true,"code":911,"data":{"file_id":"15","file_name":"demo"}}`
	_, p, g := reviewChannel(t, provider.ChannelOpenAPI, reviewBody(body), reviewSource{})
	v, err := p.Mkdir(t.Context(), "12", "demo")
	if !provider.IsCaptchaRequired(err) || !g.State("demo").Paused {
		t.Errorf("建目录回执有风控码，应拒绝并熔断，实际结果=%+v 错误=%v 熔断=%t", v, err, g.State("demo").Paused)
	}
}

func TestReviewRefreshPolicy(t *testing.T) {
	var calls atomic.Int32
	var router *provider.Router
	src := reviewSource{onRefresh: func() { router.UpdatePolicy(provider.RoutingCookieOnly, false) }}
	r, p, _ := reviewChannel(t, provider.ChannelOpenAPI, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"state":true}`)
	}, src)
	router = r
	_, err := p.Rename(t.Context(), "1", "demo.mkv")
	if !errors.Is(err, provider.ErrChannelNotConfigured) || calls.Load() != 1 {
		t.Errorf("刷新期间原通道已禁用，错误=%v 实际写请求数=%d", err, calls.Load())
	}
}

func TestReviewParentConflict(t *testing.T) {
	body := `{"state":true,"data":{"file_id":7,"parent_id":99,"cid":12,"file_name":"demo.mkv","file_size":24,"path":[{"cid":0},{"cid":12}]}}`
	_, p, _ := reviewChannel(t, provider.ChannelCookie, reviewBody(body), reviewSource{})
	if v, err := p.GetFileInfo(t.Context(), "7"); err == nil {
		t.Errorf("显式父 ID 与祖先链冲突却得到可用详情 %+v", v)
	}
}

func TestReviewRiskPrivacy(t *testing.T) {
	for _, ch := range []provider.ChannelType{provider.ChannelOpenAPI, provider.ChannelCookie} {
		t.Run(string(ch), func(t *testing.T) {
			body := `{"state":false,"code":911,"message":"captcha for demo-private.mkv"}`
			_, p, g := reviewChannel(t, ch, reviewBody(body), reviewSource{})
			_, err := p.Mkdir(t.Context(), "12", "demo")
			reason := redact.Text(g.State("demo").Reason)
			if !provider.IsCaptchaRequired(err) || !g.State("demo").Paused || strings.Contains(reason, "demo-private.mkv") {
				t.Errorf("风控分类应保留且通知原因不得包含原文件名，错误=%v 原因=%q", err, reason)
			}
		})
	}
}

func TestReviewFormPrivacy(t *testing.T) {
	raw := url.Values{"files_new_name[7]": {"demo-private.mkv"}}.Encode()
	if got := redact.Text(raw); strings.Contains(got, "demo-private.mkv") {
		t.Errorf("编码后的改名表单未脱敏 %s", got)
	}
}
