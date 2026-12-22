package fileops

import (
	"context"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

// 模拟同账号另一项任务在最后一次只读探测完成时触发熔断。
// 此时真实 Router 会在申请写配额时拦截，回收请求尚未到达模拟上游。
type reviewBeforeRecycle struct {
	*cloud
	guard *risk.Guard
	armed bool
}

func (c *reviewBeforeRecycle) ListRecycleBin(ctx context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	page, err := c.cloud.ListRecycleBin(ctx, offset, limit)
	if c.armed && offset == 0 && limit == 1 && err == nil {
		c.armed = false
		c.guard.TriggerCircuit("demo", risk.TriggerRateLimit, "模拟另一任务触发限流")
	}
	return page, err
}

func TestReviewRecycleRiskRetry(t *testing.T) {
	for _, mode := range []string{"before_request", "http_429", "after_success"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			c := &reviewBeforeRecycle{cloud: f.cloud, guard: f.guard}
			f.router = provider.NewRouter(provider.RouterConfig{AccountID: "demo", OpenAPI: c,
				Cookie: f.other, AllowCookieFallback: true, RiskGuard: f.guard})
			p := f.preview(recycle("21"), move("22"))
			switch mode {
			case "before_request":
				c.armed = true
			case "http_429":
				f.fault = func(string) error { return &provider.APIError{HTTPStatus: 429} }
			case "after_success":
				f.afterRecycle = func() { f.probeErr = provider.ErrRateLimited }
			}
			p = f.execute(p)
			if p.Status != "paused_risk" || p.Items[1].Status != "planned" {
				t.Fatalf("暂停结果 %s，后续项 %s", p.Status, p.Items[1].Status)
			}
			if mode == "before_request" {
				f.checkWrites()
			} else {
				f.checkWrites("recycle:21")
			}
			t.Logf("暂停断点 %s，模拟上游收到 %v", p.Items[0].StepState, f.writes)
			f.fault, f.afterRecycle, f.probeErr = nil, nil, nil
			f.guard.ResumeAccount("demo")
			p = f.retry(p)
			i := p.Items[0]
			if p.SucceededCount != 2 || i.RecycleItemID != "721" {
				t.Fatalf("重试后回收项 %s/%s，成功 %d/2，模拟上游累计收到 %v", i.Status, i.ReasonCode, p.SucceededCount, f.writes)
			}
			if mode == "http_429" {
				f.checkWrites("recycle:21", "recycle:21", "move:22")
			} else {
				f.checkWrites("recycle:21", "move:22")
			}
		})
	}
}

// 明确的上游认证拒绝也未执行回收。恢复同一通道的授权后仍需完整复核。
func TestReviewRecycleAuthRetry(t *testing.T) {
	f := setup(t)
	p := f.preview(recycle("21"))
	f.fault = func(string) error {
		return &provider.APIError{HTTPStatus: 401, Sentinel: provider.ErrAuthExpired}
	}
	p = f.execute(p)
	if p.Items[0].Status != "failed" || p.Items[0].ReasonCode != "upstream_auth_expired" {
		t.Fatal(p.Items[0].Status, p.Items[0].ReasonCode)
	}
	f.checkWrites("recycle:21")
	f.fault = nil
	p = f.retry(p)
	i := p.Items[0]
	if i.Status != "succeeded" || i.RecycleItemID != "721" {
		t.Fatalf("认证恢复后 %s/%s，模拟上游累计收到 %v", i.Status, i.ReasonCode, f.writes)
	}
	f.checkWrites("recycle:21", "recycle:21")
}
