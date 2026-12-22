package provider

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/risk"
)

type fileOpsStub struct {
	mockCloudProvider
	disabled bool
}

func (s *fileOpsStub) Capabilities() Capabilities {
	c := s.mockCloudProvider.Capabilities()
	c.FileInfo = true
	c.Move, c.Rename = !s.disabled, !s.disabled
	c.Recycle, c.RecycleList, c.RecycleRevert = !s.disabled, !s.disabled, !s.disabled
	return c
}
func (s *fileOpsStub) GetFileInfo(_ context.Context, id string) (*FileInfo, error) {
	return &FileInfo{FileID: id}, s.nextErr()
}
func (s *fileOpsStub) Rename(context.Context, string, string) (*RenameResult, error) {
	return &RenameResult{}, s.nextErr()
}
func (s *fileOpsStub) Move(context.Context, string, string) (*MoveResult, error) {
	return &MoveResult{}, s.nextErr()
}
func (s *fileOpsStub) Recycle(context.Context, string, string) (*RecycleResult, error) {
	return &RecycleResult{}, s.nextErr()
}
func (s *fileOpsStub) ListRecycleBin(context.Context, int64, int64) (*RecycleBinListing, error) {
	return &RecycleBinListing{}, s.nextErr()
}
func (s *fileOpsStub) RevertRecycleBin(context.Context, string) (*RevertRecycleResult, error) {
	return &RevertRecycleResult{}, s.nextErr()
}

func fileOpsRouter() (*Router, *fileOpsStub, *fileOpsStub) {
	oa, ck := &fileOpsStub{}, &fileOpsStub{}
	oa.channel, ck.channel = ChannelOpenAPI, ChannelCookie
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 100})
	r := NewRouter(RouterConfig{OpenAPI: oa, Cookie: ck, AccountID: "demo", RiskGuard: guard, RoutingMode: RoutingOpenAPIPreferred, AllowCookieFallback: true, UnavailableThreshold: 1})
	return r, oa, ck
}

func TestFileOpsPinnedChannel(t *testing.T) {
	ctx := context.Background()
	r, oa, ck := fileOpsRouter()
	pin, err := r.PinnedChannel(ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	if x, e := pin.ListDir(ctx, "1", 0, 10); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.GetFileInfo(ctx, "1"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if _, err := pin.Mkdir(ctx, "", "demo"); !errors.Is(err, ErrInvalidFileID) {
		t.Fatal(err)
	}
	if x, e := pin.Mkdir(ctx, "1", "demo"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.Rename(ctx, "1", "demo"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.Move(ctx, "1", "2"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.Recycle(ctx, "1", "2"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.ListRecycleBin(ctx, 0, 5); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if x, e := pin.RevertRecycleBin(ctx, "3"); e != nil || x.ChannelUsed != oa.channel {
		t.Fatal(x, e)
	}
	if oa.calls.Load() != 8 || ck.calls.Load() != 0 {
		t.Fatal("unexpected calls")
	}

	for _, failure := range []error{ErrOpenAPIUnavailable, ErrAuthExpired, ErrNameConflict} {
		oa.setErr(failure)
		if _, err := pin.Move(ctx, "1", "2"); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		if _, err := pin.Mkdir(ctx, "1", "demo"); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		if _, err := pin.ListRecycleBin(ctx, 0, 5); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		if r.ActiveChannel() != ChannelOpenAPI || ck.calls.Load() != 0 {
			t.Fatal("unexpected fallback")
		}
	}
	// 非计划内的只读查询允许按策略降级，已锁定的调用依然不能漂移。
	oa.setErr(ErrOpenAPIUnavailable)
	info, err := r.GetFileInfo(ctx, "1")
	if err != nil || info.ChannelUsed != ChannelCookie || ck.calls.Load() != 1 {
		t.Fatal(info, err)
	}
	if _, err := pin.Recycle(ctx, "1", "2"); !errors.Is(err, ErrOpenAPIUnavailable) || ck.calls.Load() != 1 {
		t.Fatal(err)
	}
	r.UpdatePolicy(RoutingCookieOnly, false)
	if _, err := pin.Rename(ctx, "1", "x"); !errors.Is(err, ErrChannelNotConfigured) {
		t.Fatal(err)
	}
}

func TestFileOpsPinnedCapabilities(t *testing.T) {
	r, oa, ck := fileOpsRouter()
	oa.disabled = true
	c := r.Capabilities()
	if !c.Rename || !c.Move || !c.Recycle || !c.RecycleList || !c.RecycleRevert || !c.FileInfo {
		t.Fatal(c)
	}
	pin, err := r.PinnedChannel(oa.channel)
	if err != nil || pin.Capabilities().Move {
		t.Fatal(err)
	}
	if _, err := pin.Move(context.Background(), "1", "2"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatal(err)
	}
	if _, err := pin.RevertRecycleBin(context.Background(), "3"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatal(err)
	}
	if ck.calls.Load() != 0 || oa.calls.Load() != 0 {
		t.Fatal("unsupported calls reached upstream")
	}
	r.UpdatePolicy(RoutingOpenAPIPreferred, false)
	if r.Capabilities().Recycle {
		t.Fatal("disabled cookie contributed capabilities")
	}
	if _, err := r.PinnedChannel(ChannelCookie); !errors.Is(err, ErrChannelNotConfigured) {
		t.Fatal(err)
	}
	legacy := NewRouter(RouterConfig{RoutingMode: RoutingOpenAPIOnly, OpenAPI: &mockCloudProvider{channel: ChannelOpenAPI}})
	pin, err = legacy.PinnedChannel(ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pin.GetFileInfo(context.Background(), "1"); !errors.Is(err, ErrUnsupportedCapability) {
		t.Fatal(err)
	}
	if _, err := legacy.PinnedChannel("unknown"); !errors.Is(err, ErrChannelNotConfigured) {
		t.Fatal(err)
	}
	if _, err := NewRouter(RouterConfig{}).PinnedChannel(ChannelOpenAPI); !errors.Is(err, ErrChannelNotConfigured) {
		t.Fatal(err)
	}
}

func TestFileOpsGlobalCircuit(t *testing.T) {
	ctx := context.Background()
	for _, trigger := range []*APIError{{HTTPStatus: 405, Sentinel: ErrRateLimited}, {HTTPStatus: 429, Sentinel: ErrRateLimited}, {Code: 911, Sentinel: ErrCaptchaRequired}} {
		for _, op := range []string{"read", "move", "probe", "revert"} {
			r, oa, ck := fileOpsRouter()
			oa.setErr(trigger)
			pin, err := r.PinnedChannel(oa.channel)
			if err != nil {
				t.Fatal(err)
			}
			switch op {
			case "read":
				_, err = r.GetFileInfo(ctx, "1")
			case "move":
				_, err = pin.Move(ctx, "1", "2")
			case "probe":
				_, err = pin.ListRecycleBin(ctx, 0, 5)
			case "revert":
				_, err = pin.RevertRecycleBin(ctx, "3")
			}
			if !errors.Is(err, trigger.Sentinel) || r.AccountStatus() != StatusRiskPaused {
				t.Fatalf("%s %v: %v %+v", op, trigger, err, r.State())
			}
			other, err := r.PinnedChannel(ck.channel)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := other.Recycle(ctx, "1", "2"); !errors.Is(err, risk.ErrCircuitOpen) {
				t.Fatal(err)
			}
			if _, err := r.GetFileInfo(ctx, "1"); !errors.Is(err, risk.ErrCircuitOpen) {
				t.Fatal(err)
			}
			if oa.calls.Load() != 1 || ck.calls.Load() != 0 {
				t.Fatal("circuit bypassed")
			}
		}
	}
}

func TestNoPermanentRecycleEndpoints(t *testing.T) {
	// 按完整路径段匹配，保留合法的移入回收站端点。
	forbidden := regexp.MustCompile(`(?i)\brb/(del|clean)\b`)
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if forbidden.Match(src) {
			t.Errorf("permanent recycle endpoint in %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFileOpsPreserveRiskMetadataOnly(t *testing.T) {
	r, oa, _ := fileOpsRouter()
	p, err := r.PinnedChannel(ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	oa.setErr(&APIError{Sentinel: ErrRateLimited, HTTPStatus: 429, Code: 405, RetryAfter: 3 * time.Second, Message: "demo-private.mkv"})
	_, err = p.ListDir(t.Context(), "12", 0, 1)
	var api *APIError
	if !errors.As(err, &api) || !IsRateLimited(err) || api.HTTPStatus != 429 || api.Code != 405 || api.RetryAfter != 3*time.Second || api.Message != "" || strings.Contains(r.riskGuard.State("demo").Reason, "demo-private.mkv") {
		t.Fatalf("unexpected error or circuit metadata: %v %+v", err, r.riskGuard.State("demo"))
	}
}
