package cookie

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

func TestClient_GetDownloadURL_M115EncryptedWebAPICompatAndErrors(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	m115Cipher, err := NewM115Cipher(&priv.PublicKey)
	if err != nil {
		t.Fatalf("NewM115Cipher: %v", err)
	}
	const customUA = "Mozilla/5.0 115DeckCookieUA/0.3"

	mux := http.NewServeMux()
	mux.HandleFunc("/app/chrome/downurl", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if r.URL.Query().Get("t") == "" {
			t.Fatalf("expected unix timestamp query param t")
		}
		if r.Header.Get("User-Agent") != customUA {
			t.Fatalf("expected User-Agent %q, got %q", customUA, r.Header.Get("User-Agent"))
		}
		if !strings.Contains(r.Header.Get("Cookie"), "UID=5005_A1_1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		rawData := r.Form.Get("data")
		var reqObj struct {
			PickCode string `json:"pickcode"`
		}
		var clientKey M115Key
		encrypted := !strings.HasPrefix(strings.TrimSpace(rawData), "{")
		if encrypted {
			plain, k := decodeClientRequestForTest(t, priv, rawData)
			clientKey = k
			if err := json.Unmarshal(plain, &reqObj); err != nil {
				t.Fatalf("unmarshal decrypted downurl request: %v", err)
			}
		} else {
			if err := json.Unmarshal([]byte(rawData), &reqObj); err != nil {
				t.Fatalf("unmarshal plain downurl request: %v", err)
			}
		}

		switch reqObj.PickCode {
		case "pc-m115":
			respPlain := []byte(`{"112233":{"file_name":"movie.mkv","file_size":"409600","pick_code":"pc-m115","sha1":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef","url":{"url":"https://cdn.example.com/movie.mkv?t=1785000000&s=abc"}}}`)
			encResp := encodeServerResponseForTest(t, priv, respPlain, clientKey)
			out, _ := json.Marshal(map[string]any{"state": true, "errno": 0, "data": encResp})
			_, _ = w.Write(out)
		case "pc-plain":
			_, _ = w.Write([]byte(`{"state":true,"errno":0,"data":{"778899":{"file_name":"plain.bin","file_size":1024,"pick_code":"pc-plain","sha1":"abcdef","url":{"url":"https://cdn.example.com/plain.bin?t=1786000000"}}}}`))
		case "pc-405":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "pc-911":
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"error":"captcha required"}`))
		case "pc-99":
			_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"not login"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("/files/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", r.Method)
		}
		switch r.URL.Query().Get("pickcode") {
		case "pc-webapi":
			_, _ = w.Write([]byte(`{"state":true,"file_id":"665544","file_name":"compat.zip","file_size":"8192","pick_code":"pc-webapi","sha1":"1234abcd","file_url":"https://cdn.example.com/compat.zip?Expires=1787000000"}`))
		case "pc-webapi-429":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"not login"}`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	cs := staticCookieSource{cs: CookieSet{UID: "5005_A1_1", CID: "cid-5", SEID: "seid-5"}}

	// 1. M115 RSA/XOR 全流程加密取链 + UA/Cookie 内存态绑定 + json:"-" 保护。
	client := NewClient(Config{
		ProAPIBaseURL: srv.URL,
		WebAPIBaseURL: srv.URL,
		UserAgent:     customUA,
		M115Cipher:    m115Cipher,
		CookieSource:  cs,
		Clock:         func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
	})
	caps := client.Capabilities()
	if !caps.DownloadURL || !caps.OfflineTask || !caps.ExportDir {
		t.Fatalf("unexpected cookie capabilities: %+v", caps)
	}

	res, err := client.GetDownloadURL(context.Background(), "pc-m115")
	if err != nil {
		t.Fatalf("GetDownloadURL(pc-m115) failed: %v", err)
	}
	if res.FileID != "112233" || res.FileName != "movie.mkv" || res.FileSize != 409600 ||
		res.SHA1 != "DEADBEEFDEADBEEFDEADBEEFDEADBEEFDEADBEEF" || res.ChannelUsed != provider.ChannelCookie {
		t.Fatalf("unexpected m115 download result: %+v", res)
	}
	if res.Headers["User-Agent"] != customUA || !strings.Contains(res.Headers["Cookie"], "SEID=seid-5") {
		t.Fatalf("expected UA and Cookie in memory-only Headers, got %+v", res.Headers)
	}
	if !res.ExpiresAt.Equal(time.Unix(1785000000, 0).UTC()) {
		t.Fatalf("unexpected ExpiresAt: %v", res.ExpiresAt)
	}
	serialized, err := json.Marshal(res)
	if err != nil || strings.Contains(string(serialized), "seid-5") || strings.Contains(string(serialized), customUA) {
		t.Fatalf("Headers must NOT leak into JSON output: %s err=%v", string(serialized), err)
	}

	// 2. 错误映射（405 -> ErrRateLimited, 911 -> ErrCaptchaRequired, 99 -> ErrAuthExpired）。
	if _, err := client.GetDownloadURL(context.Background(), "pc-405"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 405, got %v", err)
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-911"); !errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired for 911, got %v", err)
	}
	if _, err := client.GetDownloadURL(context.Background(), "pc-99"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired for 99, got %v", err)
	}

	// 3. DisableDownloadCrypto 明文开关测试。
	plainClient := NewClient(Config{
		ProAPIBaseURL:         srv.URL,
		UserAgent:             customUA,
		DisableDownloadCrypto: true,
		CookieSource:          cs,
	})
	plainRes, err := plainClient.GetDownloadURL(context.Background(), "pc-plain")
	if err != nil || plainRes.FileID != "778899" || plainRes.FileSize != 1024 {
		t.Fatalf("plain mode GetDownloadURL failed: res=%+v err=%v", plainRes, err)
	}

	// 4. UseWebAPIDownload 兼容解析 GET /files/download?pickcode=<pc>。
	webapiClient := NewClient(Config{
		WebAPIBaseURL:     srv.URL,
		UserAgent:         customUA,
		UseWebAPIDownload: true,
		CookieSource:      cs,
	})
	webRes, err := webapiClient.GetDownloadURL(context.Background(), "pc-webapi")
	if err != nil {
		t.Fatalf("webapi GetDownloadURL failed: %v", err)
	}
	if webRes.FileID != "665544" || webRes.FileName != "compat.zip" || webRes.FileSize != 8192 ||
		webRes.SHA1 != "1234ABCD" || webRes.Headers["User-Agent"] != customUA ||
		!webRes.ExpiresAt.Equal(time.Unix(1787000000, 0).UTC()) {
		t.Fatalf("unexpected webapi download result: %+v", webRes)
	}
	if _, err := webapiClient.GetDownloadURL(context.Background(), "pc-webapi-429"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited on webapi 429, got %v", err)
	}
}

func TestClient_OfflineSpaceAddListQuotaAndErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ct") == "offline" && r.URL.Query().Get("ac") == "space" {
			if r.URL.Query().Get("_") == "" {
				t.Fatalf("expected timestamp query param _ on offline space")
			}
			_, _ = w.Write([]byte(`{"state":true,"sign":"sig-abc-123","time":1717200000,"total":500,"quota":420}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/web/lixian/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("expected POST, got %s", r.Method)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		if r.Form.Get("uid") != "5005" || r.Form.Get("sign") != "sig-abc-123" || r.Form.Get("time") != "1717200000" {
			t.Fatalf("unexpected lixian auth form: %v", r.Form)
		}
		switch r.URL.Query().Get("ac") {
		case "add_task_urls":
			if r.Form.Get("wp_path_id") == "captcha" {
				_, _ = w.Write([]byte(`{"state":false,"errno":911,"error_msg":"captcha required"}`))
				return
			}
			if r.Form.Get("url[0]") != "magnet:?xt=urn:btih:1111" || r.Form.Get("url[1]") != "https://example.com/file.iso" {
				t.Fatalf("unexpected url[n] params: %v", r.Form)
			}
			_, _ = w.Write([]byte(`{"state":true,"result":[{"state":true,"info_hash":"1111","name":"distro.iso","url":"magnet:?xt=urn:btih:1111"},{"state":false,"errcode":10008,"error_msg":"already exists","url":"https://example.com/file.iso"}]}`))
		case "task_lists":
			if r.Form.Get("page") == "9" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Form.Get("page") != "1" {
				t.Fatalf("expected page=1, got %q", r.Form.Get("page"))
			}
			_, _ = w.Write([]byte(`{"state":true,"page":1,"page_count":2,"page_row":30,"count":35,"total":500,"quota":420,"tasks":[{"info_hash":"1111","name":"distro.iso","size":2048,"url":"magnet:?xt=urn:btih:1111","wp_path_id":"777","file_id":"9001","status":2,"percentDone":100,"add_time":1717100000,"last_update":1717100500},{"info_hash":"2222","name":"pending.bin","size":1024,"status":0,"percentDone":"12.5"}]}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		WebBaseURL: srv.URL,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "5005_A1_1", CID: "cid-5", SEID: "seid-5",
		}},
		Clock: func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
	})

	// 1. 配额查询（自动由 total=500, quota=420 推出 used=80）
	quota, err := client.OfflineQuota(context.Background())
	if err != nil {
		t.Fatalf("OfflineQuota failed: %v", err)
	}
	if quota.Total != 500 || quota.Used != 80 || quota.Remain != 420 || quota.ChannelUsed != provider.ChannelCookie {
		t.Fatalf("unexpected cookie offline quota: %+v", quota)
	}

	// 2. 批量提交离线链接（uid 自动由 Cookie UID "5005_A1_1" 提取为 "5005"）
	addRes, err := client.AddOfflineTasks(context.Background(), provider.AddOfflineTasksRequest{
		URLs:      []string{"magnet:?xt=urn:btih:1111", "https://example.com/file.iso"},
		TargetCID: "777",
	})
	if err != nil {
		t.Fatalf("AddOfflineTasks failed: %v", err)
	}
	if addRes.ChannelUsed != provider.ChannelCookie || len(addRes.Items) != 2 {
		t.Fatalf("unexpected addRes: %+v", addRes)
	}
	if !addRes.Items[0].State || addRes.Items[0].InfoHash != "1111" || addRes.Items[0].Name != "distro.iso" {
		t.Fatalf("unexpected item[0]: %+v", addRes.Items[0])
	}
	if addRes.Items[1].State || addRes.Items[1].Code != 10008 {
		t.Fatalf("unexpected item[1]: %+v", addRes.Items[1])
	}

	// 3. 分页查询远端任务列表
	listRes, err := client.ListOfflineTasks(context.Background(), 0) // <=0 自动夹逼为 1
	if err != nil {
		t.Fatalf("ListOfflineTasks failed: %v", err)
	}
	if listRes.Page != 1 || listRes.PageCount != 2 || listRes.PageSize != 30 || listRes.Total != 35 ||
		listRes.QuotaTotal != 500 || listRes.QuotaRemain != 420 || len(listRes.Tasks) != 2 {
		t.Fatalf("unexpected listRes: %+v", listRes)
	}
	if listRes.Tasks[0].Status != provider.OfflineStatusCompleted || listRes.Tasks[0].FileID != "9001" {
		t.Fatalf("unexpected task[0]: %+v", listRes.Tasks[0])
	}
	if listRes.Tasks[1].Status != provider.OfflineStatusPending || listRes.Tasks[1].PercentDone != 12.5 {
		t.Fatalf("unexpected task[1]: %+v", listRes.Tasks[1])
	}

	// 4. 错误码映射（911 -> ErrCaptchaRequired, 405 -> ErrRateLimited）
	if _, err := client.AddOfflineTasks(context.Background(), provider.AddOfflineTasksRequest{
		URLs:      []string{"magnet:?xt=urn:btih:9999"},
		TargetCID: "captcha",
	}); !errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired for 911, got %v", err)
	}
	if _, err := client.ListOfflineTasks(context.Background(), 9); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited for 405, got %v", err)
	}
}
