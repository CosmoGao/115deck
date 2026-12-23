package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
)

const (
	DefaultAPIBaseURL      = "https://proapi.115.com"
	DefaultPassportBaseURL = "https://passportapi.115.com"
	DefaultQRCodeBaseURL   = "https://qrcodeapi.115.com"
	DefaultUserAgent       = "115Deck/0.1"
)

// TokenSource 为 OpenAPI 数据请求提供受控的访问令牌读取与单次并发安全刷新能力。
// 适配器自身严禁持有可写 refresh_token，全部刷新由 internal/auth.TokenManager 串行锁控。
type TokenSource interface {
	GetAccessToken(ctx context.Context) (accessToken string, version int64, err error)
	RefreshAccessToken(ctx context.Context, expectedVersion int64) (accessToken string, version int64, err error)
}

// Config 配置 115 OpenAPI HTTP 客户端。
type Config struct {
	APIBaseURL      string
	PassportBaseURL string
	QRCodeBaseURL   string
	HTTPClient      *http.Client
	UserAgent       string
	TokenSource     TokenSource
}

// DeviceCodeResult 为 /open/authDeviceCode 的返回结果。
type DeviceCodeResult struct {
	UID    string `json:"uid"`
	Time   int64  `json:"time"`
	QRCode string `json:"qrcode"`
	Sign   string `json:"sign"`
}

// QRCodeStatusResult 为 qrcodeapi /get/status/ 的轮询结果。
type QRCodeStatusResult struct {
	Status  int    `json:"status"`
	Message string `json:"msg"`
	Version string `json:"version"`
}

// TokenResult 为 /open/deviceCodeToToken 与 /open/refreshToken 的返回结果。
type TokenResult struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

// Client 实现 115 OpenAPI 认证接口与统一 CloudProvider 协议接口。
type Client struct {
	apiBaseURL      string
	passportBaseURL string
	qrcodeBaseURL   string
	httpClient      *http.Client
	userAgent       string
	tokenSource     TokenSource
}

// NewClient 创建 115 OpenAPI 适配器客户端。
func NewClient(cfg Config) *Client {
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBaseURL), "/")
	if apiBase == "" {
		apiBase = DefaultAPIBaseURL
	}
	passportBase := strings.TrimRight(strings.TrimSpace(cfg.PassportBaseURL), "/")
	if passportBase == "" {
		passportBase = DefaultPassportBaseURL
	}
	qrBase := strings.TrimRight(strings.TrimSpace(cfg.QRCodeBaseURL), "/")
	if qrBase == "" {
		qrBase = DefaultQRCodeBaseURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = DefaultUserAgent
	}
	return &Client{
		apiBaseURL:      apiBase,
		passportBaseURL: passportBase,
		qrcodeBaseURL:   qrBase,
		httpClient:      hc,
		userAgent:       ua,
		tokenSource:     cfg.TokenSource,
	}
}

// Capabilities 声明 OpenAPI 通道能力集合。
func (c *Client) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Channel:         provider.ChannelOpenAPI,
		UserInfo:        true,
		ListDir:         true,
		Mkdir:           true,
		UploadInit:      true,
		UploadSignCheck: true,
		UploadOSS:       true,
		UploadResume:    true,
		ExportDir:       false,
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

// AuthDeviceCode 发起 PKCE 设备码扫码授权（严禁使用内置公共 AppID，clientID 必须由用户配置）。
func (c *Client) AuthDeviceCode(ctx context.Context, clientID, codeChallenge, method string) (*DeviceCodeResult, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, errors.New("openapi client_id (AppID) must not be empty")
	}
	if strings.TrimSpace(codeChallenge) == "" {
		return nil, errors.New("openapi code_challenge must not be empty")
	}
	if strings.TrimSpace(method) == "" {
		method = "sha256"
	}

	form := url.Values{}
	form.Set("client_id", strings.TrimSpace(clientID))
	form.Set("code_challenge", codeChallenge)
	form.Set("code_challenge_method", method)

	var out DeviceCodeResult
	if err := c.doPassportRequest(ctx, "authDeviceCode", http.MethodPost, c.passportBaseURL+"/open/authDeviceCode", nil, form, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// QRCodeStatus 轮询扫码授权状态。
func (c *Client) QRCodeStatus(ctx context.Context, uid string, ts int64, sign string) (*QRCodeStatusResult, error) {
	query := url.Values{}
	query.Set("uid", uid)
	query.Set("time", strconv.FormatInt(ts, 10))
	query.Set("sign", sign)

	var out QRCodeStatusResult
	if err := c.doPassportRequest(ctx, "qrcodeStatus", http.MethodGet, c.qrcodeBaseURL+"/get/status/", query, nil, &out); err != nil {
		// 115 qrcodeapi 在二维码过期时返回 state=0, code/errno=40199002，统一映射为 Status=-1 供上层擦除 PKCE 会话。
		var apiErr *provider.APIError
		if errors.As(err, &apiErr) && apiErr.Code == 40199002 {
			return &QRCodeStatusResult{
				Status:  -1,
				Message: apiErr.Message,
			}, nil
		}
		return nil, err
	}
	return &out, nil
}

// DeviceCodeToToken 使用一次性 code_verifier 将已确认的 uid 换取令牌对。
func (c *Client) DeviceCodeToToken(ctx context.Context, uid, codeVerifier string) (*TokenResult, error) {
	if strings.TrimSpace(uid) == "" || strings.TrimSpace(codeVerifier) == "" {
		return nil, errors.New("uid and code_verifier are required")
	}
	form := url.Values{}
	form.Set("uid", uid)
	form.Set("code_verifier", codeVerifier)

	var out TokenResult
	if err := c.doPassportRequest(ctx, "deviceCodeToToken", http.MethodPost, c.passportBaseURL+"/open/deviceCodeToToken", nil, form, &out); err != nil {
		return nil, err
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrAuthExpired,
			Channel:   provider.ChannelOpenAPI,
			Operation: "deviceCodeToToken",
			Message:   "upstream returned empty token pair",
		}
	}
	return &out, nil
}

// RefreshToken 调用 /open/refreshToken 换取新令牌对（仅允许由 TokenManager 持锁调用）。
func (c *Client) RefreshToken(ctx context.Context, refreshToken string) (*TokenResult, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrAuthExpired,
			Channel:   provider.ChannelOpenAPI,
			Operation: "refreshToken",
			Message:   "refresh_token is empty",
		}
	}
	form := url.Values{}
	form.Set("refresh_token", refreshToken)

	var out TokenResult
	if err := c.doPassportRequest(ctx, "refreshToken", http.MethodPost, c.passportBaseURL+"/open/refreshToken", nil, form, &out); err != nil {
		return nil, err
	}
	if out.AccessToken == "" || out.RefreshToken == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrAuthExpired,
			Channel:   provider.ChannelOpenAPI,
			Operation: "refreshToken",
			Message:   "upstream returned empty refreshed token pair",
		}
	}
	return &out, nil
}

// UserInfo 查询 115 账号用户 ID、昵称及空间配额。
func (c *Client) UserInfo(ctx context.Context) (*provider.UserInfo, error) {
	var raw struct {
		UserID      flexString `json:"user_id"`
		UserName    string     `json:"user_name"`
		RtSpaceInfo struct {
			AllTotal struct {
				Size flexInt64 `json:"size"`
			} `json:"all_total"`
			AllUse struct {
				Size flexInt64 `json:"size"`
			} `json:"all_use"`
		} `json:"rt_space_info"`
	}

	if err := c.doAuthDataRequest(ctx, "userInfo", http.MethodGet, c.apiBaseURL+"/open/user/info", nil, nil, &raw); err != nil {
		return nil, err
	}

	return &provider.UserInfo{
		UserID:      string(raw.UserID),
		UserName:    raw.UserName,
		SpaceTotal:  int64(raw.RtSpaceInfo.AllTotal.Size),
		SpaceUsed:   int64(raw.RtSpaceInfo.AllUse.Size),
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

// ListDir 分页列举指定目录内容。
func (c *Client) ListDir(ctx context.Context, cid string, offset, limit int64) (*provider.DirListing, error) {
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

	query := url.Values{}
	query.Set("cid", cid)
	query.Set("offset", strconv.FormatInt(offset, 10))
	query.Set("limit", strconv.FormatInt(limit, 10))
	query.Set("show_dir", "1")
	query.Set("cur", "1")

	var raw struct {
		State   flexBool  `json:"state"`
		Code    int64     `json:"code"`
		Message string    `json:"message"`
		Count   int64     `json:"count"`
		Offset  int64     `json:"offset"`
		Limit   flexInt64 `json:"limit"`
		Data    []struct {
			FID  flexString `json:"fid"`
			PID  flexString `json:"pid"`
			FC   flexString `json:"fc"`
			FN   string     `json:"fn"`
			FS   flexInt64  `json:"fs"`
			SHA1 string     `json:"sha1"`
			PC   string     `json:"pc"`
			Upt  flexInt64  `json:"upt"`
			Uet  flexInt64  `json:"uet"`
		} `json:"data"`
	}

	if err := c.doAuthRawRequest(ctx, "listDir", http.MethodGet, c.apiBaseURL+"/open/ufile/files", query, nil, &raw); err != nil {
		return nil, err
	}

	entries := make([]provider.DirEntry, 0, len(raw.Data))
	for _, item := range raw.Data {
		ts := int64(item.Upt)
		if ts == 0 {
			ts = int64(item.Uet)
		}
		var updated time.Time
		if ts > 0 {
			updated = time.Unix(ts, 0).UTC()
		}
		entries = append(entries, provider.DirEntry{
			FileID:    string(item.FID),
			ParentCID: string(item.PID),
			Name:      item.FN,
			IsDir:     string(item.FC) == "0",
			Size:      int64(item.FS),
			SHA1:      strings.ToUpper(strings.TrimSpace(item.SHA1)),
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
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

// Mkdir 在 parentCID 下创建子目录。
func (c *Client) Mkdir(ctx context.Context, parentCID, name string) (*provider.MkdirResult, error) {
	if strings.TrimSpace(parentCID) == "" {
		parentCID = "0"
	}
	if strings.TrimSpace(name) == "" {
		return nil, &provider.APIError{
			Sentinel:  provider.ErrInvalidName,
			Channel:   provider.ChannelOpenAPI,
			Operation: "mkdir",
			Message:   "directory name must not be empty",
		}
	}

	form := url.Values{}
	form.Set("pid", parentCID)
	form.Set("file_name", name)

	var raw struct {
		FileID   flexString `json:"file_id"`
		FileName string     `json:"file_name"`
	}
	if err := c.doAuthDataRequest(ctx, "mkdir", http.MethodPost, c.apiBaseURL+"/open/folder/add", nil, form, &raw); err != nil {
		return nil, err
	}
	return &provider.MkdirResult{
		CID:         string(raw.FileID),
		Name:        raw.FileName,
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

// UploadInit 发起秒传初始化或二次范围校验确认，返回明确三态结果。
func (c *Client) UploadInit(ctx context.Context, req provider.UploadInitRequest) (*provider.UploadInitResult, error) {
	parentCID := strings.TrimSpace(req.ParentCID)
	if parentCID == "" {
		parentCID = "0"
	}

	form := url.Values{}
	form.Set("file_name", req.FileName)
	form.Set("file_size", strconv.FormatInt(req.FileSize, 10))
	form.Set("target", formatTarget(parentCID))
	form.Set("fileid", strings.ToUpper(strings.TrimSpace(req.FullSHA1)))
	form.Set("preid", strings.ToUpper(strings.TrimSpace(req.PreSHA1)))
	if req.PickCode != "" {
		form.Set("pick_code", req.PickCode)
	}
	if req.TopUpload != "" {
		form.Set("topupload", req.TopUpload)
	}
	if req.SignKey != "" {
		form.Set("sign_key", req.SignKey)
	}
	if req.SignVal != "" {
		form.Set("sign_val", strings.ToUpper(strings.TrimSpace(req.SignVal)))
	}

	var raw struct {
		PickCode  string              `json:"pick_code"`
		Status    int                 `json:"status"`
		SignKey   string              `json:"sign_key"`
		SignCheck string              `json:"sign_check"`
		FileID    flexString          `json:"file_id"`
		Bucket    string              `json:"bucket"`
		Object    string              `json:"object"`
		Callback  callbackOrEmptyList `json:"callback"`
	}
	if err := c.doAuthDataRequest(ctx, "uploadInit", http.MethodPost, c.apiBaseURL+"/open/upload/init", nil, form, &raw); err != nil {
		return nil, err
	}

	switch raw.Status {
	case 2:
		return &provider.UploadInitResult{
			Status:      provider.StatusRapidHit,
			FileID:      string(raw.FileID),
			PickCode:    raw.PickCode,
			ChannelUsed: provider.ChannelOpenAPI,
		}, nil
	case 7:
		rng, err := provider.ParseSignCheckRange(raw.SignCheck)
		if err != nil {
			return nil, fmt.Errorf("openapi uploadInit parse sign_check: %w", err)
		}
		return &provider.UploadInitResult{
			Status:      provider.StatusNeedSignCheck,
			PickCode:    raw.PickCode,
			SignKey:     raw.SignKey,
			SignCheck:   raw.SignCheck,
			SignRange:   &rng,
			ChannelUsed: provider.ChannelOpenAPI,
		}, nil
	case 1:
		sts, err := c.fetchUploadToken(ctx)
		if err != nil {
			return nil, err
		}
		return &provider.UploadInitResult{
			Status:   provider.StatusNeedOSSUpload,
			PickCode: raw.PickCode,
			OSS: &provider.OSSUploadParams{
				Bucket:             raw.Bucket,
				ObjectKey:          raw.Object,
				Endpoint:           sts.Endpoint,
				STSAccessKeyID:     sts.AccessKeyID,
				STSAccessKeySecret: sts.AccessKeySecret,
				STSSecurityToken:   sts.SecurityToken,
				STSExpiration:      sts.Expiration,
				Callback:           raw.Callback.Callback,
				CallbackVar:        raw.Callback.CallbackVar,
				PickCode:           raw.PickCode,
			},
			ChannelUsed: provider.ChannelOpenAPI,
		}, nil
	default:
		return nil, &provider.APIError{
			Sentinel:  provider.ErrOpenAPIUnavailable,
			Channel:   provider.ChannelOpenAPI,
			Operation: "uploadInit",
			Code:      int64(raw.Status),
			Message:   fmt.Sprintf("unexpected upload init status %d", raw.Status),
		}
	}
}

// UploadResumeToken 调用 /open/upload/resume + /open/upload/get_token 为分片续传换签新 STS 凭证。
func (c *Client) UploadResumeToken(ctx context.Context, req provider.ResumeTokenRequest) (*provider.ResumeTokenResult, error) {
	parentCID := strings.TrimSpace(req.ParentCID)
	if parentCID == "" {
		parentCID = "0"
	}

	form := url.Values{}
	form.Set("file_size", strconv.FormatInt(req.FileSize, 10))
	form.Set("target", formatTarget(parentCID))
	form.Set("fileid", strings.ToUpper(strings.TrimSpace(req.FullSHA1)))
	form.Set("pick_code", req.PickCode)

	var raw struct {
		PickCode string              `json:"pick_code"`
		Bucket   string              `json:"bucket"`
		Object   string              `json:"object"`
		Callback callbackOrEmptyList `json:"callback"`
	}
	if err := c.doAuthDataRequest(ctx, "uploadResume", http.MethodPost, c.apiBaseURL+"/open/upload/resume", nil, form, &raw); err != nil {
		return nil, err
	}

	sts, err := c.fetchUploadToken(ctx)
	if err != nil {
		return nil, err
	}

	pickCode := raw.PickCode
	if pickCode == "" {
		pickCode = req.PickCode
	}
	return &provider.ResumeTokenResult{
		OSS: provider.OSSUploadParams{
			Bucket:             raw.Bucket,
			ObjectKey:          raw.Object,
			Endpoint:           sts.Endpoint,
			STSAccessKeyID:     sts.AccessKeyID,
			STSAccessKeySecret: sts.AccessKeySecret,
			STSSecurityToken:   sts.SecurityToken,
			STSExpiration:      sts.Expiration,
			Callback:           raw.Callback.Callback,
			CallbackVar:        raw.Callback.CallbackVar,
			PickCode:           pickCode,
		},
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

type uploadSTSToken struct {
	Endpoint        string
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	Expiration      time.Time
}

func (c *Client) fetchUploadToken(ctx context.Context) (*uploadSTSToken, error) {
	var raw struct {
		Endpoint        string `json:"endpoint"`
		AccessKeyID     string `json:"AccessKeyId"`
		AccessKeySecret string `json:"AccessKeySecret"`
		SecurityToken   string `json:"SecurityToken"`
		Expiration      string `json:"expiration"`
	}
	if err := c.doAuthDataRequest(ctx, "uploadGetToken", http.MethodGet, c.apiBaseURL+"/open/upload/get_token", nil, nil, &raw); err != nil {
		return nil, err
	}
	var exp time.Time
	if strings.TrimSpace(raw.Expiration) != "" {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(raw.Expiration)); err == nil {
			exp = parsed.UTC()
		}
	}
	return &uploadSTSToken{
		Endpoint:        raw.Endpoint,
		AccessKeyID:     raw.AccessKeyID,
		AccessKeySecret: raw.AccessKeySecret,
		SecurityToken:   raw.SecurityToken,
		Expiration:      exp,
	}, nil
}

func (c *Client) doPassportRequest(ctx context.Context, op, method, endpoint string, query, form url.Values, dst any) error {
	bodyBytes, httpStatus, retryAfter, err := c.execHTTP(ctx, op, method, endpoint, query, form, "")
	if err != nil {
		return err
	}
	if err := mapHTTPStatusError(op, httpStatus, retryAfter); err != nil {
		return err
	}

	var env struct {
		State   flexBool        `json:"state"`
		Code    int64           `json:"code"`
		Errno   int64           `json:"errno"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(bodyBytes, &env); err != nil {
		return &provider.APIError{
			Sentinel:   provider.ErrOpenAPIUnavailable,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: httpStatus,
			Message:    "failed to decode passport json response",
			Cause:      err,
		}
	}

	errCode := env.Code
	if errCode == 0 {
		errCode = env.Errno
	}
	errMsg := strings.TrimSpace(env.Message)
	if errMsg == "" {
		errMsg = strings.TrimSpace(env.Error)
	}
	if errCode != 0 || (env.State.set && !env.State.val) {
		return mapBusinessError(op, httpStatus, errCode, errMsg)
	}
	if dst != nil && len(bytes.TrimSpace(env.Data)) > 0 && string(bytes.TrimSpace(env.Data)) != "null" {
		if err := json.Unmarshal(env.Data, dst); err != nil {
			return fmt.Errorf("openapi %s decode data: %w", op, err)
		}
	}
	return nil
}

func (c *Client) doAuthDataRequest(ctx context.Context, op, method, endpoint string, query, form url.Values, dst any) error {
	return c.doAuthenticated(ctx, op, method, endpoint, query, form, true, dst)
}

func (c *Client) doAuthRawRequest(ctx context.Context, op, method, endpoint string, query, form url.Values, dst any) error {
	return c.doAuthenticated(ctx, op, method, endpoint, query, form, false, dst)
}

func (c *Client) doAuthenticated(ctx context.Context, op, method, endpoint string, query, form url.Values, extractData bool, dst any) error {
	if c.tokenSource == nil {
		return provider.ErrChannelNotConfigured
	}

	token, version, err := c.tokenSource.GetAccessToken(ctx)
	if err != nil {
		return err
	}

	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := fileopshttp.WaitExtra(ctx); err != nil {
				return err
			}
		}
		bodyBytes, httpStatus, retryAfter, reqErr := c.execHTTP(ctx, op, method, endpoint, query, form, token)
		if reqErr != nil {
			return reqErr
		}

		if httpStatus == http.StatusUnauthorized {
			if attempt == 0 {
				nextToken, nextVer, refErr := c.tokenSource.RefreshAccessToken(ctx, version)
				if refErr != nil {
					return refErr
				}
				token, version = nextToken, nextVer
				continue
			}
			return &provider.APIError{
				Sentinel:   provider.ErrAuthExpired,
				Channel:    provider.ChannelOpenAPI,
				Operation:  op,
				HTTPStatus: httpStatus,
				Message:    "access token rejected after refresh",
			}
		}

		if err := mapHTTPStatusError(op, httpStatus, retryAfter); err != nil {
			return err
		}

		var env struct {
			State   flexBool        `json:"state"`
			Code    flexInt64       `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(bodyBytes, &env); err != nil {
			return &provider.APIError{
				Sentinel:   provider.ErrOpenAPIUnavailable,
				Channel:    provider.ChannelOpenAPI,
				Operation:  op,
				HTTPStatus: httpStatus,
				Message:    "failed to decode openapi json response",
				Cause:      err,
			}
		}

		// 文件管理复用的建目录、列目录也必须在解码成功载荷前拒绝风控码。
		if env.Code == 405 || env.Code == 429 || env.Code == 911 || env.Code == 700001 {
			return mapBusinessError(op, httpStatus, int64(env.Code), "")
		}
		if env.State.val && env.Code != 0 && (op == "mkdir" || op == "listDir") {
			return mapBusinessError(op, httpStatus, int64(env.Code), env.Message)
		}
		// 缺失码不能遮蔽同时返回的身份或状态冲突。
		if op == "getFileInfo" && (env.Code == 430004 || env.Code == 20018) {
			return json.Unmarshal(bodyBytes, dst)
		}
		if !env.State.val {
			if isTokenExpiredCode(int64(env.Code)) && attempt == 0 {
				nextToken, nextVer, refErr := c.tokenSource.RefreshAccessToken(ctx, version)
				if refErr != nil {
					return refErr
				}
				token, version = nextToken, nextVer
				continue
			}
			return mapBusinessError(op, httpStatus, int64(env.Code), env.Message)
		}

		if dst != nil {
			if extractData {
				trimmed := bytes.TrimSpace(env.Data)
				if len(trimmed) > 0 && string(trimmed) != "null" {
					if err := json.Unmarshal(trimmed, dst); err != nil {
						return fmt.Errorf("openapi %s decode data: %w", op, err)
					}
				}
			} else {
				if err := json.Unmarshal(bodyBytes, dst); err != nil {
					return fmt.Errorf("openapi %s decode body: %w", op, err)
				}
			}
		}
		return nil
	}

	return provider.ErrAuthExpired
}

func (c *Client) execHTTP(ctx context.Context, op, method, endpoint string, query, form url.Values, bearerToken string) ([]byte, int, time.Duration, error) {
	fullURL := endpoint
	if len(query) > 0 {
		sep := "?"
		if strings.Contains(fullURL, "?") {
			sep = "&"
		}
		fullURL += sep + query.Encode()
	}

	var bodyReader io.Reader
	if len(form) > 0 {
		bodyReader = strings.NewReader(form.Encode())
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("openapi %s build request: %w", op, err)
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/json")
	if len(form) > 0 {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	client, err := fileopshttp.ClientForSend(ctx, c.httpClient)
	if err != nil {
		return nil, 0, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		// 仅当调用方自身 ctx 取消/到期时原样返回；http.Client.Timeout 超时（ctx.Err() == nil）应映射为 ErrOpenAPIUnavailable。
		if ctx.Err() != nil {
			return nil, 0, 0, ctx.Err()
		}
		return nil, 0, 0, &provider.APIError{
			Sentinel:  provider.ErrOpenAPIUnavailable,
			Channel:   provider.ChannelOpenAPI,
			Operation: op,
			Message:   "http transport error",
			Cause:     err,
		}
	}
	defer func() { _ = resp.Body.Close() }()

	// 先处理响应头中的限流信号，避免截断或阻塞的响应体掩盖账号风控。
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
		return nil, resp.StatusCode, retryAfter, mapHTTPStatusError(op, resp.StatusCode, retryAfter)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if readErr != nil {
		if ctx.Err() != nil {
			return nil, resp.StatusCode, 0, ctx.Err()
		}
		return nil, resp.StatusCode, 0, &provider.APIError{
			Sentinel:   provider.ErrOpenAPIUnavailable,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: resp.StatusCode,
			Message:    "failed reading response body",
			Cause:      readErr,
		}
	}

	return raw, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), nil
}

func mapHTTPStatusError(op string, status int, retryAfter time.Duration) error {
	switch {
	case status == http.StatusMethodNotAllowed || status == http.StatusTooManyRequests:
		return &provider.APIError{
			Sentinel:   provider.ErrRateLimited,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: status,
			Message:    fmt.Sprintf("http %d rate limited", status),
			RetryAfter: retryAfter,
		}
	case status == http.StatusUnauthorized:
		return &provider.APIError{
			Sentinel:   provider.ErrAuthExpired,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: status,
			Message:    "http 401 unauthorized",
		}
	case status >= 500:
		return &provider.APIError{
			Sentinel:   provider.ErrOpenAPIUnavailable,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: status,
			Message:    fmt.Sprintf("http %d upstream server error", status),
		}
	case status >= 400:
		return &provider.APIError{
			Sentinel:   provider.ErrOpenAPIUnavailable,
			Channel:    provider.ChannelOpenAPI,
			Operation:  op,
			HTTPStatus: status,
			Message:    fmt.Sprintf("http %d unexpected client error", status),
		}
	default:
		return nil
	}
}

func mapBusinessError(op string, httpStatus int, code int64, msg string) error {
	lower := strings.ToLower(msg)
	sentinel := provider.ErrOpenAPIUnavailable

	switch {
	case isTokenExpiredCode(code):
		sentinel = provider.ErrAuthExpired
	case code == 405 || code == 429 || code == 700001 || strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many") || strings.Contains(msg, "频繁"):
		sentinel = provider.ErrRateLimited
	case code == 911 || strings.Contains(lower, "captcha") || strings.Contains(msg, "验证码") || strings.Contains(msg, "安全验证") || strings.Contains(msg, "人机验证"):
		sentinel = provider.ErrCaptchaRequired
	case code == 20004 || strings.Contains(lower, "already exist") || strings.Contains(msg, "已存在"):
		sentinel = provider.ErrNameConflict
	case code == 20003 || code == 20022 || strings.Contains(lower, "invalid name") || strings.Contains(lower, "file name") ||
		strings.Contains(msg, "文件名") || strings.Contains(msg, "目录名") || strings.Contains(msg, "名称非法") || strings.Contains(msg, "非法字符"):
		sentinel = provider.ErrInvalidName
	case code == 430004:
		sentinel = provider.ErrNotFound
	case code >= 500000 && code < 600000 || strings.Contains(lower, "maintenance") || strings.Contains(msg, "维护") || strings.Contains(msg, "暂停"):
		sentinel = provider.ErrOpenAPIUnavailable
	}

	return &provider.APIError{
		Sentinel:   sentinel,
		Channel:    provider.ChannelOpenAPI,
		Operation:  op,
		HTTPStatus: httpStatus,
		Code:       code,
		Message:    msg,
	}
}

func isTokenExpiredCode(code int64) bool {
	// 40199002 是二维码过期码，不属于访问令牌失效。
	if code == 40199002 {
		return false
	}
	if code == 99 || code == 401 {
		return true
	}
	s := strconv.FormatInt(code, 10)
	return strings.HasPrefix(s, "401")
}

func formatTarget(cid string) string {
	if strings.HasPrefix(cid, "U_1_") {
		return cid
	}
	return "U_1_" + cid
}

func parseRetryAfter(val string) time.Duration {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil && secs > 0 {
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
