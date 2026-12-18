package cookie

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

var (
	_ provider.DownloadURLProvider = (*Client)(nil)
	_ provider.OfflineTaskProvider = (*Client)(nil)
)

// GetDownloadURL 通过独立端 Cookie 通道获取绑定 User-Agent 的文件临时下载直链。
// 默认调用 proapi.115.com/app/chrome/downurl（M115 RSA/XOR 加密）；
// 当配置 UseWebAPIDownload=true 时走 webapi.115.com/files/download 兼容路径。
// 返回的 Headers 仅驻留进程内存（json:"-"），严禁落盘或入日志。
func (c *Client) GetDownloadURL(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	pc := strings.TrimSpace(pickCode)
	if pc == "" {
		return nil, &provider.APIError{
			Channel:   provider.ChannelCookie,
			Operation: "downloadURL",
			Message:   "pick_code must not be empty",
		}
	}
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}

	if c.useWebAPIDownload {
		return c.getDownloadURLWebAPI(ctx, pc, cookieHeader)
	}
	return c.getDownloadURLProAPI(ctx, pc, cookieHeader)
}

func (c *Client) getDownloadURLProAPI(ctx context.Context, pickCode, cookieHeader string) (*provider.DownloadURLResult, error) {
	reqJSON, err := json.Marshal(map[string]string{"pickcode": pickCode})
	if err != nil {
		return nil, fmt.Errorf("cookie downloadURL marshal payload: %w", err)
	}

	var (
		key      M115Key
		m115     *M115Cipher
		dataForm string
	)
	if !c.disableDownloadCrypto {
		m115, err = c.getM115Cipher()
		if err != nil {
			return nil, fmt.Errorf("cookie downloadURL init m115 cipher: %w", err)
		}
		key, err = GenerateM115Key()
		if err != nil {
			return nil, err
		}
		dataForm, err = m115.Encode(reqJSON, key)
		if err != nil {
			return nil, fmt.Errorf("cookie downloadURL encode request: %w", err)
		}
	} else {
		dataForm = string(reqJSON)
	}

	query := url.Values{}
	query.Set("t", strconv.FormatInt(c.now().Unix(), 10))
	form := url.Values{}
	form.Set("data", dataForm)

	body, status, retryAfter, err := c.execHTTP(ctx, "downloadURL", http.MethodPost, c.proapiBaseURL+"/app/chrome/downurl", query, form, cookieHeader, "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("downloadURL", status, retryAfter); err != nil {
		return nil, err
	}

	var env struct {
		State   flexBool        `json:"state"`
		Errno   flexInt64       `json:"errno"`
		ErrCode int64           `json:"errcode"`
		Code    int64           `json:"code"`
		MsgCode int64           `json:"msg_code"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
		Msg     string          `json:"msg"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("cookie downloadURL decode json: %w", err)
	}

	errCode := nonZero(int64(env.Errno), env.ErrCode, env.Code, env.MsgCode)
	errMsg := nonEmpty(env.Error, env.Message, env.Msg)
	if (env.State.set && !env.State.val) || errCode != 0 {
		return nil, mapCookieBusinessError("downloadURL", status, errCode, errMsg)
	}

	trimmed := bytes.TrimSpace(env.Data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, &provider.APIError{
			Channel:    provider.ChannelCookie,
			Operation:  "downloadURL",
			HTTPStatus: status,
			Message:    "upstream returned empty download url data",
		}
	}

	plainData := trimmed
	if trimmed[0] == '"' {
		var encStr string
		if err := json.Unmarshal(trimmed, &encStr); err != nil {
			return nil, fmt.Errorf("cookie downloadURL decode data string: %w", err)
		}
		if !c.disableDownloadCrypto {
			plainData, err = m115.Decode(encStr, key)
			if err != nil {
				return nil, fmt.Errorf("cookie downloadURL decrypt m115 response: %w", err)
			}
		} else {
			plainData = []byte(encStr)
		}
	}

	res, err := parseCookieDownloadPayload(plainData, pickCode)
	if err != nil {
		return nil, &provider.APIError{
			Channel:    provider.ChannelCookie,
			Operation:  "downloadURL",
			HTTPStatus: status,
			Message:    err.Error(),
		}
	}
	res.Headers = map[string]string{
		"User-Agent": c.userAgent,
		"Cookie":     cookieHeader,
	}
	res.ExpiresAt = provider.ParseDownloadURLExpiry(res.URL)
	res.ChannelUsed = provider.ChannelCookie
	return res, nil
}

func (c *Client) getDownloadURLWebAPI(ctx context.Context, pickCode, cookieHeader string) (*provider.DownloadURLResult, error) {
	query := url.Values{}
	query.Set("pickcode", pickCode)

	var raw struct {
		FileID   flexString      `json:"file_id"`
		FileName string          `json:"file_name"`
		FileSize flexInt64       `json:"file_size"`
		PickCode string          `json:"pick_code"`
		SHA1     string          `json:"sha1"`
		FileURL  string          `json:"file_url"`
		URL      cookieDownURL   `json:"url"`
		Data     json.RawMessage `json:"data"`
	}
	if err := c.doCookieJSON(ctx, "downloadURLWebAPI", http.MethodGet, c.webapiBaseURL+"/files/download", query, nil, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	resolved := strings.TrimSpace(raw.FileURL)
	if resolved == "" {
		resolved = strings.TrimSpace(string(raw.URL))
	}

	var res *provider.DownloadURLResult
	if resolved != "" {
		pc := strings.TrimSpace(raw.PickCode)
		if pc == "" {
			pc = pickCode
		}
		res = &provider.DownloadURLResult{
			URL:      resolved,
			FileID:   strings.TrimSpace(string(raw.FileID)),
			FileName: strings.TrimSpace(raw.FileName),
			FileSize: int64(raw.FileSize),
			SHA1:     strings.ToUpper(strings.TrimSpace(raw.SHA1)),
			PickCode: pc,
		}
	} else {
		var err error
		res, err = parseCookieDownloadPayload(raw.Data, pickCode)
		if err != nil {
			return nil, &provider.APIError{
				Channel:   provider.ChannelCookie,
				Operation: "downloadURLWebAPI",
				Message:   err.Error(),
			}
		}
	}

	res.Headers = map[string]string{
		"User-Agent": c.userAgent,
		"Cookie":     cookieHeader,
	}
	res.ExpiresAt = provider.ParseDownloadURLExpiry(res.URL)
	res.ChannelUsed = provider.ChannelCookie
	return res, nil
}

// OfflineQuota 通过 115.com/?ct=offline&ac=space 只读查询独立端 Cookie 通道的离线下载配额。
func (c *Client) OfflineQuota(ctx context.Context) (*provider.OfflineQuotaInfo, error) {
	cs, cookieHeader, err := c.cookieCredentials(ctx)
	if err != nil {
		return nil, err
	}
	sp, err := c.fetchOfflineSpace(ctx, cs, cookieHeader)
	if err != nil {
		return nil, err
	}
	return &provider.OfflineQuotaInfo{
		Total:       sp.quotaTotal,
		Used:        sp.quotaUsed,
		Remain:      sp.quotaRemain,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

// AddOfflineTasks 先经 ?ct=offline&ac=space 获取签名与时间戳，再调用 /web/lixian/?ct=lixian&ac=add_task_urls 批量提交离线链接。
// 严禁实现或调用任何云端删任务/删文件接口。
func (c *Client) AddOfflineTasks(ctx context.Context, req provider.AddOfflineTasksRequest) (*provider.AddOfflineTasksResult, error) {
	cleaned := make([]string, 0, len(req.URLs))
	for _, raw := range req.URLs {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			cleaned = append(cleaned, trimmed)
		}
	}
	if len(cleaned) == 0 {
		return nil, errors.New("offline urls must not be empty")
	}

	cs, cookieHeader, err := c.cookieCredentials(ctx)
	if err != nil {
		return nil, err
	}
	sp, err := c.fetchOfflineSpace(ctx, cs, cookieHeader)
	if err != nil {
		return nil, err
	}
	if sp.sign == "" || sp.timeStr == "" {
		return nil, &provider.APIError{
			Channel:   provider.ChannelCookie,
			Operation: "offlineAddTasks",
			Message:   "offline space response missing sign or time",
		}
	}

	form := url.Values{}
	if sp.uid != "" {
		form.Set("uid", sp.uid)
	}
	form.Set("sign", sp.sign)
	form.Set("time", sp.timeStr)
	if cid := strings.TrimSpace(req.TargetCID); cid != "" {
		form.Set("wp_path_id", cid)
	}
	for i, u := range cleaned {
		form.Set(fmt.Sprintf("url[%d]", i), u)
	}

	endpoint := c.webBaseURL + "/web/lixian/?ct=lixian&ac=add_task_urls"
	body, status, retryAfter, err := c.execHTTP(ctx, "offlineAddTasks", http.MethodPost, endpoint, nil, form, cookieHeader, "")
	if err != nil {
		return nil, err
	}
	if err := mapCookieHTTPStatus("offlineAddTasks", status, retryAfter); err != nil {
		return nil, err
	}

	var raw struct {
		State    flexBool  `json:"state"`
		Errno    flexInt64 `json:"errno"`
		ErrCode  int64     `json:"errcode"`
		Code     int64     `json:"code"`
		Error    string    `json:"error"`
		ErrorMsg string    `json:"error_msg"`
		Message  string    `json:"message"`
		InfoHash string    `json:"info_hash"`
		Name     string    `json:"name"`
		URL      string    `json:"url"`
		Result   []struct {
			State    flexBool  `json:"state"`
			Errno    flexInt64 `json:"errno"`
			ErrCode  int64     `json:"errcode"`
			Code     int64     `json:"code"`
			ErrType  string    `json:"errtype"`
			Error    string    `json:"error"`
			ErrorMsg string    `json:"error_msg"`
			Message  string    `json:"message"`
			InfoHash string    `json:"info_hash"`
			Name     string    `json:"name"`
			URL      string    `json:"url"`
		} `json:"result"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("cookie offlineAddTasks decode json: %w", err)
	}

	topCode := nonZero(int64(raw.Errno), raw.ErrCode, raw.Code)
	topMsg := nonEmpty(raw.ErrorMsg, raw.Error, raw.Message)

	// 若未返回逐条结果数组且顶层失败，按统一错误映射（含认证失效/风控限流/验证码）。
	if len(raw.Result) == 0 {
		if (raw.State.set && !raw.State.val) || topCode != 0 {
			return nil, mapCookieBusinessError("offlineAddTasks", status, topCode, topMsg)
		}
		itemURL := cleaned[0]
		if strings.TrimSpace(raw.URL) != "" {
			itemURL = strings.TrimSpace(raw.URL)
		}
		return &provider.AddOfflineTasksResult{
			Items: []provider.OfflineTaskSubmitItem{
				{
					URL:      itemURL,
					State:    true,
					InfoHash: strings.TrimSpace(raw.InfoHash),
					Name:     strings.TrimSpace(raw.Name),
				},
			},
			ChannelUsed: provider.ChannelCookie,
		}, nil
	}

	items := make([]provider.OfflineTaskSubmitItem, 0, len(raw.Result))
	for i, el := range raw.Result {
		itemCode := nonZero(int64(el.Errno), el.ErrCode, el.Code)
		itemMsg := nonEmpty(el.ErrorMsg, el.Message, el.Error, el.ErrType)
		u := strings.TrimSpace(el.URL)
		if u == "" && i < len(cleaned) {
			u = cleaned[i]
		}
		ok := el.State.val
		if !el.State.set {
			ok = itemCode == 0
		}
		items = append(items, provider.OfflineTaskSubmitItem{
			URL:      u,
			State:    ok,
			Code:     itemCode,
			Message:  itemMsg,
			InfoHash: strings.TrimSpace(el.InfoHash),
			Name:     strings.TrimSpace(el.Name),
		})
	}

	return &provider.AddOfflineTasksResult{
		Items:       items,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

// ListOfflineTasks 先获取离线签名握手，再调用 /web/lixian/?ct=lixian&ac=task_lists 分页只读查询远端离线任务列表。
func (c *Client) ListOfflineTasks(ctx context.Context, page int) (*provider.OfflineTaskList, error) {
	if page < 1 {
		page = 1
	}

	cs, cookieHeader, err := c.cookieCredentials(ctx)
	if err != nil {
		return nil, err
	}
	sp, err := c.fetchOfflineSpace(ctx, cs, cookieHeader)
	if err != nil {
		return nil, err
	}

	form := url.Values{}
	if sp.uid != "" {
		form.Set("uid", sp.uid)
	}
	if sp.sign != "" {
		form.Set("sign", sp.sign)
	}
	if sp.timeStr != "" {
		form.Set("time", sp.timeStr)
	}
	form.Set("page", strconv.Itoa(page))

	var raw struct {
		Page      flexInt64             `json:"page"`
		PageCount flexInt64             `json:"page_count"`
		PageRow   flexInt64             `json:"page_row"`
		PageSize  flexInt64             `json:"page_size"`
		Count     flexInt64             `json:"count"`
		Total     flexInt64             `json:"total"`
		Quota     flexInt64             `json:"quota"`
		Tasks     []cookieOfflineTaskEl `json:"tasks"`
		Data      json.RawMessage       `json:"data"`
	}
	endpoint := c.webBaseURL + "/web/lixian/?ct=lixian&ac=task_lists"
	if err := c.doCookieJSON(ctx, "offlineListTasks", http.MethodPost, endpoint, nil, form, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	if len(raw.Tasks) == 0 {
		trimmed := bytes.TrimSpace(raw.Data)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var nested struct {
				Page      flexInt64             `json:"page"`
				PageCount flexInt64             `json:"page_count"`
				PageRow   flexInt64             `json:"page_row"`
				PageSize  flexInt64             `json:"page_size"`
				Count     flexInt64             `json:"count"`
				Total     flexInt64             `json:"total"`
				Quota     flexInt64             `json:"quota"`
				Tasks     []cookieOfflineTaskEl `json:"tasks"`
			}
			if err := json.Unmarshal(trimmed, &nested); err == nil {
				raw.Page = nested.Page
				raw.PageCount = nested.PageCount
				raw.PageRow = nested.PageRow
				raw.PageSize = nested.PageSize
				raw.Count = nested.Count
				raw.Total = nested.Total
				raw.Quota = nested.Quota
				raw.Tasks = nested.Tasks
			}
		}
	}

	tasks := make([]provider.OfflineTask, 0, len(raw.Tasks))
	for _, el := range raw.Tasks {
		statusCode := int(el.Status)
		pct := float64(el.PercentDone)
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		var addedAt, updatedAt time.Time
		if int64(el.AddTime) > 0 {
			addedAt = time.Unix(int64(el.AddTime), 0).UTC()
		}
		if int64(el.LastUpdate) > 0 {
			updatedAt = time.Unix(int64(el.LastUpdate), 0).UTC()
		}
		tasks = append(tasks, provider.OfflineTask{
			InfoHash:    strings.TrimSpace(el.InfoHash),
			Name:        strings.TrimSpace(el.Name),
			Size:        int64(el.Size),
			URL:         strings.TrimSpace(el.URL),
			TargetCID:   strings.TrimSpace(string(el.WpPathID)),
			FileID:      strings.TrimSpace(string(el.FileID)),
			StatusCode:  statusCode,
			Status:      provider.NormalizeOfflineStatus(statusCode),
			PercentDone: pct,
			AddedAt:     addedAt,
			UpdatedAt:   updatedAt,
		})
	}

	effPage := int(raw.Page)
	if effPage <= 0 {
		effPage = page
	}
	effPageSize := int(raw.PageRow)
	if effPageSize <= 0 {
		effPageSize = int(raw.PageSize)
	}
	effPageCount := int(raw.PageCount)
	if effPageCount <= 0 && len(tasks) > 0 {
		effPageCount = 1
	}
	quotaTotal := int(raw.Total)
	if quotaTotal == 0 {
		quotaTotal = sp.quotaTotal
	}
	quotaRemain := int(raw.Quota)
	if quotaRemain == 0 && raw.Total == 0 {
		quotaRemain = sp.quotaRemain
	}

	return &provider.OfflineTaskList{
		Page:        effPage,
		PageCount:   effPageCount,
		PageSize:    effPageSize,
		Total:       int(raw.Count),
		QuotaTotal:  quotaTotal,
		QuotaRemain: quotaRemain,
		Tasks:       tasks,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

type offlineSpaceInfo struct {
	uid         string
	sign        string
	timeStr     string
	quotaTotal  int
	quotaUsed   int
	quotaRemain int
}

func (c *Client) fetchOfflineSpace(ctx context.Context, cs CookieSet, cookieHeader string) (*offlineSpaceInfo, error) {
	query := url.Values{}
	query.Set("ct", "offline")
	query.Set("ac", "space")
	query.Set("_", strconv.FormatInt(c.now().UnixMilli(), 10))

	var raw struct {
		UID     flexString      `json:"uid"`
		Sign    string          `json:"sign"`
		Time    flexString      `json:"time"`
		Total   *flexInt64      `json:"total"`
		Count   *flexInt64      `json:"count"`
		Used    *flexInt64      `json:"used"`
		Quota   *flexInt64      `json:"quota"`
		Surplus *flexInt64      `json:"surplus"`
		Remain  *flexInt64      `json:"remain"`
		Data    json.RawMessage `json:"data"`
	}
	if err := c.doCookieJSON(ctx, "offlineSpace", http.MethodGet, c.webBaseURL+"/", query, nil, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	if raw.Sign == "" {
		trimmed := bytes.TrimSpace(raw.Data)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var nested struct {
				UID     flexString `json:"uid"`
				Sign    string     `json:"sign"`
				Time    flexString `json:"time"`
				Total   *flexInt64 `json:"total"`
				Count   *flexInt64 `json:"count"`
				Used    *flexInt64 `json:"used"`
				Quota   *flexInt64 `json:"quota"`
				Surplus *flexInt64 `json:"surplus"`
				Remain  *flexInt64 `json:"remain"`
			}
			if err := json.Unmarshal(trimmed, &nested); err == nil {
				if raw.UID == "" {
					raw.UID = nested.UID
				}
				raw.Sign = nested.Sign
				if raw.Time == "" {
					raw.Time = nested.Time
				}
				if raw.Total == nil {
					raw.Total = nested.Total
				}
				if raw.Count == nil {
					raw.Count = nested.Count
				}
				if raw.Used == nil {
					raw.Used = nested.Used
				}
				if raw.Quota == nil {
					raw.Quota = nested.Quota
				}
				if raw.Surplus == nil {
					raw.Surplus = nested.Surplus
				}
				if raw.Remain == nil {
					raw.Remain = nested.Remain
				}
			}
		}
	}

	uid := strings.TrimSpace(string(raw.UID))
	if uid == "" {
		uid = extractCookieUserID(cs.UID)
	}

	var total, used, remain int
	hasTotal, hasUsed, hasRemain := false, false, false
	if raw.Total != nil {
		total, hasTotal = int(*raw.Total), true
	} else if raw.Count != nil {
		total, hasTotal = int(*raw.Count), true
	}
	if raw.Used != nil {
		used, hasUsed = int(*raw.Used), true
	}
	if raw.Quota != nil {
		remain, hasRemain = int(*raw.Quota), true
	} else if raw.Surplus != nil {
		remain, hasRemain = int(*raw.Surplus), true
	} else if raw.Remain != nil {
		remain, hasRemain = int(*raw.Remain), true
	}

	if !hasTotal && (hasUsed || hasRemain) {
		total = used + remain
	}
	if !hasRemain && hasTotal && hasUsed && total >= used {
		remain = total - used
	}
	if !hasUsed && hasTotal && hasRemain && total >= remain {
		used = total - remain
	}
	if total < 0 {
		total = 0
	}
	if used < 0 {
		used = 0
	}
	if remain < 0 {
		remain = 0
	}

	return &offlineSpaceInfo{
		uid:         uid,
		sign:        strings.TrimSpace(raw.Sign),
		timeStr:     strings.TrimSpace(string(raw.Time)),
		quotaTotal:  total,
		quotaUsed:   used,
		quotaRemain: remain,
	}, nil
}

func (c *Client) getM115Cipher() (*M115Cipher, error) {
	if c.m115Cipher != nil {
		return c.m115Cipher, nil
	}
	c.m115Once.Do(func() {
		c.m115Cipher, c.m115Err = DefaultM115Cipher()
	})
	return c.m115Cipher, c.m115Err
}

func extractCookieUserID(rawUID string) string {
	trimmed := strings.TrimSpace(rawUID)
	if idx := strings.IndexByte(trimmed, '_'); idx > 0 {
		return trimmed[:idx]
	}
	return trimmed
}

type cookieDownURL string

func (u *cookieDownURL) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" || string(trimmed) == "false" || trimmed[0] == '[' {
		*u = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*u = cookieDownURL(strings.TrimSpace(s))
		return nil
	}
	if trimmed[0] == '{' {
		var nested struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(trimmed, &nested); err != nil {
			return err
		}
		*u = cookieDownURL(strings.TrimSpace(nested.URL))
		return nil
	}
	return nil
}

type cookieDownEntry struct {
	FileID   flexString    `json:"file_id"`
	FileName string        `json:"file_name"`
	FileSize flexInt64     `json:"file_size"`
	PickCode string        `json:"pick_code"`
	SHA1     string        `json:"sha1"`
	URL      cookieDownURL `json:"url"`
	FileURL  string        `json:"file_url"`
}

func (e cookieDownEntry) resolvedURL() string {
	if s := strings.TrimSpace(string(e.URL)); s != "" {
		return s
	}
	return strings.TrimSpace(e.FileURL)
}

func parseCookieDownloadPayload(raw []byte, reqPickCode string) (*provider.DownloadURLResult, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" || trimmed[0] != '{' {
		return nil, errors.New("upstream returned empty download url payload")
	}

	var flat cookieDownEntry
	if err := json.Unmarshal(trimmed, &flat); err == nil && flat.resolvedURL() != "" {
		pc := strings.TrimSpace(flat.PickCode)
		if pc == "" {
			pc = reqPickCode
		}
		return &provider.DownloadURLResult{
			URL:      flat.resolvedURL(),
			FileID:   strings.TrimSpace(string(flat.FileID)),
			FileName: strings.TrimSpace(flat.FileName),
			FileSize: int64(flat.FileSize),
			SHA1:     strings.ToUpper(strings.TrimSpace(flat.SHA1)),
			PickCode: pc,
		}, nil
	}

	var byID map[string]cookieDownEntry
	if err := json.Unmarshal(trimmed, &byID); err != nil {
		return nil, fmt.Errorf("decode cookie download url map: %w", err)
	}
	var chosenID string
	var chosen cookieDownEntry
	for id, entry := range byID {
		if entry.resolvedURL() == "" {
			continue
		}
		if chosenID == "" || strings.EqualFold(strings.TrimSpace(entry.PickCode), reqPickCode) {
			chosenID = id
			chosen = entry
			if strings.EqualFold(strings.TrimSpace(entry.PickCode), reqPickCode) {
				break
			}
		}
	}
	if chosenID == "" || chosen.resolvedURL() == "" {
		return nil, errors.New("cookie download payload did not contain a valid url")
	}

	fileID := strings.TrimSpace(string(chosen.FileID))
	if fileID == "" {
		fileID = strings.TrimSpace(chosenID)
	}
	pc := strings.TrimSpace(chosen.PickCode)
	if pc == "" {
		pc = reqPickCode
	}
	return &provider.DownloadURLResult{
		URL:      chosen.resolvedURL(),
		FileID:   fileID,
		FileName: strings.TrimSpace(chosen.FileName),
		FileSize: int64(chosen.FileSize),
		SHA1:     strings.ToUpper(strings.TrimSpace(chosen.SHA1)),
		PickCode: pc,
	}, nil
}

type cookieOfflineTaskEl struct {
	InfoHash    string            `json:"info_hash"`
	Name        string            `json:"name"`
	Size        flexInt64         `json:"size"`
	URL         string            `json:"url"`
	WpPathID    flexString        `json:"wp_path_id"`
	FileID      flexString        `json:"file_id"`
	Status      flexInt64         `json:"status"`
	PercentDone cookieFlexFloat64 `json:"percentDone"`
	AddTime     flexInt64         `json:"add_time"`
	LastUpdate  flexInt64         `json:"last_update"`
}

type cookieFlexFloat64 float64

func (f *cookieFlexFloat64) UnmarshalJSON(data []byte) error {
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
		fv, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return fmt.Errorf("invalid float string %q", s)
		}
		*f = cookieFlexFloat64(fv)
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return err
	}
	fv, err := num.Float64()
	if err != nil {
		return err
	}
	*f = cookieFlexFloat64(fv)
	return nil
}
