package cookie

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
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

func TestCookieAncestorLookup(t *testing.T) {
	const (
		file    = `{"state":true,"data":[{"fid":7,"cid":12,"n":"demo","s":24}]}`
		missing = `{"state":false,"errno":430004}`
		empty   = `{"state":true,"data":[]}`
		noPath  = `{"name":"demo","file_category":1,"size":"24 B"}`
		path    = `{"cid":12,"path":[{"cid":0},{"cid":10,"pid":0},{"cid":12,"pid":10}]}`
		parent  = `{"cid":12,"pid":10,"n":"parent"}`
		root    = `{"cid":10,"pid":0,"n":"root"}`
	)
	full := []string{"0", "10", "12"}
	invalid := provider.ErrInvalidFileResponse
	for _, tc := range []struct {
		name   string
		bodies []string
		want   []string
		err    error
	}{
		{"已有目录链", []string{`{"fid":7,"cid":12,"n":"demo","s":24,"path":[{"cid":0},{"cid":10},{"cid":12}]}`}, full, nil},
		{"详情路径含文件", []string{`{"fid":7,"cid":12,"n":"demo","s":24,"path":[{"cid":0},{"cid":10,"fc":1},{"cid":12}]}`}, nil, invalid},
		{"补查路径含文件", []string{file, `{"fid":7,"paths":[{"cid":0},{"cid":10,"file_category":"1"},{"cid":12}]}`}, nil, invalid},
		{"面包屑父目录为文件", []string{file, empty, `{"cid":12,"path":[{"cid":0},{"cid":10},{"cid":12,"pid":10,"fc":"1"}]}`}, nil, invalid},
		{"回溯前段含文件", []string{file, empty, empty, `{"cid":12,"pid":10,"n":"dir","paths":[{"cid":0},{"cid":10,"file_category":1}]}`}, nil, invalid},
		{"回溯目录自身标为文件", []string{file, empty, empty, `{"cid":12,"pid":10,"n":"dir","paths":[{"cid":0},{"cid":10},{"cid":12,"fc":1}]}`}, nil, invalid},
		{"补查目录自身标为文件", []string{`{"cid":7,"pid":12,"n":"dir"}`, `{"paths":[{"cid":0},{"cid":12},{"cid":7,"fc":1}]}`}, nil, invalid},
		{"路径类型字段冲突", []string{file, `{"fid":7,"paths":[{"cid":0},{"cid":12,"file_category":0,"fc":1}]}`}, nil, invalid},
		{"末尾为目标文件自身", []string{file, `{"paths":[{"cid":0},{"cid":10,"fc":0},{"cid":12,"file_category":"0"},{"fid":7,"pid":12,"fc":1}]}`}, full, nil},
		{"目录详情无需重复查目录", []string{empty, `{"cid":7,"pid":12,"name":"demo"}`, path}, full, nil},
		{"目录补查命中", []string{file, `{"file_name":"demo","file_category":1,"size":"24 B","paths":[{"cid":0},{"cid":10},{"cid":12}]}`}, full, nil},
		{"目录查询拒绝非同一对象", []string{file, `{"name":"other"}`}, nil, invalid},
		{"目录查询嵌套认证失效", []string{file, `{"data":[{"errno":99}]}`}, nil, provider.ErrAuthExpired},
		{"目录查询缺失", []string{file, missing, path}, full, nil},
		{"父目录回显不符", []string{file, noPath, `{"cid":0}`}, nil, invalid},
		{"父目录缺失", []string{file, noPath, missing}, []string{}, nil},
		{"祖先缺失", []string{file, noPath, empty, parent, empty, missing}, []string{}, nil},
		{"逐级查到根", []string{file, noPath, empty, parent, root}, full, nil},
		{"排序错误", []string{file, noPath, `{"state":false,"errNo":"20130827"}`, parent, root}, full, nil},
		{"排序错误伴随风控", []string{file, noPath, `{"errNo":20130827,"code":911}`}, nil, provider.ErrCaptchaRequired},
		{"排序错误伴随认证失效", []string{file, noPath, `{"errNo":20130827,"message":"not login"}`}, nil, provider.ErrAuthExpired},
		{"祖先自带前段", []string{file, noPath, empty, `{"cid":12,"pid":10,"n":"dir","paths":[{"cid":0},{"cid":10}]}`}, full, nil},
		{"祖先不以根开始", []string{file, noPath, empty, `{"cid":12,"pid":10,"n":"dir","paths":[{"cid":10}]}`}, nil, invalid},
		{"祖先前段含源文件", []string{file, noPath, empty, `{"cid":12,"pid":10,"n":"dir","path":[{"cid":0},{"cid":7},{"cid":10}]}`}, nil, invalid},
		{"祖先为文件", []string{file, noPath, empty, `{"fid":12,"cid":10,"n":"file","s":12}`}, nil, invalid},
		{"祖先标明为文件", []string{file, noPath, empty, `{"fc":1,"cid":12,"pid":10,"n":"file","s":12}`}, nil, invalid},
		{"回溯目录类型字段冲突", []string{file, noPath, empty, `{"cid":12,"pid":10,"n":"dir","file_category":0,"fc":1}`}, nil, invalid},
		{"祖先ID错误", []string{file, noPath, empty, `{"cid":13,"pid":0,"n":"wrong"}`}, nil, invalid},
		{"祖先ID非法", []string{file, noPath, empty, `{"cid":12,"pid":"01","n":"wrong"}`}, nil, invalid},
		{"祖先循环", []string{file, noPath, empty, parent, `{"cid":10,"pid":12,"n":"loop"}`}, nil, invalid},
		{"回到目标", []string{file, noPath, empty, `{"cid":12,"pid":7,"n":"loop"}`}, nil, invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.bodies) {
					t.Errorf("多余补查 %s", r.URL)
					w.WriteHeader(500)
					return
				}
				want := []string{"/files/get_info?file_id=7", "/category/get?cid=7",
					"/files?aid=1&asc=0&cid=12&fc_mix=0&format=json&limit=1&o=user_ptime&offset=0&show_dir=1",
					"/files/get_info?file_id=12", "/files/get_info?file_id=10", "/category/get?cid=10"}
				if r.Method != "GET" || r.URL.String() != want[i] {
					t.Errorf("请求 %d: %s %s", i, r.Method, r.URL)
				}
				fmt.Fprint(w, tc.bodies[i])
			}))
			defer srv.Close()
			var waits, checks int
			ctx := fileopshttp.WithGuard(t.Context(), func(context.Context) error {
				waits++
				return nil
			}, func() error {
				if checks != waits {
					t.Errorf("发送前配额不符 %d/%d", waits, checks)
				}
				checks++
				return nil
			})
			f, err := fileOpsClient(srv.URL).GetFileInfo(ctx, "7")
			if !errors.Is(err, tc.err) || int(calls.Load()) != len(tc.bodies) || checks != len(tc.bodies) || waits != checks-1 {
				t.Fatalf("结果=%+v 错误=%v 调用=%d 等待=%d 复查=%d", f, err, calls.Load(), waits, checks)
			}
			if err != nil {
				if f != nil {
					t.Fatal(f)
				}
				return
			}
			var got []string
			for _, node := range f.Ancestors {
				got = append(got, node.CID)
			}
			if f.Ancestors == nil || !slices.Equal(got, tc.want) || f.FileID != "7" || f.ParentCID != "12" {
				t.Fatalf("详情错误 %+v", f)
			}
		})
	}
}

func TestCookieAncestorDepth(t *testing.T) {
	for _, depth := range []int{0, 128, 129} {
		t.Run(strconv.Itoa(depth), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/files/get_info" {
					fmt.Fprint(w, `{"state":true,"data":[]}`)
					return
				}
				id, _ := strconv.Atoi(r.URL.Query().Get("file_id"))
				fmt.Fprintf(w, `{"cid":%d,"pid":%d,"n":"demo"}`, id, max(id-1, 0))
			}))
			defer srv.Close()
			if depth == 0 {
				f, err := fileOpsClient(srv.URL).GetFileInfo(t.Context(), "0")
				if err != nil || len(f.Ancestors) != 0 || calls.Load() != 1 {
					t.Fatal(f, err, calls.Load())
				}
				return
			}
			f, err := fileOpsClient(srv.URL).GetFileInfo(t.Context(), strconv.Itoa(depth+1))
			if calls.Load() != 131 {
				t.Fatal(calls.Load())
			}
			if depth == 129 {
				if !errors.Is(err, provider.ErrInvalidFileResponse) {
					t.Fatal(f, err)
				}
			} else if err != nil || len(f.Ancestors) != depth+1 || f.Ancestors[1].CID != "1" || f.Ancestors[depth].CID != "128" {
				t.Fatal(f, err)
			}
		})
	}
}

func TestReceiptMissingEvidence(t *testing.T) {
	const empty = `{"state":true,"errno":"","data":[]}`
	const missing = `{"state":false,"errno":430004}`
	for _, tc := range []struct {
		name, detail, category string
		want                   error
	}{
		{"empty", empty, missing, provider.ErrNotFound},
		{"both-empty", empty, empty, provider.ErrNotFound},
		{"empty-string", `{"state":true,"data":""}`, "", provider.ErrInvalidFileResponse},
		{"no-state", `{"data":[]}`, "", provider.ErrInvalidFileResponse},
		{"null", `{"state":true,"data":null}`, "", provider.ErrInvalidFileResponse},
		{"unexpected", `{"state":true,"data":[null]}`, "", provider.ErrInvalidFileResponse},
		{"invalid-json", `{`, "", provider.ErrInvalidFileResponse},
		{"wrong-id", `{"state":true,"file_id":42,"data":[]}`, "", provider.ErrInvalidFileResponse},
		{"conflict", `{"state":false,"errno":430004,"data":{"fid":42}}`, "", provider.ErrInvalidFileResponse},
		{"category-id", empty, `{"state":true,"cid":42,"file_name":"other"}`, provider.ErrInvalidFileResponse},
		{"category-stats", empty, `{"count":0,"folder_count":0,"file_name":"","file_category":0,"paths":[]}`, provider.ErrInvalidFileResponse},
		{"category-invalid", empty, `{}`, provider.ErrInvalidFileResponse},
		{"error-object", `{"state":true,"data":[],"error":{"kind":"unknown"}}`, "", provider.ErrInvalidFileResponse},
		{"error-array", empty, `{"state":true,"data":[],"error_msg":[]}`, provider.ErrInvalidFileResponse},
		{"failure-text", empty, `{"state":true,"data":[],"error":"request failed"}`, provider.ErrInvalidFileResponse},
		{"missing-with-message", `{"state":false,"errno":430004,"error":"文件不存在"}`, missing, provider.ErrNotFound},
		{"contradictory-message", empty, `{"state":false,"errno":430004,"message":"查询失败"}`, provider.ErrInvalidFileResponse},
		{"failure-message", `{"state":true,"data":[],"message":"查询失败"}`, "", provider.ErrInvalidFileResponse},
		{"nested-risk", `{"state":true,"data":[],"error":{"code":911}}`, "", provider.ErrCaptchaRequired},
		{"nested-auth", empty, `{"state":true,"data":[],"error":{"errno":"99"}}`, provider.ErrAuthExpired},
		{"duplicate-data", `{"state":true,"data":{"fid":"7"},"data":[]}`, "", provider.ErrInvalidFileResponse},
		{"login-message", `{"state":true,"errno":"","data":[],"error":"未登录"}`, "", provider.ErrAuthExpired},
		{"risk-message", empty, `{"state":true,"data":[],"message":"captcha"}`, provider.ErrCaptchaRequired},
		{"category-auth", empty, `{"state":false,"errno":"","code":99}`, provider.ErrAuthExpired},
		{"category-risk", empty, `{"state":true,"errno":"","code":911,"data":[]}`, provider.ErrCaptchaRequired},
		{"http-error", empty, "404", nil},
		{"unrelated-error", empty, `{"state":false,"error":"resource not found"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				switch r.URL.Path {
				case "/files/get_info":
					fmt.Fprint(w, tc.detail)
				case "/category/get":
					if tc.category == "404" {
						w.WriteHeader(404)
					}
					fmt.Fprint(w, tc.category)
				default:
					t.Error("意外请求")
				}
			}))
			defer srv.Close()
			_, err := fileOpsClient(srv.URL).GetFileInfo(t.Context(), "7")
			n := int32(1)
			if tc.category != "" {
				n++
			}
			if calls.Load() != n || err == nil || tc.want != nil && !errors.Is(err, tc.want) || tc.want == nil && errors.Is(err, provider.ErrNotFound) {
				t.Fatal(err, calls.Load())
			}
		})
	}
}
