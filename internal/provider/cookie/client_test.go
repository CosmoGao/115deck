package cookie

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

type staticCookieSource struct {
	cs CookieSet
}

func (s staticCookieSource) GetCookie(_ context.Context) (CookieSet, error) {
	return s.cs, nil
}

func TestClient_EncryptedUploadInitTriStateAndResume(t *testing.T) {
	tc, err := NewTransportCipher()
	if err != nil {
		t.Fatalf("NewTransportCipher: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/app/uploadinfo", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Cookie"), "UID=1001_A1_1") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"errno":0,"user_id":1001,"userkey":"mock-user-key"}`))
	})
	mux.HandleFunc("/4.0/initupload.php", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("k_ec") == "" {
			t.Fatalf("expected k_ec query parameter in encrypted mode")
		}
		rawBody, _ := io.ReadAll(r.Body)
		if len(rawBody)%aes.BlockSize != 0 {
			t.Fatalf("expected AES-aligned request body, got %d", len(rawBody))
		}
		block, _ := aes.NewCipher(tc.aesKey)
		plain := make([]byte, len(rawBody))
		cipher.NewCBCDecrypter(block, tc.aesIV).CryptBlocks(plain, rawBody)
		formStr := strings.TrimRight(string(plain), "\x00")
		vals, err := url.ParseQuery(formStr)
		if err != nil {
			t.Fatalf("parse decrypted form %q: %v", formStr, err)
		}
		if vals.Get("sig") == "" || vals.Get("token") == "" || vals.Get("preid") == "" {
			t.Fatalf("missing sig/token/preid in form: %v", vals)
		}

		var respJSON string
		switch vals.Get("filename") {
		case "rapid.iso":
			respJSON = `{"statuscode":0,"status":2,"pickcode":"pc-rapid","fileid":778899}`
		case "check.iso":
			respJSON = `{"statuscode":701,"status":7,"pickcode":"pc-check","sign_key":"sk-cookie","sign_check":"0-4095"}`
		case "oss.iso":
			if vals.Get("sign_key") != "sk-cookie" || vals.Get("sign_val") != "112233" {
				t.Fatalf("expected sign_key/sign_val, got %v", vals)
			}
			respJSON = `{"statuscode":0,"status":1,"pickcode":"pc-oss","bucket":"bkt-c","object":"obj/c","callback":{"callback":"{\"callbackUrl\":\"https://example.com/cb\",\"callbackBody\":\"sha=${sha1}\"}","callback_var":"{\"x:k\":\"v\"}"}}`
		default:
			t.Fatalf("unexpected filename %q", vals.Get("filename"))
		}
		_, _ = w.Write(encodeEncryptedResponseForTest(t, tc, []byte(respJSON)))
	})
	mux.HandleFunc("/3.0/gettoken.php", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"StatusCode":"200","AccessKeyId":"ck-ak","AccessKeySecret":"ck-sk","SecurityToken":"ck-sts","Expiration":"2026-06-01T18:00:00Z"}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		ProAPIBaseURL: srv.URL,
		UplbBaseURL:   srv.URL,
		Cipher:        tc,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "1001_A1_1", CID: "cid-demo", SEID: "seid-demo",
		}},
		Clock: func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) },
	})

	// 1. 秒传命中
	r1, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "42",
		FileName:  "rapid.iso",
		FileSize:  1024,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	if err != nil {
		t.Fatalf("rapid init failed: %v", err)
	}
	if r1.Status != provider.StatusRapidHit || r1.FileID != "778899" || r1.PickCode != "pc-rapid" {
		t.Fatalf("unexpected rapid result: %+v", r1)
	}

	// 2. 二次区间校验
	r2, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "42",
		FileName:  "check.iso",
		FileSize:  1048576,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	})
	if err != nil {
		t.Fatalf("sign_check init failed: %v", err)
	}
	if r2.Status != provider.StatusNeedSignCheck || r2.SignKey != "sk-cookie" || r2.SignRange == nil || r2.SignRange.Start != 0 || r2.SignRange.End != 4095 {
		t.Fatalf("unexpected sign_check result: %+v", r2)
	}

	// 3. OSS 上传凭证 + ${sha1} 占位符替换
	r3, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "42",
		FileName:  "oss.iso",
		FileSize:  1048576,
		FullSHA1:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PreSHA1:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		SignKey:   "sk-cookie",
		SignVal:   "112233",
	})
	if err != nil {
		t.Fatalf("oss init failed: %v", err)
	}
	if r3.Status != provider.StatusNeedOSSUpload || r3.OSS == nil {
		t.Fatalf("unexpected oss result: %+v", r3)
	}
	if !strings.Contains(r3.OSS.Callback, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA") {
		t.Fatalf("expected ${sha1} replaced in callback, got %s", r3.OSS.Callback)
	}
	if r3.OSS.Bucket != "bkt-c" || r3.OSS.STSAccessKeyID != "ck-ak" || r3.OSS.Endpoint != DefaultOSSEndpoint {
		t.Fatalf("unexpected oss params: %+v", r3.OSS)
	}

	// 4. 续签 STS
	resumed, err := client.UploadResumeToken(context.Background(), provider.ResumeTokenRequest{
		Bucket:    "bkt-c",
		ObjectKey: "obj/c",
		PickCode:  "pc-oss",
	})
	if err != nil || resumed.OSS.STSSecurityToken != "ck-sts" || resumed.OSS.Bucket != "bkt-c" {
		t.Fatalf("unexpected resume token result: %+v err=%v", resumed, err)
	}
}

func TestClient_UserInfoListDirMkdirQRAndErrors(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/1.0/alipaymini/1.0/token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"data":{"uid":"qr-1","time":1700000000,"sign":"sig-1","qrcode":"https://115.com/qr"}}`))
	})
	mux.HandleFunc("/get/status/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"data":{"status":2,"msg":"confirmed"}}`))
	})
	mux.HandleFunc("/app/1.0/alipaymini/1.0/login/qrcode", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":1,"data":{"cookie":{"UID":"2002_A1_9","CID":"cid-2","SEID":"seid-2","KID":"kid-2"}}}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ac") == "nav" {
			_, _ = w.Write([]byte(`{"state":true,"data":{"user_id":2002,"user_name":"family"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/files/index_info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"data":{"space_info":{"all_total":{"size":5000},"all_use":{"size":1000}}}}`))
	})
	mux.HandleFunc("/files", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"state":true,"count":2,"offset":0,"limit":100,"data":[{"fid":"","cid":"300","pid":"0","n":"Photos","s":0,"sha":"","pc":"pc-d","te":1700000000},{"fid":"301","cid":"0","pid":"0","n":"a.jpg","s":512,"sha":"deadbeef","pc":"pc-f","t":"1700000200"}]}`))
	})
	mux.HandleFunc("/files/add", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("cname") {
		case "rate":
			w.WriteHeader(http.StatusMethodNotAllowed)
		case "captcha":
			_, _ = w.Write([]byte(`{"state":false,"errno":911,"error":"captcha"}`))
		case "expired":
			_, _ = w.Write([]byte(`{"state":false,"errno":99,"error":"not login"}`))
		default:
			_, _ = w.Write([]byte(`{"state":true,"cid":"400","cname":"Sub"}`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		QRCodeBaseURL:   srv.URL,
		PassportBaseURL: srv.URL,
		WebAPIBaseURL:   srv.URL,
		MyBaseURL:       srv.URL,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "2002_A1_9", CID: "cid-2", SEID: "seid-2",
		}},
	})

	if _, err := client.StartQRCode(context.Background(), "web"); err == nil {
		t.Fatalf("expected unsupported non-independent channel 'web' to fail")
	}
	qr, err := client.StartQRCode(context.Background(), "alipaymini")
	if err != nil || qr.UID != "qr-1" {
		t.Fatalf("StartQRCode failed: %+v err=%v", qr, err)
	}
	poll, err := client.PollQRCode(context.Background(), qr.UID, qr.Time, qr.Sign)
	if err != nil || poll.Status != 2 {
		t.Fatalf("PollQRCode failed: %+v err=%v", poll, err)
	}
	cs, err := client.ExchangeQRCode(context.Background(), "alipaymini", qr.UID)
	if err != nil || cs.UID != "2002_A1_9" || cs.KID != "kid-2" {
		t.Fatalf("ExchangeQRCode failed: %+v err=%v", cs, err)
	}

	info, err := client.UserInfo(context.Background())
	if err != nil || info.UserID != "2002" || info.SpaceTotal != 5000 || info.SpaceUsed != 1000 {
		t.Fatalf("UserInfo failed: %+v err=%v", info, err)
	}

	list, err := client.ListDir(context.Background(), "0", 0, 100)
	if err != nil || len(list.Entries) != 2 || !list.Entries[0].IsDir || list.Entries[0].FileID != "300" || list.Entries[1].SHA1 != "DEADBEEF" {
		t.Fatalf("ListDir failed: %+v err=%v", list, err)
	}

	dir, err := client.Mkdir(context.Background(), "0", "Sub")
	if err != nil || dir.CID != "400" {
		t.Fatalf("Mkdir failed: %+v err=%v", dir, err)
	}

	if _, err := client.Mkdir(context.Background(), "0", "rate"); !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if _, err := client.Mkdir(context.Background(), "0", "captcha"); !errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("expected ErrCaptchaRequired, got %v", err)
	}
	if _, err := client.Mkdir(context.Background(), "0", "expired"); !errors.Is(err, provider.ErrAuthExpired) {
		t.Fatalf("expected ErrAuthExpired, got %v", err)
	}
}

func TestClient_UploadInitCallbackArrayUnknownStatusAndNoHTMLEscape(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/app/uploadinfo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errno":0,"user_id":1001,"userkey":"mock-user-key"}`))
	})
	mux.HandleFunc("/4.0/initupload.php", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("filename") {
		case "rapid-empty-cb.bin":
			// 模拟 115 PHP 服务端在秒传时返回 "callback": []。
			_, _ = w.Write([]byte(`{"statuscode":0,"status":2,"pickcode":"pc-arr","fileid":1122,"callback":[]}`))
		case "check-empty-cb.bin":
			_, _ = w.Write([]byte(`{"statuscode":701,"status":7,"pickcode":"pc-chk","sign_key":"sk","sign_check":"0-1023","callback":[]}`))
		case "oss-ampersand.bin":
			_, _ = w.Write([]byte(`{"statuscode":0,"status":1,"pickcode":"pc-amp","bucket":"bkt","object":"obj/k","callback":{"callback":"{\"callbackUrl\":\"https://example.com/cb\",\"callbackBody\":\"uid=1&sha1=${sha1}&pick=${x:pc}&target=U_1_0\"}","callback_var":"{\"x:pc\":\"v\"}"}}`))
		case "unknown-bool-status.bin":
			_, _ = w.Write([]byte(`{"statuscode":0,"status":false,"statusmsg":"temporary upload rejection"}`))
		default:
			_, _ = w.Write([]byte(`{"statuscode":0,"status":9,"statusmsg":"unknown upload state"}`))
		}
	})
	mux.HandleFunc("/3.0/gettoken.php", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"StatusCode":"200","AccessKeyId":"ak","AccessKeySecret":"sk","SecurityToken":"sts","Expiration":"2026-06-01T18:00:00Z"}`))
	})
	mux.HandleFunc("/files/add", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.Form.Get("cname") {
		case "sign-fail":
			_, _ = w.Write([]byte(`{"state":false,"errno":50020,"error":"签名验证失败"}`))
		case "bad-req":
			_, _ = w.Write([]byte(`{"state":false,"errno":50021,"error":"非法请求"}`))
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(Config{
		ProAPIBaseURL:       srv.URL,
		UplbBaseURL:         srv.URL,
		WebAPIBaseURL:       srv.URL,
		DisableUploadCrypto: true,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "1001_A1_1", CID: "cid", SEID: "seid",
		}},
	})

	// 1. callback: [] 在 status=2 与 status=7 均应正常解析。
	r1, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "0", FileName: "rapid-empty-cb.bin", FileSize: 10, FullSHA1: "aabbcc",
	})
	if err != nil || r1.Status != provider.StatusRapidHit || r1.FileID != "1122" {
		t.Fatalf("rapid with callback:[] failed: %+v err=%v", r1, err)
	}
	r2, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "0", FileName: "check-empty-cb.bin", FileSize: 2048, FullSHA1: "aabbcc",
	})
	if err != nil || r2.Status != provider.StatusNeedSignCheck || r2.SignRange.End != 1023 {
		t.Fatalf("sign_check with callback:[] failed: %+v err=%v", r2, err)
	}

	// 2. callbackBody 中的 & 严禁被 HTML 转义为 \u0026。
	r3, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
		ParentCID: "0", FileName: "oss-ampersand.bin", FileSize: 2048, FullSHA1: "deadbeef",
	})
	if err != nil || r3.OSS == nil {
		t.Fatalf("oss with & callback failed: %+v err=%v", r3, err)
	}
	if strings.Contains(r3.OSS.Callback, `\u0026`) {
		t.Fatalf("callbackBody must NOT HTML-escape '&' to \\u0026, got %s", r3.OSS.Callback)
	}
	if !strings.Contains(r3.OSS.Callback, "uid=1&sha1=DEADBEEF&pick=${x:pc}&target=U_1_0") {
		t.Fatalf("unexpected replaced callbackBody: %s", r3.OSS.Callback)
	}

	// 3. status=false / 未知 status 不得误报 ErrAuthExpired。
	for _, fn := range []string{"unknown-bool-status.bin", "unknown-9.bin"} {
		_, err := client.UploadInit(context.Background(), provider.UploadInitRequest{
			ParentCID: "0", FileName: fn, FileSize: 100, FullSHA1: "aabb",
		})
		if err == nil {
			t.Fatalf("expected error for %s", fn)
		}
		if errors.Is(err, provider.ErrAuthExpired) {
			t.Fatalf("unknown upload status %s must NOT map to ErrAuthExpired: %v", fn, err)
		}
	}

	// 4. 通用“签名验证失败”/“非法请求”不得误判为 ErrCaptchaRequired / ErrInvalidName。
	if _, err := client.Mkdir(context.Background(), "0", "sign-fail"); err == nil || errors.Is(err, provider.ErrCaptchaRequired) {
		t.Fatalf("签名验证失败 must NOT map to ErrCaptchaRequired: %v", err)
	}
	if _, err := client.Mkdir(context.Background(), "0", "bad-req"); err == nil || errors.Is(err, provider.ErrInvalidName) {
		t.Fatalf("非法请求 must NOT map to ErrInvalidName: %v", err)
	}
}

func TestClient_ListDirLimitClampedToMax1150(t *testing.T) {
	var gotLimit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotLimit = r.URL.Query().Get("limit")
		_, _ = w.Write([]byte(`{"state":true,"count":0,"offset":0,"limit":1150,"data":[]}`))
	}))
	defer srv.Close()

	client := NewClient(Config{
		WebAPIBaseURL: srv.URL,
		CookieSource: staticCookieSource{cs: CookieSet{
			UID: "1001_A1_1", CID: "cid", SEID: "seid",
		}},
	})
	if !client.Capabilities().ExportDir {
		t.Fatalf("cookie client must declare Capabilities().ExportDir=true")
	}

	listing, err := client.ListDir(context.Background(), "0", 0, 5000)
	if err != nil {
		t.Fatalf("ListDir failed: %v", err)
	}
	if gotLimit != "1150" || listing.Limit != provider.MaxListDirLimit {
		t.Fatalf("expected limit clamped to 1150, got query=%q listing.Limit=%d", gotLimit, listing.Limit)
	}
}
