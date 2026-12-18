package openapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

func TestClient_GetDownloadURLFormatsUABindingAndErrors(t *testing.T) {
	ts := newStubTokenSource("expired-tok", 1)
	const customUA = "115Deck/0.3-TestUA"

	mux := http.NewServeMux()
	mux.HandleFunc("/open/ufile/downurl", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if r.Header.Get("User-Agent") != customUA {
			t.Fatalf("expected User-Agent %q, got %q", customUA, r.Header.Get("User-Agent"))
		}
		if r.Header.Get("Authorization") == "Bearer expired-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fresh-access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		switch r.Form.Get("pick_code") {
		case "pc-map":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"98765":{"file_name":"archive.mkv","file_size":"204800","pick_code":"pc-map","sha1":"abcdef0123456789abcdef0123456789abcdef01","url":{"url":"https://cdn.example.com/file/archive.mkv?t=1780000000&k=sig123"}}}}`))
		case "pc-flat":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"54321","file_name":"flat.bin","file_size":4096,"pick_code":"pc-flat","sha1":"1111111111111111111111111111111111111111","url":"https://cdn.example.com/flat.bin?Expires=1790000000"}}`))
		case "pc-rate-405":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "pc-rate-429":
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
		case "pc-captcha":
			_, _ = w.Write([]byte(`{"state":false,"code":911,"message":"captcha required"}`))
		case "pc-empty":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		APIBaseURL:  srv.URL,
		UserAgent:   customUA,
		TokenSource: ts,
	})

	caps := client.Capabilities()
	if !caps.DownloadURL || !caps.OfflineTask || caps.ExportDir {
		t.Fatalf("unexpected openapi capabilities: %+v", caps)
	}

	// 1. 首次请求遇 401 自动单次刷新后获取 map 嵌套直链 + 解析 t 时效 + 绑定 UA。
	resMap, err := client.GetDownloadURL(context.Background(), "pc-map")
	if err != nil {
		t.Fatalf("GetDownloadURL(pc-map) failed: %v", err)
	}
	if ts.refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 token refresh, got %d", ts.refreshCalls.Load())
	}
	if resMap.FileID != "98765" || resMap.FileName != "archive.mkv" || resMap.FileSize != 204800 ||
		resMap.PickCode != "pc-map" || resMap.SHA1 != "ABCDEF0123456789ABCDEF0123456789ABCDEF01" ||
		resMap.ChannelUsed != provider.ChannelOpenAPI {
		t.Fatalf("unexpected map result: %+v", resMap)
	}
	if resMap.Headers["User-Agent"] != customUA {
		t.Fatalf("expected Headers[User-Agent]=%q, got %+v", customUA, resMap.Headers)
	}
	if !resMap.ExpiresAt.Equal(time.Unix(1780000000, 0).UTC()) {
		t.Fatalf("unexpected ExpiresAt: %v", resMap.ExpiresAt)
	}
	// 确认 Headers 带有 json:"-" 绝不序列化至 JSON。
	encoded, err := json.Marshal(resMap)
	if err != nil || strings.Contains(string(encoded), customUA) || strings.Contains(string(encoded), `"Headers"`) {
		t.Fatalf("Headers must NOT serialize to JSON: %s err=%v", string(encoded), err)
	}

	// 2. 扁平 data.url 兼容解析与 Expires 参数解析。
	resFlat, err := client.GetDownloadURL(context.Background(), "pc-flat")
	if err != nil {
		t.Fatalf("GetDownloadURL(pc-flat) failed: %v", err)
	}
	if resFlat.FileID != "54321" || resFlat.FileSize != 4096 || !resFlat.ExpiresAt.Equal(time.Unix(1790000000, 0).UTC()) {
		t.Fatalf("unexpected flat result: %+v", resFlat)
	}

	// 3. 空 pick_code、空 data 及标准错误映射校验。
	if _, err := client.GetDownloadURL(context.Background(), "   "); err == nil {
		t.Fatalf("expected error on empty pick_code")
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-empty"); err == nil {
		t.Fatalf("expected error on empty download data")
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-rate-405"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 405, got %v", err)
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-rate-429"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 429, got %v", err)
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-captcha"); !errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired for 911, got %v", err)
	}
}

func TestClient_OfflineTasksAddListQuotaAndErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/open/offline/add_task_urls", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if r.Form.Get("wp_path_id") == "rate" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.Form.Get("wp_path_id") != "888" {
			t.Fatalf("expected wp_path_id=888, got %q", r.Form.Get("wp_path_id"))
		}
		lines := strings.Split(r.Form.Get("urls"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 newline-separated urls, got %q", r.Form.Get("urls"))
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":[{"state":true,"code":0,"message":"","info_hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","url":"magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},{"state":false,"code":10008,"message":"task exists","info_hash":"","url":"https://example.com/a.iso"}]}`))
	})
	mux.HandleFunc("/open/offline/get_task_list", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", r.Method)
		}
		page := r.URL.Query().Get("page")
		if page == "99" {
			_, _ = w.Write([]byte(`{"state":false,"code":40140125,"message":"token expired"}`))
			return
		}
		if page != "2" {
			t.Fatalf("expected page=2, got %q", page)
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"page":2,"page_count":3,"page_size":20,"count":42,"tasks":[{"info_hash":"hash-done","name":"linux.iso","size":"1073741824","url":"https://example.com/linux.iso","wp_path_id":888,"file_id":777,"status":2,"percentDone":"100","add_time":1700000000,"last_update":1700000300},{"info_hash":"hash-run","name":"video.mkv","size":524288,"url":"magnet:?xt=urn:btih:hash-run","wp_path_id":"888","file_id":"","status":1,"percentDone":45.5,"add_time":1700000100,"last_update":1700000200},{"info_hash":"hash-fail","name":"bad.bin","size":0,"status":-1,"percentDone":0}]}}`))
	})
	mux.HandleFunc("/open/offline/get_quota_info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", r.Method)
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"count":1000,"used":120,"surplus":880}}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ts := newStubTokenSource("tok-ok", 1)
	ts.refreshErr = provider.ErrAuthExpired
	client := NewClient(Config{
		APIBaseURL:  srv.URL,
		TokenSource: ts,
	})

	// 1. 批量提交离线任务
	addRes, err := client.AddOfflineTasks(context.Background(), provider.AddOfflineTasksRequest{
		URLs: []string{
			" magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa ",
			"https://example.com/a.iso",
		},
		TargetCID: "888",
	})
	if err != nil {
		t.Fatalf("AddOfflineTasks failed: %v", err)
	}
	if addRes.ChannelUsed != provider.ChannelOpenAPI || len(addRes.Items) != 2 {
		t.Fatalf("unexpected AddOfflineTasks result: %+v", addRes)
	}
	if !addRes.Items[0].State || addRes.Items[0].InfoHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("unexpected item[0]: %+v", addRes.Items[0])
	}
	if addRes.Items[1].State || addRes.Items[1].Code != 10008 || addRes.Items[1].Message != "task exists" {
		t.Fatalf("unexpected item[1]: %+v", addRes.Items[1])
	}

	if _, err := client.AddOfflineTasks(context.Background(), provider.AddOfflineTasksRequest{URLs: []string{"  "}}); err == nil {
		t.Fatalf("expected error on empty urls")
	}
	if _, err := client.AddOfflineTasks(context.Background(), provider.AddOfflineTasksRequest{
		URLs:      []string{"https://example.com/x.iso"},
		TargetCID: "rate",
	}); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on 429, got %v", err)
	}

	// 2. 分页列表解析与状态/百分比归一化
	listRes, err := client.ListOfflineTasks(context.Background(), 2)
	if err != nil {
		t.Fatalf("ListOfflineTasks failed: %v", err)
	}
	if listRes.Page != 2 || listRes.PageCount != 3 || listRes.PageSize != 20 || listRes.Total != 42 || len(listRes.Tasks) != 3 {
		t.Fatalf("unexpected ListOfflineTasks metadata: %+v", listRes)
	}
	if listRes.Tasks[0].Status != provider.OfflineStatusCompleted || listRes.Tasks[0].PercentDone != 100 ||
		listRes.Tasks[0].FileID != "777" || listRes.Tasks[0].TargetCID != "888" {
		t.Fatalf("unexpected task[0]: %+v", listRes.Tasks[0])
	}
	if listRes.Tasks[1].Status != provider.OfflineStatusDownloading || listRes.Tasks[1].PercentDone != 45.5 {
		t.Fatalf("unexpected task[1]: %+v", listRes.Tasks[1])
	}
	if listRes.Tasks[2].Status != provider.OfflineStatusFailed || listRes.Tasks[2].StatusCode != -1 {
		t.Fatalf("unexpected task[2]: %+v", listRes.Tasks[2])
	}

	// 令牌过期错误映射
	if _, err := client.ListOfflineTasks(context.Background(), 99); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired on 40140125, got %v", err)
	}

	// 3. 配额查询
	quota, err := client.OfflineQuota(context.Background())
	if err != nil {
		t.Fatalf("OfflineQuota failed: %v", err)
	}
	if quota.Total != 1000 || quota.Used != 120 || quota.Remain != 880 || quota.ChannelUsed != provider.ChannelOpenAPI {
		t.Fatalf("unexpected quota: %+v", quota)
	}
}
