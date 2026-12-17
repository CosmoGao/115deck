package openapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

type stubTokenSource struct {
	token        atomic.Value
	version      atomic.Int64
	refreshCalls atomic.Int32
	refreshErr   error
}

func newStubTokenSource(initial string, version int64) *stubTokenSource {
	s := &stubTokenSource{}
	s.token.Store(initial)
	s.version.Store(version)
	return s
}

func (s *stubTokenSource) GetAccessToken(_ context.Context) (string, int64, error) {
	return s.token.Load().(string), s.version.Load(), nil
}

func (s *stubTokenSource) RefreshAccessToken(_ context.Context, expectedVersion int64) (string, int64, error) {
	s.refreshCalls.Add(1)
	if s.refreshErr != nil {
		return "", 0, s.refreshErr
	}
	if s.version.Load() == expectedVersion {
		s.version.Add(1)
		s.token.Store("fresh-access-token")
	}
	return s.token.Load().(string), s.version.Load(), nil
}

func TestClient_UploadInitTriStateAndResume(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/open/upload/init", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		switch r.Form.Get("file_name") {
		case "rapid.mkv":
			if r.Form.Get("target") != "U_1_100" {
				t.Fatalf("unexpected target: %s", r.Form.Get("target"))
			}
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"status":2,"file_id":"998877","pick_code":"pc-rapid","callback":[]}}`))
		case "check.mkv":
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"status":7,"sign_key":"sk-1","sign_check":"1024-2047","pick_code":"pc-check","callback":[]}}`))
		case "oss.mkv":
			if r.Form.Get("sign_key") != "sk-1" || r.Form.Get("sign_val") != "ABCDEF" {
				t.Fatalf("expected sign_key/sign_val on second init, got %q/%q", r.Form.Get("sign_key"), r.Form.Get("sign_val"))
			}
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"status":1,"bucket":"bkt-1","object":"obj/key","pick_code":"pc-oss","callback":{"callback":"cb-json","callback_var":"cb-var"}}}`))
		default:
			t.Fatalf("unexpected file_name %s", r.Form.Get("file_name"))
		}
	})
	mux.HandleFunc("/open/upload/get_token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"endpoint":"https://oss-cn-shenzhen.aliyuncs.com","AccessKeyId":"ak-1","AccessKeySecret":"sk-secret","SecurityToken":"sts-tok","expiration":"2026-06-01T15:00:00Z"}}`))
	})
	mux.HandleFunc("/open/upload/resume", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse resume form: %v", err)
		}
		if r.Form.Get("pick_code") != "pc-oss" {
			t.Fatalf("unexpected pick_code: %s", r.Form.Get("pick_code"))
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"bucket":"bkt-1","object":"obj/key","pick_code":"pc-oss","callback":{"callback":"cb-resumed","callback_var":"cb-var-2"}}}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		APIBaseURL:  srv.URL,
		TokenSource: newStubTokenSource("tok-1", 1),
	})

	// 1. 秒传命中
	resRapid, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "100",
		FileName:  "rapid.mkv",
		FileSize:  12345,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	if err != nil {
		t.Fatalf("rapid init failed: %v", err)
	}
	if resRapid.Status != provider.StatusRapidHit || resRapid.FileID != "998877" || resRapid.PickCode != "pc-rapid" {
		t.Fatalf("unexpected rapid result: %+v", resRapid)
	}

	// 2. 二次区间校验
	resCheck, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "100",
		FileName:  "check.mkv",
		FileSize:  2097152,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	if err != nil {
		t.Fatalf("sign_check init failed: %v", err)
	}
	if resCheck.Status != provider.StatusNeedSignCheck || resCheck.SignKey != "sk-1" || resCheck.SignRange == nil || resCheck.SignRange.Start != 1024 || resCheck.SignRange.End != 2047 {
		t.Fatalf("unexpected sign_check result: %+v", resCheck)
	}

	// 3. OSS 上传凭证 + 回调提取
	resOSS, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "100",
		FileName:  "oss.mkv",
		FileSize:  2097152,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		SignKey:   "sk-1",
		SignVal:   "abcdef",
	})
	if err != nil {
		t.Fatalf("oss init failed: %v", err)
	}
	if resOSS.Status != provider.StatusNeedOSSUpload || resOSS.OSS == nil {
		t.Fatalf("unexpected oss result: %+v", resOSS)
	}
	if resOSS.OSS.Bucket != "bkt-1" || resOSS.OSS.ObjectKey != "obj/key" ||
		resOSS.OSS.Endpoint != "https://oss-cn-shenzhen.aliyuncs.com" ||
		resOSS.OSS.STSAccessKeyID != "ak-1" || resOSS.OSS.STSSecurityToken != "sts-tok" ||
		resOSS.OSS.Callback != "cb-json" || resOSS.OSS.CallbackVar != "cb-var" ||
		!resOSS.OSS.STSExpiration.Equal(time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected oss params: %+v", resOSS.OSS)
	}

	// 4. 续传 STS 换签
	resumed, err := client.UploadResumeToken(context.Background(), provider.ResumeTokenRequest{
		ParentCID: "100",
		FileSize:  2097152,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PickCode:  "pc-oss",
	})
	if err != nil {
		t.Fatalf("UploadResumeToken failed: %v", err)
	}
	if resumed.OSS.Callback != "cb-resumed" || resumed.OSS.STSAccessKeyID != "ak-1" {
		t.Fatalf("unexpected resume result: %+v", resumed)
	}
}

func TestClient_UserInfoListDirMkdirAndErrorMapping(t *testing.T) {
	ts := newStubTokenSource("expired-token", 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/open/user/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer expired-token" {
			_, _ = w.Write([]byte(`{"state":false,"code":40140125,"message":"access_token expired"}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"user_id":123456,"user_name":"tester","rt_space_info":{"all_total":{"size":"1099511627776"},"all_use":{"size":4096}}}}`))
	})
	mux.HandleFunc("/open/ufile/files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"code":0,"count":2,"offset":0,"limit":"100","data":[{"fid":"10","pid":"0","fc":"0","fn":"Movies","fs":0,"sha1":"","pc":"pc-dir","upt":1700000000},{"fid":"11","pid":"0","fc":"1","fn":"demo.mp4","fs":2048,"sha1":"abc123","pc":"pc-file","uet":1700000100}]}`))
	})
	mux.HandleFunc("/open/folder/add", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("file_name") {
		case "conflict":
			_, _ = w.Write([]byte(`{"state":false,"code":20004,"message":"already exists"}`))
		case "bad\x00name":
			_, _ = w.Write([]byte(`{"state":false,"code":20022,"message":"invalid name"}`))
		case "rate":
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case "captcha":
			_, _ = w.Write([]byte(`{"state":false,"code":911,"message":"captcha required"}`))
		case "down":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"state":true,"code":0,"data":{"file_id":"555","file_name":"NewDir"}}`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{APIBaseURL: srv.URL, TokenSource: ts})

	// 首次请求遇到 40140125 自动通过 TokenSource 刷新一次并重试成功。
	info, err := client.UserInfo(context.Background())
	if err != nil {
		t.Fatalf("UserInfo failed: %v", err)
	}
	if ts.refreshCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 refresh call, got %d", ts.refreshCalls.Load())
	}
	if info.UserID != "123456" || info.SpaceTotal != 1099511627776 || info.SpaceUsed != 4096 {
		t.Fatalf("unexpected user info: %+v", info)
	}

	listing, err := client.ListDir(context.Background(), "0", 0, 100)
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if len(listing.Entries) != 2 || !listing.Entries[0].IsDir || listing.Entries[1].SHA1 != "ABC123" || listing.HasMore {
		t.Fatalf("unexpected dir listing: %+v", listing)
	}

	dir, err := client.Mkdir(context.Background(), "0", "NewDir")
	if err != nil || dir.CID != "555" {
		t.Fatalf("unexpected mkdir result: %+v err=%v", dir, err)
	}

	cases := []struct {
		name string
		want error
	}{
		{"conflict", provider.ErrNameConflict},
		{"bad\x00name", provider.ErrInvalidName},
		{"rate", provider.ErrRateLimited},
		{"captcha", provider.ErrCaptchaRequired},
		{"down", provider.ErrOpenAPIUnavailable},
	}
	for _, tc := range cases {
		_, err := client.Mkdir(context.Background(), "0", tc.name)
		if !errors.Is(err, tc.want) {
			t.Fatalf("case %q: got err=%v want %v", tc.name, err, tc.want)
		}
	}
}

func TestClient_AuthDeviceCodeRequiresAppID(t *testing.T) {
	client := NewClient(Config{})
	if _, err := client.AuthDeviceCode(context.Background(), "", "challenge", "sha256"); err == nil {
		t.Fatalf("expected error when client_id is empty")
	}
}

func TestClient_HTTPTimeoutQRCode40199002IntStateAndStrictErrorMapping(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/open/user/info", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("mode") {
		default:
			time.Sleep(120 * time.Millisecond)
			_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"user_id":1}}`))
		}
	})
	mux.HandleFunc("/open/ufile/files", func(w http.ResponseWriter, r *http.Request) {
		// 模拟 115 返回整型 state=1。
		_, _ = w.Write([]byte(`{"state":1,"code":0,"count":0,"offset":0,"limit":100,"data":[]}`))
	})
	mux.HandleFunc("/get/status/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("uid") == "state0-empty" {
			_, _ = w.Write([]byte(`{"state":0,"code":0,"message":""}`))
			return
		}
		_, _ = w.Write([]byte(`{"state":0,"code":40199002,"message":"qrcode expired"}`))
	})
	mux.HandleFunc("/open/folder/add", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("file_name") {
		case "bad-req":
			_, _ = w.Write([]byte(`{"state":0,"code":50010,"message":"非法参数请求"}`))
		case "app-name":
			_, _ = w.Write([]byte(`{"state":0,"code":50011,"message":"应用名称不可用"}`))
		default:
			_, _ = w.Write([]byte(`{"state":1,"code":0,"data":{"file_id":"1","file_name":"ok"}}`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// 1. http.Client.Timeout 到期（调用方 ctx 未取消）应映射为 ErrOpenAPIUnavailable 以触发双模降级。
	timeoutClient := NewClient(Config{
		APIBaseURL:      srv.URL,
		PassportBaseURL: srv.URL,
		QRCodeBaseURL:   srv.URL,
		HTTPClient:      &http.Client{Timeout: 30 * time.Millisecond},
		TokenSource:     newStubTokenSource("tok-1", 1),
	})
	if _, err := timeoutClient.UserInfo(context.Background()); !errors.Is(err, provider.ErrOpenAPIUnavailable) {
		t.Fatalf("expected http.Client.Timeout to map to ErrOpenAPIUnavailable, got %v", err)
	}

	// 2. 调用方自身取消 ctx 应返回 context.Canceled（不误判为 OpenAPI 宕机）。
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := timeoutClient.UserInfo(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller cancel to return context.Canceled, got %v", err)
	}

	// 3. 整型 state=1 可正常解码。
	normalClient := NewClient(Config{
		APIBaseURL:      srv.URL,
		PassportBaseURL: srv.URL,
		QRCodeBaseURL:   srv.URL,
		TokenSource:     newStubTokenSource("tok-1", 1),
	})
	if listing, err := normalClient.ListDir(context.Background(), "0", 0, 50); err != nil || listing == nil {
		t.Fatalf("expected integer state=1 to decode cleanly, got listing=%+v err=%v", listing, err)
	}

	// 4. 40199002 转为二维码过期 Status=-1，而非 ErrAuthExpired。
	qrRes, err := normalClient.QRCodeStatus(context.Background(), "uid-exp", 1700000000, "sig")
	if err != nil || qrRes.Status != -1 {
		t.Fatalf("expected 40199002 to return Status=-1, got res=%+v err=%v", qrRes, err)
	}

	// 5. passport 返回 state=0, code=0, message="" 不得漏判为成功。
	if _, err := normalClient.QRCodeStatus(context.Background(), "state0-empty", 1700000000, "sig"); err == nil {
		t.Fatalf("expected state=0 with empty message to return error")
	}

	// 6. 通用“非法参数请求”与“应用名称不可用”不得误判为 ErrInvalidName。
	for _, name := range []string{"bad-req", "app-name"} {
		_, err := normalClient.Mkdir(context.Background(), "0", name)
		if err == nil {
			t.Fatalf("expected error for %q", name)
		}
		if errors.Is(err, provider.ErrInvalidName) {
			t.Fatalf("case %q must NOT be misclassified as ErrInvalidName: %v", name, err)
		}
	}
}

func TestClient_ListDirLimitClampedAndExportDirUnsupported(t *testing.T) {
	var gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"state":true,"code":0,"count":0,"offset":0,"limit":1150,"data":[]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		APIBaseURL:  srv.URL,
		TokenSource: newStubTokenSource("tok-1", 1),
	})

	if client.Capabilities().ExportDir {
		t.Fatalf("openapi client must declare Capabilities().ExportDir=false")
	}
	if _, ok := any(client).(provider.DirTreeExporter); ok {
		t.Fatalf("openapi client must not implement provider.DirTreeExporter")
	}

	listing, err := client.ListDir(context.Background(), "0", 0, 9999)
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if gotLimit != "1150" || listing.Limit != provider.MaxListDirLimit {
		t.Fatalf("expected limit clamped to 1150, got query=%q listing.Limit=%d", gotLimit, listing.Limit)
	}
}
