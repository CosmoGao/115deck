package openapi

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
	"github.com/CosmoGao/115deck/internal/risk"
)

func TestFileOpsProtocol(t *testing.T) {
	ctx := context.Background()
	const id = "9007199254740993"
	const name = "示例 & B.mkv"
	tokens := newStubTokenSource("initial", 1)
	var moves atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("missing bearer")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		want := url.Values{}
		body := `{"state":true,"data":[]}`
		switch r.Method + " " + r.URL.Path {
		case "GET /open/folder/get_info":
			switch r.Form.Get("file_id") {
			case id:
				body = `{"state":1,"data":{"file_id":9007199254740993,"file_name":"demo.mkv","file_category":"1","size_byte":"24","sha1":"abc","pick_code":"demo","utime":"1700000010","paths":[{"file_id":0,"file_name":"root"},{"file_id":"12","file_name":"demo"}]}}`
			case "2":
				body = `{"state":true,"data":{"file_id":2,"file_category":1,"file_name":"x","size_byte":0,"ptime":1700000000,"parent_id":"0"}}`
			case "3":
				body = `{"state":true,"data":{"file_id":"3","file_category":0,"file_name":"dir","paths":[{"cid":0},{"cid":3}]}}`
			case "4":
				body = `{"state":false,"code":430004}`
			case "5":
			default:
				t.Error(r.Form)
			}
			want.Set("file_id", r.Form.Get("file_id"))
		case "POST /open/ufile/update":
			want = url.Values{"file_id": {id}, "file_name": {name}}
		case "POST /open/ufile/move":
			want = url.Values{"file_ids": {id}, "to_cid": {"13"}}
			if moves.Add(1) == 1 {
				body = `{"state":false,"code":40101032}`
			} else if r.Header.Get("Authorization") != "Bearer fresh-access-token" {
				t.Error("stale token")
			}
		case "POST /open/ufile/delete":
			want = url.Values{"file_ids": {id}, "parent_id": {"13"}}
			body = `{"state":true,"data":{"tid":55}}`
		case "GET /open/rb/list":
			want = url.Values{"offset": {"0"}, "limit": {"5"}}
			body = `{"state":true,"data":{"rb_pass":0,"count":"7","0":{"id":55,"cid":"13","parent_name":"demo","file_name":"x","file_size":"24","sha1":"abc","pick_code":"demo","dtime":"1700000000"}}}`
		case "POST /open/rb/revert":
			want = url.Values{"tid": {"55"}}
			body = `{"state":true,"data":{"55":{"state":true,"errno":0}}}`
		default:
			t.Error("unexpected request", r.URL.Path)
		}
		if r.Form.Encode() != want.Encode() || (r.Method == "POST" && r.PostForm.Encode() != want.Encode()) {
			t.Errorf("%s: got %v want %v", r.URL.Path, r.Form, want)
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	c := NewClient(Config{APIBaseURL: srv.URL, TokenSource: tokens})
	info, err := c.GetFileInfo(ctx, id)
	if err != nil || info.ChannelUsed != provider.ChannelOpenAPI || info.FileID != id || info.IsDir || info.ParentCID != "12" || len(info.Ancestors) != 2 || info.Ancestors[1].Name != "demo" || info.Size != 24 || info.SHA1 != "ABC" || !info.ChecksumAvailable || info.PickCode != "demo" || info.UpdatedAt.Unix() != 1700000010 {
		t.Fatalf("info %+v %v", info, err)
	}
	info, err = c.GetFileInfo(ctx, "2")
	if err != nil || info.ChecksumAvailable || info.UpdatedAt.Unix() != 1700000000 || len(info.Ancestors) != 0 {
		t.Fatalf("no checksum %+v %v", info, err)
	}
	info, err = c.GetFileInfo(ctx, "3")
	if err != nil || !info.IsDir || info.ParentCID != "0" || len(info.Ancestors) != 1 {
		t.Fatalf("directory %+v %v", info, err)
	}
	for _, missing := range []string{"4", "5"} {
		if _, err = c.GetFileInfo(ctx, missing); !errors.Is(err, provider.ErrNotFound) {
			t.Errorf("missing %s: %v", missing, err)
		}
	}
	if v, err := c.Rename(ctx, id, name); err != nil || v.Name != name {
		t.Fatal(v, err)
	}
	if v, err := c.Move(ctx, id, "13"); err != nil || v.ParentCID != "13" || tokens.refreshCalls.Load() != 1 || moves.Load() != 2 {
		t.Fatal(v, err)
	}
	if v, err := c.Recycle(ctx, id, "13"); err != nil || v.RecycleItemID != "55" {
		t.Fatal(v, err)
	}
	bin, err := c.ListRecycleBin(ctx, 0, 5)
	if err != nil || bin.PasswordLocked || !bin.HasMore || bin.Total != 7 || len(bin.Entries) != 1 {
		t.Fatal(bin, err)
	}
	e := bin.Entries[0]
	if e.ID != "55" || e.CID != "13" || e.Size != 24 || e.Name != "x" || e.ParentName != "demo" || e.SHA1 != "ABC" || e.PickCode != "demo" || e.DeletedAt.Unix() != 1700000000 {
		t.Fatal(e)
	}
	if v, err := c.RevertRecycleBin(ctx, "55"); err != nil || v.RecycleItemID != "55" {
		t.Fatal(v, err)
	}
}

func TestFileOpsErrors(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{405, "", provider.ErrRateLimited}, {429, "", provider.ErrRateLimited},
		{200, `{"state":false,"code":"911"}`, provider.ErrCaptchaRequired},
		{200, `{"state":false,"code":20004,"message":"hidden.mkv"}`, provider.ErrNameConflict},
		{200, `{"state":true,"data":{"55":{"state":false,"errno":20004}}}`, provider.ErrNameConflict},
		{401, "", provider.ErrAuthExpired},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.status); fmt.Fprint(w, tc.body) }))
		tokens := newStubTokenSource("demo", 1)
		c := NewClient(Config{APIBaseURL: srv.URL, TokenSource: tokens})
		_, err := c.RevertRecycleBin(ctx, "55")
		srv.Close()
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "hidden") || tokens.refreshCalls.Load() > 1 {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"state":true,"rb_pass":"1","data":[]}`) }))
	defer srv.Close()
	c := NewClient(Config{APIBaseURL: srv.URL, TokenSource: newStubTokenSource("demo", 1)})
	if v, err := c.ListRecycleBin(ctx, 0, 5); err != nil || !v.PasswordLocked {
		t.Fatal(v, err)
	}
	if _, err := c.Move(ctx, "1,2", "0"); !errors.Is(err, provider.ErrInvalidFileID) {
		t.Fatal(err)
	}
	if _, err := c.RevertRecycleBin(ctx, "55,56"); !errors.Is(err, provider.ErrInvalidFileID) {
		t.Fatal(err)
	}
}

func TestFileOpsRefreshCannotBypassCircuit(t *testing.T) {
	ctx := context.Background()
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 10})
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		guard.TriggerCircuit("demo", risk.TriggerRateLimit, "demo")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := NewClient(Config{APIBaseURL: srv.URL, TokenSource: newStubTokenSource("initial", 1)})
	router := provider.NewRouter(provider.RouterConfig{OpenAPI: c, AccountID: "demo", RiskGuard: guard})
	pin, err := router.PinnedChannel(provider.ChannelOpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pin.Rename(ctx, "1", "demo.mkv"); !errors.Is(err, risk.ErrCircuitOpen) || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
}
