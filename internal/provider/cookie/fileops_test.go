package cookie

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

func fileOpsClient(base string) *Client {
	return NewClient(Config{WebAPIBaseURL: base, CookieSource: staticCookieSource{cs: CookieSet{UID: "demo", CID: "demo", SEID: "demo"}}})
}

func TestFileOpsProtocol(t *testing.T) {
	ctx := context.Background()
	const name = "示例 & B.mkv"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") == "" {
			t.Error("missing cookie")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		body := `{"state":true}`
		want := url.Values{}
		switch r.Method + " " + r.URL.Path {
		case "GET /files/get_info":
			want.Set("file_id", r.Form.Get("file_id"))
			switch r.Form.Get("file_id") {
			case "1":
				body = `{"state":1,"data":[{"file_id":"1","cid":12,"file_name":"demo.mkv","file_size":24,"sha1":"abc","pick_code":"demo","path":[{"cid":0},{"cid":"12","name":"demo"}]}]}`
			case "2":
				body = `{"state":true,"data":{"file_id":2,"pid":"12","file_name":"demo.mkv","file_size":"24"},"path":[{"cid":0},{"cid":12}]}`
			case "3", "4":
				body = `{"state":true,"data":[]}`
			default:
				t.Error(r.Form)
			}
		case "GET /category/get":
			want.Set("cid", r.Form.Get("cid"))
			if r.Form.Get("cid") == "3" {
				body = `{"state":true,"cid":3,"pid":12,"file_name":"folder","path":[{"cid":0},{"cid":12},{"cid":3}]}`
			} else {
				body = `{"state":false,"errno":430004}`
			}
		case "POST /files/batch_rename":
			want = url.Values{"files_new_name[1]": {name}}
		case "POST /files/move":
			want = url.Values{"pid": {"13"}, "fid[0]": {"1"}}
		case "POST /rb/delete":
			want = url.Values{"pid": {"13"}, "fid[0]": {"1"}}
			body = `{"state":true,"rid":"55"}`
		case "GET /rb":
			want = url.Values{"offset": {"0"}, "limit": {"5"}}
			body = `{"state":true,"rb_pass":"0","count":1,"data":[{"id":"55","cid":13,"file_name":"demo.mkv","file_size":24,"dtime":1700000000}]}`
		case "POST /rb/revert":
			want = url.Values{"rid[0]": {"55"}}
		default:
			t.Error("unexpected request", r.URL.Path)
		}
		if r.Form.Encode() != want.Encode() || (r.Method == "POST" && r.PostForm.Encode() != want.Encode()) {
			t.Errorf("%s: got %v want %v", r.URL.Path, r.Form, want)
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()
	c := fileOpsClient(srv.URL)
	info, err := c.GetFileInfo(ctx, "1")
	if err != nil || info.ChannelUsed != provider.ChannelCookie || info.FileID != "1" || info.IsDir || info.ParentCID != "12" || len(info.Ancestors) != 2 || info.Size != 24 || info.SHA1 != "ABC" || !info.ChecksumAvailable || info.PickCode != "demo" {
		t.Fatal(info, err)
	}
	info, err = c.GetFileInfo(ctx, "2")
	if err != nil || info.ChecksumAvailable || info.ParentCID != "12" || len(info.Ancestors) != 2 {
		t.Fatal(info, err)
	}
	info, err = c.GetFileInfo(ctx, "3")
	if err != nil || !info.IsDir || info.ParentCID != "12" || len(info.Ancestors) != 2 {
		t.Fatal(info, err)
	}
	if _, err = c.GetFileInfo(ctx, "4"); !errors.Is(err, provider.ErrNotFound) {
		t.Fatal(err)
	}
	if v, err := c.Rename(ctx, "1", name); err != nil || v.Name != name {
		t.Fatal(v, err)
	}
	if v, err := c.Move(ctx, "1", "13"); err != nil || v.ParentCID != "13" {
		t.Fatal(v, err)
	}
	if v, err := c.Recycle(ctx, "1", "13"); err != nil || v.RecycleItemID != "55" {
		t.Fatal(v, err)
	}
	bin, err := c.ListRecycleBin(ctx, 0, 5)
	if err != nil || bin.PasswordLocked || bin.HasMore || bin.Total != 1 || len(bin.Entries) != 1 || bin.Entries[0].ID != "55" || bin.Entries[0].CID != "13" || bin.Entries[0].SHA1 != "" {
		t.Fatal(bin, err)
	}
	if v, err := c.RevertRecycleBin(ctx, "55"); err != nil || v.RecycleItemID != "55" {
		t.Fatal(v, err)
	}
}

func TestFileOpsRejectWarningsAndUnknownLock(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		want   error
	}{
		{405, "", provider.ErrRateLimited}, {429, "", provider.ErrRateLimited},
		{200, `{"state":false,"errno":"911"}`, provider.ErrCaptchaRequired},
		{200, `{"state":false,"errno":20004,"error":"hidden.mkv"}`, provider.ErrNameConflict},
		{200, `{"state":false,"errno":99}`, provider.ErrAuthExpired},
		{200, `{"state":false,"errno":12345,"error":"hidden.mkv"}`, provider.ErrRecycleWarning},
		{200, `{"state":true,"data":{"warn":1}}`, provider.ErrRecycleWarning},
		{200, `{}`, provider.ErrInvalidFileResponse},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseForm(); err != nil || len(r.PostForm) != 2 {
				t.Errorf("unexpected form %v, error %v", r.PostForm, err)
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, tc.body)
		}))
		_, err := fileOpsClient(srv.URL).Recycle(ctx, "1", "12")
		srv.Close()
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "hidden") {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "0" {
			fmt.Fprint(w, `{"state":true,"rb_pass":1}`)
		} else {
			fmt.Fprint(w, `{"state":true,"data":[]}`)
		}
	}))
	defer srv.Close()
	c := fileOpsClient(srv.URL)
	if v, err := c.ListRecycleBin(ctx, 0, 5); err != nil || !v.PasswordLocked {
		t.Fatal(v, err)
	}
	if _, err := c.ListRecycleBin(ctx, 1, 5); !errors.Is(err, provider.ErrInvalidFileResponse) {
		t.Fatal(err)
	}
	if _, err := c.Rename(ctx, "1][2", "x"); !errors.Is(err, provider.ErrInvalidFileID) {
		t.Fatal(err)
	}
	if _, err := c.Rename(ctx, "1", "../x"); !errors.Is(err, provider.ErrInvalidName) {
		t.Fatal(err)
	}
}

func TestFileOpsNeverFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rb/delete" {
			t.Error("unexpected redirect", r.URL.Path)
			return
		}
		http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if _, err := fileOpsClient(srv.URL).Recycle(context.Background(), "1", "2"); err == nil {
		t.Error("redirect accepted")
	}
}

func TestFileOpsDirectoryProbeRechecksCircuit(t *testing.T) {
	guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 10})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/files/get_info" {
			t.Error("unexpected request after circuit opened", r.URL.Path)
		}
		guard.TriggerCircuit("demo", risk.TriggerRateLimit, "demo")
		fmt.Fprint(w, `{"state":true,"data":[]}`)
	}))
	defer srv.Close()
	router := provider.NewRouter(provider.RouterConfig{Cookie: fileOpsClient(srv.URL), AccountID: "demo", RiskGuard: guard, RoutingMode: provider.RoutingCookieOnly})
	if _, err := router.GetFileInfo(context.Background(), "1"); !errors.Is(err, risk.ErrCircuitOpen) {
		t.Fatal(err)
	}
}

func TestFileOpsNestedRiskStopsDetailLookup(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(fmt.Sprintf("directory=%t", directory), func(t *testing.T) {
			guard := risk.NewGuard(risk.Config{RequestsPerSecond: 1000, Burst: 10})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/files/get_info":
					if directory {
						fmt.Fprint(w, `{"state":true,"data":[]}`)
						return
					}
					fmt.Fprint(w, `{"state":true,"data":[{"state":true,"errno":0,"code":"911","file_id":"1","cid":12,"file_name":"demo","file_size":24}]}`)
				case "/category/get":
					if !directory {
						t.Error("unexpected directory lookup")
					}
					fmt.Fprint(w, `{"state":true,"data":{"state":false,"errcode":911,"cid":1,"pid":12,"file_name":"demo"}}`)
				default:
					t.Error("unexpected path", r.URL.Path)
				}
			}))
			defer srv.Close()
			router := provider.NewRouter(provider.RouterConfig{Cookie: fileOpsClient(srv.URL), AccountID: "demo", RiskGuard: guard, RoutingMode: provider.RoutingCookieOnly})
			info, err := router.GetFileInfo(t.Context(), "1")
			if info != nil || !provider.IsCaptchaRequired(err) || !guard.State("demo").Paused {
				t.Fatalf("info=%+v err=%v paused=%t", info, err, guard.State("demo").Paused)
			}
		})
	}
}
