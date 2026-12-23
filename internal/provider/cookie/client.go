package cookie

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
)

const (
	DefaultQRCodeBaseURL   = "https://qrcodeapi.115.com"
	DefaultPassportBaseURL = "https://passportapi.115.com"
	DefaultWebAPIBaseURL   = "https://webapi.115.com"
	DefaultMyBaseURL       = "https://my.115.com"
	DefaultProAPIBaseURL   = "https://proapi.115.com"
	DefaultUplbBaseURL     = "https://uplb.115.com"
	DefaultWebBaseURL      = "https://115.com"
	DefaultOSSEndpoint     = "https://oss-cn-shenzhen.aliyuncs.com"
	DefaultAppVersion      = "27.0.5.7"
	DefaultUserAgent       = "Mozilla/5.0 115Browser/27.0.5.7"

	// 115 uplb v4.0 协议公开令牌盐值（非用户密钥）。
	uplbTokenSalt = "Qclm8MGWUv59TnrR0XPg"
)

// CookieSet 表示解密后的 115 独立端 Cookie 凭据。
type CookieSet struct {
	UID           string `json:"uid"`
	CID           string `json:"cid"`
	SEID          string `json:"seid"`
	KID           string `json:"kid,omitempty"`
	ClientChannel string `json:"client_channel,omitempty"`
}

// HeaderValue 生成 HTTP Cookie 请求头值。
func (c CookieSet) HeaderValue() string {
	parts := make([]string, 0, 4)
	if c.UID != "" {
		parts = append(parts, "UID="+c.UID)
	}
	if c.CID != "" {
		parts = append(parts, "CID="+c.CID)
	}
	if c.SEID != "" {
		parts = append(parts, "SEID="+c.SEID)
	}
	if c.KID != "" {
		parts = append(parts, "KID="+c.KID)
	}
	return strings.Join(parts, "; ")
}

// CookieSource 为 Cookie 协议适配器按需读取当前账号的解密 Cookie 凭据。
type CookieSource interface {
	GetCookie(ctx context.Context) (CookieSet, error)
}

// QRCodeStartResult 为独立端扫码发起响应。
type QRCodeStartResult struct {
	UID    string `json:"uid"`
	Time   int64  `json:"time"`
	Sign   string `json:"sign"`
	QRCode string `json:"qrcode"`
}

// QRCodePollResult 为独立端扫码状态轮询响应。
type QRCodePollResult struct {
	Status  int    `json:"status"`
	Message string `json:"msg"`
	Version string `json:"version"`
}

// Config 配置 115 独立端 Cookie 协议适配器。
type Config struct {
	QRCodeBaseURL         string
	PassportBaseURL       string
	WebAPIBaseURL         string
	MyBaseURL             string
	ProAPIBaseURL         string
	UplbBaseURL           string
	WebBaseURL            string
	DefaultOSSEndpoint    string
	AppVersion            string
	UserAgent             string
	HTTPClient            *http.Client
	CookieSource          CookieSource
	DisableUploadCrypto   bool
	DisableDownloadCrypto bool
	UseWebAPIDownload     bool
	Cipher                *TransportCipher
	M115Cipher            *M115Cipher
	Clock                 func() time.Time
}

type uploadUserInfo struct {
	cookieUID string
	userID    string
	userKey   string
	userHash  string
}

// Client 实现 115 独立端扫码认证接口与完整 CloudProvider 原子能力及 v0.2/v0.3 协议扩展。
type Client struct {
	qrcodeBaseURL         string
	passportBaseURL       string
	webapiBaseURL         string
	myBaseURL             string
	proapiBaseURL         string
	uplbBaseURL           string
	webBaseURL            string
	defaultOSSEndpoint    string
	appVersion            string
	userAgent             string
	httpClient            *http.Client
	cookieSource          CookieSource
	disableCrypto         bool
	disableDownloadCrypto bool
	useWebAPIDownload     bool
	now                   func() time.Time

	cipherOnce sync.Once
	cipher     *TransportCipher
	cipherErr  error

	m115Once   sync.Once
	m115Cipher *M115Cipher
	m115Err    error

	uploadMu   sync.Mutex
	uploadInfo *uploadUserInfo
}

// NewClient 创建纯 Go 115 独立端 Cookie 协议适配器（构造过程零网络调用）。
func NewClient(cfg Config) *Client {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	c := &Client{
		qrcodeBaseURL:         fallbackURL(cfg.QRCodeBaseURL, DefaultQRCodeBaseURL),
		passportBaseURL:       fallbackURL(cfg.PassportBaseURL, DefaultPassportBaseURL),
		webapiBaseURL:         fallbackURL(cfg.WebAPIBaseURL, DefaultWebAPIBaseURL),
		myBaseURL:             fallbackURL(cfg.MyBaseURL, DefaultMyBaseURL),
		proapiBaseURL:         fallbackURL(cfg.ProAPIBaseURL, DefaultProAPIBaseURL),
		uplbBaseURL:           fallbackURL(cfg.UplbBaseURL, DefaultUplbBaseURL),
		webBaseURL:            fallbackURL(cfg.WebBaseURL, DefaultWebBaseURL),
		defaultOSSEndpoint:    fallbackURL(cfg.DefaultOSSEndpoint, DefaultOSSEndpoint),
		appVersion:            fallbackStr(cfg.AppVersion, DefaultAppVersion),
		userAgent:             fallbackStr(cfg.UserAgent, DefaultUserAgent),
		httpClient:            hc,
		cookieSource:          cfg.CookieSource,
		disableCrypto:         cfg.DisableUploadCrypto,
		disableDownloadCrypto: cfg.DisableDownloadCrypto,
		useWebAPIDownload:     cfg.UseWebAPIDownload,
		cipher:                cfg.Cipher,
		m115Cipher:            cfg.M115Cipher,
		now:                   clock,
	}
	return c
}

// Capabilities 声明 Cookie 通道能力集合（支持 export_dir、download_url 与 offline_task）。
func (c *Client) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel:         provider.ChannelCookie,
		UserInfo:        true,
		ListDir:         true,
		Mkdir:           true,
		UploadInit:      true,
		UploadSignCheck: true,
		UploadOSS:       true,
		UploadResume:    true,
		ExportDir:       true,
		DownloadURL:     true,
		OfflineTask:     true,
		FileInfo:        true,
		Rename:          true,
		Move:            true,
		Recycle:         true,
		RecycleList:     true,
		RecycleRevert:   true,
	}
}

// StartQRCode 发起独立端（alipaymini/wechatmini/tv/qandroid）二维码登录会话。
func (c *Client) StartQRCode(ctx context.Context, channel string) (*QRCodeStartResult, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if !isSupportedIndependentChannel(ch) {
		return nil, fmt.Errorf("unsupported independent client channel %q", channel)
	}

	endpoint := fmt.Sprintf("%s/api/1.0/%s/1.0/token", c.qrcodeBaseURL, ch)
	body, status, retryAfter, err := c.execHTTP(ctx, "qrcodeStart", http.MethodGet, endpoint, nil, nil, "", "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("qrcodeStart", status, retryAfter); err != nil {
		return nil, err
	}

	var env struct {
		State   flexInt64       `json:"state"`
		Code    int64           `json:"code"`
		Errno   int64           `json:"errno"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("cookie qrcodeStart decode json: %w", err)
	}
	if env.State == 0 {
		return nil, mapCookieBusinessError("qrcodeStart", status, nonZero(env.Code, env.Errno), nonEmpty(env.Message, env.Error))
	}

	var raw struct {
		UID    string `json:"uid"`
		Time   int64  `json:"time"`
		Sign   string `json:"sign"`
		QRCode string `json:"qrcode"`
	}
	if err := json.Unmarshal(env.Data, &raw); err != nil {
		return nil, fmt.Errorf("cookie qrcodeStart decode data: %w", err)
	}
	if raw.QRCode == "" && raw.UID != "" {
		raw.QRCode = fmt.Sprintf("%s/api/1.0/web/1.0/qrcode?qrfrom=1&client=0&uid=%s", c.qrcodeBaseURL, url.QueryEscape(raw.UID))
	}
	return &QRCodeStartResult{
		UID:    raw.UID,
		Time:   raw.Time,
		Sign:   raw.Sign,
		QRCode: raw.QRCode,
	}, nil
}

// PollQRCode 轮询独立端扫码登录状态。
func (c *Client) PollQRCode(ctx context.Context, uid string, ts int64, sign string) (*QRCodePollResult, error) {
	query := url.Values{}
	query.Set("uid", uid)
	query.Set("time", strconv.FormatInt(ts, 10))
	query.Set("sign", sign)
	query.Set("_", strconv.FormatInt(c.now().UnixMilli(), 10))

	body, status, retryAfter, err := c.execHTTP(ctx, "qrcodePoll", http.MethodGet, c.qrcodeBaseURL+"/get/status/", query, nil, "", "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("qrcodePoll", status, retryAfter); err != nil {
		return nil, err
	}

	var env struct {
		State   flexInt64       `json:"state"`
		Code    int64           `json:"code"`
		Errno   int64           `json:"errno"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("cookie qrcodePoll decode json: %w", err)
	}
	if env.State == 0 {
		code := nonZero(env.Code, env.Errno)
		// 40199002 表示二维码已过期，按统一状态 -1 返回给上层状态机。
		if code == 40199002 {
			return &QRCodePollResult{Status: -1, Message: nonEmpty(env.Message, env.Error)}, nil
		}
		return nil, mapCookieBusinessError("qrcodePoll", status, code, nonEmpty(env.Message, env.Error))
	}

	var out QRCodePollResult
	if len(bytes.TrimSpace(env.Data)) > 0 && string(bytes.TrimSpace(env.Data)) != "null" {
		if err := json.Unmarshal(env.Data, &out); err != nil {
			return nil, fmt.Errorf("cookie qrcodePoll decode data: %w", err)
		}
	}
	return &out, nil
}

// ExchangeQRCode 使用已确认的 uid 向指定独立端换取 Cookie 凭据。
func (c *Client) ExchangeQRCode(ctx context.Context, channel, uid string) (*CookieSet, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	if !isSupportedIndependentChannel(ch) {
		return nil, fmt.Errorf("unsupported independent client channel %q", channel)
	}
	form := url.Values{}
	form.Set("account", uid)
	form.Set("app", ch)

	endpoint := fmt.Sprintf("%s/app/1.0/%s/1.0/login/qrcode", c.passportBaseURL, ch)
	body, status, retryAfter, err := c.execHTTP(ctx, "qrcodeExchange", http.MethodPost, endpoint, nil, form, "", "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("qrcodeExchange", status, retryAfter); err != nil {
		return nil, err
	}

	var env struct {
		State   flexInt64       `json:"state"`
		Code    int64           `json:"code"`
		Errno   int64           `json:"errno"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("cookie qrcodeExchange decode json: %w", err)
	}
	if env.State == 0 {
		return nil, mapCookieBusinessError("qrcodeExchange", status, nonZero(env.Code, env.Errno), nonEmpty(env.Message, env.Error))
	}

	var payload struct {
		Cookie struct {
			UID  string `json:"UID"`
			CID  string `json:"CID"`
			SEID string `json:"SEID"`
			KID  string `json:"KID"`
		} `json:"cookie"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil {
		return nil, fmt.Errorf("cookie qrcodeExchange decode data: %w", err)
	}
	if payload.Cookie.UID == "" || payload.Cookie.CID == "" || payload.Cookie.SEID == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrAuthExpired,
			Channel:   provider.ChannelCookie,
			Operation: "qrcodeExchange",
			Message:   "incomplete cookie set returned by upstream",
		}
	}
	return &CookieSet{
		UID:           payload.Cookie.UID,
		CID:           payload.Cookie.CID,
		SEID:          payload.Cookie.SEID,
		KID:           payload.Cookie.KID,
		ClientChannel: ch,
	}, nil
}

// UserInfo 通过 my.115.com 与 webapi.115.com 查询用户信息与空间配额。
func (c *Client) UserInfo(ctx context.Context) (*provider.UserInfo, error) {
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}

	var nav struct {
		UserID   flexString `json:"user_id"`
		UserName string     `json:"user_name"`
	}
	if err := c.doCookieJSON(ctx, "userInfo", http.MethodGet, c.myBaseURL+"/?ct=ajax&ac=nav", nil, nil, cookieHeader, true, &nav); err != nil {
		return nil, err
	}

	var idx struct {
		SpaceInfo struct {
			AllTotal struct {
				Size flexInt64 `json:"size"`
			} `json:"all_total"`
			AllUse struct {
				Size flexInt64 `json:"size"`
			} `json:"all_use"`
		} `json:"space_info"`
	}
	if err := c.doCookieJSON(ctx, "indexInfo", http.MethodGet, c.webapiBaseURL+"/files/index_info", nil, nil, cookieHeader, true, &idx); err != nil {
		return nil, err
	}

	return &provider.UserInfo{
		UserID:      string(nav.UserID),
		UserName:    nav.UserName,
		SpaceTotal:  int64(idx.SpaceInfo.AllTotal.Size),
		SpaceUsed:   int64(idx.SpaceInfo.AllUse.Size),
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

func listDirQuery(cid string, offset, limit int64) url.Values {
	query := url.Values{}
	query.Set("format", "json")
	query.Set("aid", "1")
	query.Set("cid", cid)
	query.Set("show_dir", "1")
	query.Set("fc_mix", "0")
	query.Set("o", "user_ptime")
	query.Set("asc", "0")
	query.Set("offset", strconv.FormatInt(offset, 10))
	query.Set("limit", strconv.FormatInt(limit, 10))
	return query
}

// ListDir 分页列举指定目录内容。
func (c *Client) ListDir(ctx context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cid) == "" {
		cid = "0"
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > provider.MaxListDirLimit {
		limit = provider.MaxListDirLimit
	}

	query := listDirQuery(cid, offset, limit)

	var raw struct {
		Count  int64     `json:"count"`
		Offset int64     `json:"offset"`
		Limit  flexInt64 `json:"limit"`
		Data   []struct {
			FID flexString `json:"fid"`
			CID flexString `json:"cid"`
			PID flexString `json:"pid"`
			N   string     `json:"n"`
			S   flexInt64  `json:"s"`
			SHA string     `json:"sha"`
			PC  string     `json:"pc"`
			TE  flexInt64  `json:"te"`
			T   flexString `json:"t"`
		} `json:"data"`
	}
	if err := c.doCookieJSON(ctx, "listDir", http.MethodGet, c.webapiBaseURL+"/files", query, nil, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	entries := make([]provider.DirEntry, 0, len(raw.Data))
	for _, item := range raw.Data {
		isDir := string(item.FID) == ""
		fileID := string(item.FID)
		parentCID := string(item.CID)
		if isDir {
			fileID = string(item.CID)
			parentCID = string(item.PID)
		}
		var updated time.Time
		if int64(item.TE) > 0 {
			updated = time.Unix(int64(item.TE), 0).UTC()
		} else if ts, err := strconv.ParseInt(string(item.T), 10, 64); err == nil && ts > 0 {
			updated = time.Unix(ts, 0).UTC()
		}
		entries = append(entries, provider.DirEntry{
			FileID:    fileID,
			ParentCID: parentCID,
			Name:      item.N,
			IsDir:     isDir,
			Size:      int64(item.S),
			SHA1:      strings.ToUpper(strings.TrimSpace(item.SHA)),
			PickCode:  item.PC,
			UpdatedAt: updated,
		})
	}

	effLimit := int64(raw.Limit)
	if effLimit <= 0 {
		effLimit = limit
	}
	hasMore := offset+int64(len(entries)) < raw.Count

	return &provider.DirListing{
		CID:         cid,
		Entries:     entries,
		Total:       raw.Count,
		Offset:      offset,
		Limit:       effLimit,
		HasMore:     hasMore,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

// Mkdir 在 parentCID 下创建子目录。
func (c *Client) Mkdir(ctx context.Context, parentCID, name string) (*provider.MkdirResult, error) {
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(parentCID) == "" {
		parentCID = "0"
	}
	if strings.TrimSpace(name) == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrInvalidName,
			Channel:   provider.ChannelCookie,
			Operation: "mkdir",
			Message:   "directory name must not be empty",
		}
	}

	form := url.Values{}
	form.Set("pid", parentCID)
	form.Set("cname", name)

	var raw struct {
		CID    flexString `json:"cid"`
		FileID flexString `json:"file_id"`
		CName  string     `json:"cname"`
	}
	if err := c.doCookieJSON(ctx, "mkdir", http.MethodPost, c.webapiBaseURL+"/files/add", nil, form, cookieHeader, false, &raw); err != nil {
		return nil, err
	}
	cid := string(raw.CID)
	if cid == "" {
		cid = string(raw.FileID)
	}
	dirName := raw.CName
	if dirName == "" {
		dirName = name
	}
	return &provider.MkdirResult{
		CID:         cid,
		Name:        dirName,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

// UploadInit 调用 uplb.115.com/4.0/initupload.php 完成秒传初始化、二次区间校验与 OSS STS/Callback 提取。
func (c *Client) UploadInit(ctx context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	cs, cookieHeader, err := c.cookieCredentials(ctx)
	if err != nil {
		return nil, err
	}
	upInfo, err := c.ensureUploadInfo(ctx, cs.UID, cookieHeader)
	if err != nil {
		return nil, err
	}

	parentCID := strings.TrimSpace(req.ParentCID)
	if parentCID == "" {
		parentCID = "0"
	}
	target := formatTarget(parentCID)
	fileSHA1 := strings.ToUpper(strings.TrimSpace(req.FullSHA1))
	preSHA1 := strings.ToUpper(strings.TrimSpace(req.PreSHA1))
	signVal := strings.ToUpper(strings.TrimSpace(req.SignVal))
	tsMs := c.now().UnixMilli()

	sig := calcUploadSignature(upInfo.userID, upInfo.userKey, fileSHA1, target)
	tok := calcUploadToken(c.appVersion, upInfo.userID, upInfo.userHash, fileSHA1, req.FileSize, req.SignKey, signVal, tsMs)

	form := url.Values{}
	form.Set("appid", "0")
	form.Set("appversion", c.appVersion)
	form.Set("userid", upInfo.userID)
	form.Set("filename", req.FileName)
	form.Set("filesize", strconv.FormatInt(req.FileSize, 10))
	form.Set("fileid", fileSHA1)
	if preSHA1 != "" {
		form.Set("preid", preSHA1)
	}
	form.Set("target", target)
	form.Set("sig", sig)
	form.Set("t", strconv.FormatInt(tsMs, 10))
	form.Set("token", tok)
	if req.SignKey != "" && signVal != "" {
		form.Set("sign_key", req.SignKey)
		form.Set("sign_val", signVal)
	}

	endpoint := c.uplbBaseURL + "/4.0/initupload.php"
	var query url.Values
	var rawBody []byte
	var contentType string
	var tc *TransportCipher

	if !c.disableCrypto {
		tc, err = c.getCipher()
		if err != nil {
			return nil, fmt.Errorf("cookie uploadInit init transport cipher: %w", err)
		}
		kEC, err := tc.EncodeToken(tsMs)
		if err != nil {
			return nil, err
		}
		query = url.Values{}
		query.Set("k_ec", kEC)
		rawBody, err = tc.EncryptRequest([]byte(form.Encode()))
		if err != nil {
			return nil, err
		}
		contentType = "application/x-www-form-urlencoded"
	} else {
		rawBody = []byte(form.Encode())
		contentType = "application/x-www-form-urlencoded"
	}

	respBytes, status, retryAfter, err := c.execHTTPBytes(ctx, "uploadInit", http.MethodPost, endpoint, query, rawBody, contentType, cookieHeader)
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("uploadInit", status, retryAfter); err != nil {
		return nil, err
	}

	jsonBytes := respBytes
	if !c.disableCrypto {
		jsonBytes, err = tc.DecryptResponse(respBytes)
		if err != nil {
			// 若服务端返回未加密 JSON 错误体（如认证失效/限流），尝试按明文 JSON 诊断错误。
			if fallbackErr := tryDecodeCookieError("uploadInit", status, respBytes); fallbackErr != nil {
				return nil, fallbackErr
			}
			return nil, fmt.Errorf("cookie uploadInit decrypt response: %w", err)
		}
	}

	var parsed struct {
		StatusCode int64               `json:"statuscode"`
		StatusMsg  string              `json:"statusmsg"`
		Status     flexInt64           `json:"status"`
		PickCode   string              `json:"pickcode"`
		FileID     flexString          `json:"fileid"`
		SignKey    string              `json:"sign_key"`
		SignCheck  string              `json:"sign_check"`
		Bucket     string              `json:"bucket"`
		Object     string              `json:"object"`
		Callback   callbackOrEmptyList `json:"callback"`
	}
	if err := json.Unmarshal(jsonBytes, &parsed); err != nil {
		return nil, fmt.Errorf("cookie uploadInit decode json: %w", err)
	}
	// 115 uplb v4.0 中 statuscode=701 伴随 status=7 表示需要二次区间校验，非错误。
	if parsed.StatusCode != 0 && parsed.StatusCode != 701 {
		return nil, mapCookieBusinessError("uploadInit", status, parsed.StatusCode, parsed.StatusMsg)
	}

	switch int64(parsed.Status) {
	case 2:
		return &provider.UploadInitResult{
			Status:      provider.StatusRapidHit,
			FileID:      string(parsed.FileID),
			PickCode:    parsed.PickCode,
			ChannelUsed: provider.ChannelCookie,
		}, nil
	case 7:
		rng, err := provider.ParseSignCheckRange(parsed.SignCheck)
		if err != nil {
			return nil, fmt.Errorf("cookie uploadInit parse sign_check: %w", err)
		}
		return &provider.UploadInitResult{
			Status:      provider.StatusNeedSignCheck,
			PickCode:    parsed.PickCode,
			SignKey:     parsed.SignKey,
			SignCheck:   parsed.SignCheck,
			SignRange:   &rng,
			ChannelUsed: provider.ChannelCookie,
		}, nil
	case 1:
		sts, err := c.fetchUploadToken(ctx, cookieHeader)
		if err != nil {
			return nil, err
		}
		cb := replaceCallbackSHA1(parsed.Callback.Callback, fileSHA1)
		return &provider.UploadInitResult{
			Status:   provider.StatusNeedOSSUpload,
			PickCode: parsed.PickCode,
			OSS: &provider.OSSUploadParams{
				Bucket:             parsed.Bucket,
				ObjectKey:          parsed.Object,
				Endpoint:           sts.Endpoint,
				STSAccessKeyID:     sts.AccessKeyID,
				STSAccessKeySecret: sts.AccessKeySecret,
				STSSecurityToken:   sts.SecurityToken,
				STSExpiration:      sts.Expiration,
				Callback:           cb,
				CallbackVar:        parsed.Callback.CallbackVar,
				PickCode:           parsed.PickCode,
			},
			ChannelUsed: provider.ChannelCookie,
		}, nil
	default:
		return nil, &provider.APIError{
			Channel:    provider.ChannelCookie,
			Operation:  "uploadInit",
			HTTPStatus: status,
			Code:       int64(parsed.Status),
			Message:    fmt.Sprintf("unexpected cookie initupload status %d: %s", int64(parsed.Status), parsed.StatusMsg),
		}
	}
}

// UploadResumeToken 为 Cookie 通道分片上传续签新的 OSS STS 凭证。
func (c *Client) UploadResumeToken(ctx context.Context, req provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}
	sts, err := c.fetchUploadToken(ctx, cookieHeader)
	if err != nil {
		return nil, err
	}
	return &provider.ResumeTokenResult{
		OSS: provider.OSSUploadParams{
			Bucket:             req.Bucket,
			ObjectKey:          req.ObjectKey,
			Endpoint:           sts.Endpoint,
			STSAccessKeyID:     sts.AccessKeyID,
			STSAccessKeySecret: sts.AccessKeySecret,
			STSSecurityToken:   sts.SecurityToken,
			STSExpiration:      sts.Expiration,
			Callback:           req.Callback,
			CallbackVar:        req.CallbackVar,
			PickCode:           req.PickCode,
		},
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

type stsToken struct {
	Endpoint        string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	Expiration      time.Time
}

func (c *Client) fetchUploadToken(ctx context.Context, cookieHeader string) (*stsToken, error) {
	body, status, retryAfter, err := c.execHTTP(ctx, "uploadGetToken", http.MethodGet, c.uplbBaseURL+"/3.0/gettoken.php", nil, nil, cookieHeader, "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("uploadGetToken", status, retryAfter); err != nil {
		return nil, err
	}

	var raw struct {
		StatusCode      flexString `json:"StatusCode"`
		AccessKeyID     string     `json:"AccessKeyId"`
		AccessKeySecret string     `json:"AccessKeySecret"`
		SecurityToken   string     `json:"SecurityToken"`
		Expiration      string     `json:"Expiration"`
		Endpoint        string     `json:"endpoint"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("cookie uploadGetToken decode json: %w", err)
	}
	if string(raw.StatusCode) != "" && string(raw.StatusCode) != "200" {
		return nil, &provider.APIError{
			Sentinel:   provider.ErrAuthExpired,
			Channel:    provider.ChannelCookie,
			Operation:  "uploadGetToken",
			HTTPStatus: status,
			Message:    fmt.Sprintf("unexpected gettoken StatusCode %q", string(raw.StatusCode)),
		}
	}
	if raw.AccessKeyID == "" || raw.AccessKeySecret == "" || raw.SecurityToken == "" {
		return nil, &provider.APIError{
			Sentinel:   provider.ErrAuthExpired,
			Channel:    provider.ChannelCookie,
			Operation:  "uploadGetToken",
			HTTPStatus: status,
			Message:    "empty OSS STS token returned",
		}
	}

	var exp time.Time
	if strings.TrimSpace(raw.Expiration) != "" {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw.Expiration)); err == nil {
			exp = parsed.UTC()
		}
	}
	ep := strings.TrimSpace(raw.Endpoint)
	if ep == "" {
		ep = c.defaultOSSEndpoint
	}
	return &stsToken{
		Endpoint:        ep,
		AccessKeyID:     raw.AccessKeyID,
		AccessKeySecret: raw.AccessKeySecret,
		SecurityToken:   raw.SecurityToken,
		Expiration:      exp,
	}, nil
}

func (c *Client) ensureUploadInfo(ctx context.Context, cookieUID, cookieHeader string) (*uploadUserInfo, error) {
	c.uploadMu.Lock()
	if c.uploadInfo != nil && c.uploadInfo.cookieUID == cookieUID {
		cached := c.uploadInfo
		c.uploadMu.Unlock()
		return cached, nil
	}
	c.uploadMu.Unlock()

	var raw struct {
		UserID  flexString `json:"user_id"`
		UserKey string     `json:"userkey"`
	}
	if err := c.doCookieJSON(ctx, "uploadInfo", http.MethodGet, c.proapiBaseURL+"/app/uploadinfo", nil, nil, cookieHeader, false, &raw); err != nil {
		return nil, err
	}
	if string(raw.UserID) == "" || raw.UserKey == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrAuthExpired,
			Channel:   provider.ChannelCookie,
			Operation: "uploadInfo",
			Message:   "missing user_id or userkey from uploadinfo",
		}
	}
	h := md5.Sum([]byte(string(raw.UserID)))
	info := &uploadUserInfo{
		cookieUID: cookieUID,
		userID:    string(raw.UserID),
		userKey:   raw.UserKey,
		userHash:  hex.EncodeToString(h[:]),
	}

	c.uploadMu.Lock()
	c.uploadInfo = info
	c.uploadMu.Unlock()
	return info, nil
}

func (c *Client) getCipher() (*TransportCipher, error) {
	if c.cipher != nil {
		return c.cipher, nil
	}
	c.cipherOnce.Do(func() {
		c.cipher, c.cipherErr = NewTransportCipher()
	})
	return c.cipher, c.cipherErr
}

func (c *Client) cookieCredentials(ctx context.Context) (CookieSet, string, error) {
	if c.cookieSource == nil {
		return CookieSet{}, "", provider.ErrChannelNotConfigured
	}
	cs, err := c.cookieSource.GetCookie(ctx)
	if err != nil {
		return CookieSet{}, "", err
	}
	if cs.UID == "" || cs.CID == "" || cs.SEID == "" {
		return CookieSet{}, "", provider.ErrAuthExpired
	}
	return cs, cs.HeaderValue(), nil
}

func (c *Client) cookieHeader(ctx context.Context) (string, error) {
	_, header, err := c.cookieCredentials(ctx)
	return header, err
}

func (c *Client) doCookieJSON(ctx context.Context, op, method, endpoint string, query, form url.Values, cookieHeader string, extractData bool, dst any) error {
	body, status, retryAfter, err := c.execHTTP(ctx, op, method, endpoint, query, form, cookieHeader, "")
	if err != nil {
		return err
	}
	if err := mapCookieHTTPStatus(op, status, retryAfter); err != nil {
		return err
	}

	// 详情的缺失码和回收回执均需结合完整对象判断，交给 fileopswire 逐层核验。
	if op == "getFileInfo" || op == "getCategory" || op == "recycle" || op == "listRecycleBin" {
		if json.Unmarshal(body, dst) != nil {
			return provider.ErrInvalidFileResponse
		}
		return nil
	}
	var env struct {
		State   flexBool        `json:"state"`
		HasStat bool            `json:"-"`
		Errno   flexInt64       `json:"errno"`
		ErrNo   flexInt64       `json:"errNo"`
		ErrCode flexInt64       `json:"errcode"`
		Code    flexInt64       `json:"code"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
		ErrMsg  string          `json:"error_msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("cookie %s decode json: %w", op, err)
	}

	// 部分接口不带 state 字段（如 uploadinfo 仅带 errno=0）；存在 state=false 或非零错误码时按错误映射。
	errCode := nonZero(int64(env.Errno), int64(env.ErrNo), int64(env.ErrCode), int64(env.Code))
	errMsg := nonEmpty(env.Error, env.Message, env.ErrMsg)
	// 仅父目录路径探测允许自然排序错误回退。保留其他业务码和文本中的风控、认证错误。
	if op == "getDirPath" && env.ErrNo == 20130827 {
		errMsg = strings.Join([]string{env.Error, env.Message, env.ErrMsg}, " ")
		other := nonZero(int64(env.Errno), int64(env.ErrCode), int64(env.Code))
		if other != 0 {
			return mapCookieBusinessError(op, status, other, errMsg)
		}
		err := mapCookieBusinessError(op, status, errCode, errMsg)
		if provider.IsRiskTrigger(err) || provider.IsAuthExpired(err) {
			return err
		}
		return errDirectoryOrder
	}
	if (env.State.set && !env.State.val) || errCode != 0 {
		return mapCookieBusinessError(op, status, errCode, errMsg)
	}

	if dst != nil {
		if extractData {
			trimmed := bytes.TrimSpace(env.Data)
			if len(trimmed) > 0 && string(trimmed) != "null" {
				if err := json.Unmarshal(trimmed, dst); err != nil {
					return fmt.Errorf("cookie %s decode data: %w", op, err)
				}
			}
		} else {
			if err := json.Unmarshal(body, dst); err != nil {
				return fmt.Errorf("cookie %s decode body: %w", op, err)
			}
		}
	}
	return nil
}

func (c *Client) execHTTP(ctx context.Context, op, method, endpoint string, query, form url.Values, cookieHeader, contentType string) ([]byte, int, time.Duration, error) {
	var body []byte
	if len(form) > 0 {
		body = []byte(form.Encode())
		if contentType == "" {
			contentType = "application/x-www-form-urlencoded"
		}
	}
	return c.execHTTPBytes(ctx, op, method, endpoint, query, body, contentType, cookieHeader)
}

func (c *Client) execHTTPBytes(ctx context.Context, op, method, endpoint string, query url.Values, body []byte, contentType, cookieHeader string) ([]byte, int, time.Duration, error) {
	fullURL := endpoint
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(fullURL, "?") {
			sep = "&"
		}
		fullURL += sep + query.Encode()
	}

	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("cookie %s build request: %w", op, err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json, */*")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	client, err := fileopshttp.ClientForSend(ctx, c.httpClient)
	if err != nil {
		return nil, 0, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, 0, ctx.Err()
		}
		return nil, 0, 0, fmt.Errorf("cookie %s http error: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// 先处理响应头中的限流信号，避免截断或阻塞的响应体掩盖账号风控。
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, resp.StatusCode, retryAfter, mapCookieHTTPStatus(op, resp.StatusCode, retryAfter)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, resp.StatusCode, 0, ctx.Err()
		}
		return nil, resp.StatusCode, 0, fmt.Errorf("cookie %s read response: %w", op, readErr)
	}
	return raw, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

func mapCookieHTTPStatus(op string, status int, retryAfter time.Duration) error {
	switch {
	case status == http.StatusMethodNotAllowed || status == http.StatusTooManyRequests:
		return &provider.APIError{
			Sentinel:   provider.ErrRateLimited,
			Channel:    provider.ChannelCookie,
			Operation:  op,
			HTTPStatus: status,
			Message:    fmt.Sprintf("http %d rate limited", status),
			RetryAfter: retryAfter,
		}
	case status == http.StatusUnauthorized:
		return &provider.APIError{
			Sentinel:   provider.ErrAuthExpired,
			Channel:    provider.ChannelCookie,
			Operation:  op,
			HTTPStatus: status,
			Message:    "http 401 unauthorized",
		}
	case status >= 400:
		return &provider.APIError{
			Channel:    provider.ChannelCookie,
			Operation:  op,
			HTTPStatus: status,
			Message:    fmt.Sprintf("http %d upstream error", status),
		}
	default:
		return nil
	}
}

func mapCookieBusinessError(op string, httpStatus int, code int64, msg string) error {
	lower := strings.ToLower(msg)
	var sentinel error

	switch {
	case code == 99 || code == 990001 || code == 40101017 || code == 40101030 || code == 40101032 ||
		strings.Contains(lower, "not login") || strings.Contains(msg, "重新登录") || strings.Contains(msg, "未登录"):
		sentinel = provider.ErrAuthExpired
	case code == 911 || strings.Contains(lower, "captcha") || strings.Contains(msg, "验证码") || strings.Contains(msg, "安全验证") || strings.Contains(msg, "人机验证"):
		sentinel = provider.ErrCaptchaRequired
	case code == 405 || code == 429 || code == 700001 || strings.Contains(lower, "too many") || strings.Contains(msg, "频繁"):
		sentinel = provider.ErrRateLimited
	case code == 20004 || strings.Contains(lower, "already exist") || strings.Contains(msg, "已存在"):
		sentinel = provider.ErrNameConflict
	case code == 20003 || code == 20022 || strings.Contains(lower, "invalid name") || strings.Contains(lower, "file name") ||
		strings.Contains(msg, "文件名") || strings.Contains(msg, "目录名") || strings.Contains(msg, "名称非法") || strings.Contains(msg, "非法字符"):
		sentinel = provider.ErrInvalidName
	}

	return &provider.APIError{
		Sentinel:   sentinel,
		Channel:    provider.ChannelCookie,
		Operation:  op,
		HTTPStatus: httpStatus,
		Code:       code,
		Message:    msg,
	}
}

func tryDecodeCookieError(op string, httpStatus int, raw []byte) error {
	var env struct {
		StatusCode int64     `json:"statuscode"`
		StatusMsg  string    `json:"statusmsg"`
		Errno      flexInt64 `json:"errno"`
		Error      string    `json:"error"`
		Code       int64     `json:"code"`
		Message    string    `json:"message"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil
	}
	code := nonZero(env.StatusCode, int64(env.Errno), env.Code)
	msg := nonEmpty(env.StatusMsg, env.Error, env.Message)
	if code == 0 && msg == "" {
		return nil
	}
	return mapCookieBusinessError(op, httpStatus, code, msg)
}

func calcUploadSignature(userID, userKey, fileSHA1, target string) string {
	h1 := sha1.Sum([]byte(userID + fileSHA1 + target + "0"))
	inner := hex.EncodeToString(h1[:])
	h2 := sha1.Sum([]byte(userKey + inner + "000000"))
	return strings.ToUpper(hex.EncodeToString(h2[:]))
}

func calcUploadToken(appVer, userID, userHash, fileSHA1 string, fileSize int64, signKey, signVal string, tsMs int64) string {
	var b strings.Builder
	b.WriteString(uplbTokenSalt)
	b.WriteString(fileSHA1)
	b.WriteString(strconv.FormatInt(fileSize, 10))
	b.WriteString(signKey)
	b.WriteString(signVal)
	b.WriteString(userID)
	b.WriteString(strconv.FormatInt(tsMs, 10))
	b.WriteString(userHash)
	b.WriteString(appVer)
	sum := md5.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func replaceCallbackSHA1(rawCallback, fileSHA1 string) string {
	if rawCallback == "" || !strings.Contains(rawCallback, "${sha1}") {
		return rawCallback
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(rawCallback), &obj); err != nil {
		return strings.ReplaceAll(rawCallback, "${sha1}", fileSHA1)
	}
	if body, ok := obj["callbackBody"].(string); ok {
		obj["callbackBody"] = strings.ReplaceAll(body, "${sha1}", fileSHA1)
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		// 严禁 HTML 转义，防止将表单 callbackBody 中的 '&' 破坏为 '\u0026'。
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err == nil {
			return strings.TrimRight(buf.String(), "\n")
		}
	}
	return rawCallback
}

func isSupportedIndependentChannel(ch string) bool {
	switch ch {
	case "alipaymini", "wechatmini", "tv", "qandroid":
		return true
	default:
		return false
	}
}

func formatTarget(cid string) string {
	if strings.HasPrefix(cid, "U_1_") {
		return cid
	}
	return "U_1_" + cid
}

func fallbackURL(v, def string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(v), "/")
	if trimmed == "" {
		return def
	}
	return trimmed
}

func fallbackStr(v, def string) string {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return def
	}
	return trimmed
}

func nonZero(vals ...int64) int64 {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

func nonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseRetryAfter(val string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return err
	}
	*f = flexString(num.String())
	return nil
}

type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(iv)
			return nil
		}
		if fv, err := strconv.ParseFloat(s, 64); err == nil {
			*f = flexInt64(int64(fv))
			return nil
		}
		return fmt.Errorf("invalid integer string %q", s)
	}
	if trimmed[0] == 't' || trimmed[0] == 'f' {
		var b bool
		if err := json.Unmarshal(trimmed, &b); err != nil {
			return err
		}
		if b {
			*f = 1
		} else {
			*f = 0
		}
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return err
	}
	if iv, err := num.Int64(); err == nil {
		*f = flexInt64(iv)
		return nil
	}
	fv, err := num.Float64()
	if err != nil {
		return err
	}
	*f = flexInt64(int64(fv))
	return nil
}

type flexBool struct {
	set bool
	val bool
}

func (f *flexBool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	f.set = true
	switch string(trimmed) {
	case "true", "1", `"1"`, `"true"`:
		f.val = true
		return nil
	case "false", "0", `"0"`, `"false"`:
		f.val = false
		return nil
	default:
		return fmt.Errorf("invalid bool value %s", string(trimmed))
	}
}

type callbackOrEmptyList struct {
	Callback    string `json:"callback"`
	CallbackVar string `json:"callback_var"`
}

func (c *callbackOrEmptyList) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" || trimmed[0] == '[' {
		*c = callbackOrEmptyList{}
		return nil
	}
	type alias callbackOrEmptyList
	var out alias
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return err
	}
	*c = callbackOrEmptyList(out)
	return nil
}
