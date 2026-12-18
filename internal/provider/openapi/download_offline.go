package openapi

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

// GetDownloadURL 调用 POST /open/ufile/downurl 获取绑定当前 User-Agent 的临时下载直链。
// 兼容解析 map 嵌套结构 data.<file_id>.url.url 与扁平结构 data.url。
func (c *Client) GetDownloadURL(ctx context.Context, pickCode string) (*provider.DownloadURLResult, error) {
	pc := strings.TrimSpace(pickCode)
	if pc == "" {
		return nil, &provider.APIError{
			Channel:   provider.ChannelOpenAPI,
			Operation: "downloadURL",
			Message:   "pick_code must not be empty",
		}
	}

	form := url.Values{}
	form.Set("pick_code", pc)

	var rawData json.RawMessage
	if err := c.doAuthDataRequest(ctx, "downloadURL", http.MethodPost, c.apiBaseURL+"/open/ufile/downurl", nil, form, &rawData); err != nil {
		return nil, err
	}

	res, err := parseOpenAPIDownloadData(rawData, pc)
	if err != nil {
		return nil, &provider.APIError{
			Channel:   provider.ChannelOpenAPI,
			Operation: "downloadURL",
			Message:   err.Error(),
		}
	}

	res.Headers = map[string]string{
		"User-Agent": c.userAgent,
	}
	res.ExpiresAt = provider.ParseDownloadURLExpiry(res.URL)
	res.ChannelUsed = provider.ChannelOpenAPI
	return res, nil
}

// AddOfflineTasks 调用 POST /open/offline/add_task_urls 批量提交离线下载链接（严禁云端删改）。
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

	form := url.Values{}
	form.Set("urls", strings.Join(cleaned, "\n"))
	if cid := strings.TrimSpace(req.TargetCID); cid != "" {
		form.Set("wp_path_id", cid)
	}

	var rawData json.RawMessage
	if err := c.doAuthDataRequest(ctx, "offlineAddTasks", http.MethodPost, c.apiBaseURL+"/open/offline/add_task_urls", nil, form, &rawData); err != nil {
		return nil, err
	}

	items, err := parseOpenAPIOfflineAddItems(rawData, cleaned)
	if err != nil {
		return nil, fmt.Errorf("openapi offlineAddTasks decode data: %w", err)
	}

	return &provider.AddOfflineTasksResult{
		Items:       items,
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

// ListOfflineTasks 调用 GET /open/offline/get_task_list?page=<N> 分页只读查询远端离线任务列表。
func (c *Client) ListOfflineTasks(ctx context.Context, page int) (*provider.OfflineTaskList, error) {
	if page < 1 {
		page = 1
	}

	query := url.Values{}
	query.Set("page", strconv.Itoa(page))

	var envelope struct {
		Data      json.RawMessage        `json:"data"`
		Page      flexInt64              `json:"page"`
		PageCount flexInt64              `json:"page_count"`
		PageSize  flexInt64              `json:"page_size"`
		PageRow   flexInt64              `json:"page_row"`
		Count     flexInt64              `json:"count"`
		Tasks     []openAPIOfflineTaskEl `json:"tasks"`
	}
	if err := c.doAuthRawRequest(ctx, "offlineListTasks", http.MethodGet, c.apiBaseURL+"/open/offline/get_task_list", query, nil, &envelope); err != nil {
		return nil, err
	}

	var payload struct {
		Page      flexInt64              `json:"page"`
		PageCount flexInt64              `json:"page_count"`
		PageSize  flexInt64              `json:"page_size"`
		PageRow   flexInt64              `json:"page_row"`
		Count     flexInt64              `json:"count"`
		Tasks     []openAPIOfflineTaskEl `json:"tasks"`
	}

	trimmed := bytes.TrimSpace(envelope.Data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		if err := json.Unmarshal(trimmed, &payload); err != nil {
			return nil, fmt.Errorf("openapi offlineListTasks decode data: %w", err)
		}
	} else {
		payload.Page = envelope.Page
		payload.PageCount = envelope.PageCount
		payload.PageSize = envelope.PageSize
		payload.PageRow = envelope.PageRow
		payload.Count = envelope.Count
		payload.Tasks = envelope.Tasks
	}

	tasks := make([]provider.OfflineTask, 0, len(payload.Tasks))
	for _, el := range payload.Tasks {
		statusCode := int(el.Status)
		pct := clampPercent(float64(el.PercentDone))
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

	effPage := int(payload.Page)
	if effPage <= 0 {
		effPage = page
	}
	effPageSize := int(payload.PageSize)
	if effPageSize <= 0 {
		effPageSize = int(payload.PageRow)
	}
	effPageCount := int(payload.PageCount)
	if effPageCount <= 0 && len(tasks) > 0 {
		effPageCount = 1
	}

	return &provider.OfflineTaskList{
		Page:        effPage,
		PageCount:   effPageCount,
		PageSize:    effPageSize,
		Total:       int(payload.Count),
		Tasks:       tasks,
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

// OfflineQuota 调用 GET /open/offline/get_quota_info 只读查询离线下载配额。
func (c *Client) OfflineQuota(ctx context.Context) (*provider.OfflineQuotaInfo, error) {
	var raw struct {
		Count   *flexInt64 `json:"count"`
		Total   *flexInt64 `json:"total"`
		Used    *flexInt64 `json:"used"`
		Surplus *flexInt64 `json:"surplus"`
		Remain  *flexInt64 `json:"remain"`
	}
	if err := c.doAuthDataRequest(ctx, "offlineQuota", http.MethodGet, c.apiBaseURL+"/open/offline/get_quota_info", nil, nil, &raw); err != nil {
		return nil, err
	}

	var total, used, remain int
	hasTotal, hasUsed, hasRemain := false, false, false
	if raw.Count != nil {
		total, hasTotal = int(*raw.Count), true
	} else if raw.Total != nil {
		total, hasTotal = int(*raw.Total), true
	}
	if raw.Used != nil {
		used, hasUsed = int(*raw.Used), true
	}
	if raw.Surplus != nil {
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

	return &provider.OfflineQuotaInfo{
		Total:       total,
		Used:        used,
		Remain:      remain,
		ChannelUsed: provider.ChannelOpenAPI,
	}, nil
}

type downURLField string

func (u *downURLField) UnmarshalJSON(data []byte) error {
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
		*u = downURLField(strings.TrimSpace(s))
		return nil
	}
	if trimmed[0] == '{' {
		var nested struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(trimmed, &nested); err != nil {
			return err
		}
		*u = downURLField(strings.TrimSpace(nested.URL))
		return nil
	}
	return nil
}

type openAPIDownEntry struct {
	FileID   flexString   `json:"file_id"`
	FileName string       `json:"file_name"`
	FileSize flexInt64    `json:"file_size"`
	PickCode string       `json:"pick_code"`
	SHA1     string       `json:"sha1"`
	URL      downURLField `json:"url"`
	FileURL  string       `json:"file_url"`
}

func (e openAPIDownEntry) resolvedURL() string {
	if s := strings.TrimSpace(string(e.URL)); s != "" {
		return s
	}
	return strings.TrimSpace(e.FileURL)
}

func parseOpenAPIDownloadData(rawData json.RawMessage, reqPickCode string) (*provider.DownloadURLResult, error) {
	trimmed := bytes.TrimSpace(rawData)
	if len(trimmed) == 0 || string(trimmed) == "null" || trimmed[0] != '{' {
		return nil, errors.New("upstream returned empty download url data")
	}

	// 1. 优先尝试扁平对象结构（data.url 或 data.file_url）。
	var flat openAPIDownEntry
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

	// 2. 解析标准 map 嵌套结构：data.<file_id>.url.url（或 data.<file_id>.url）。
	var byID map[string]openAPIDownEntry
	if err := json.Unmarshal(trimmed, &byID); err != nil {
		return nil, fmt.Errorf("decode download url map: %w", err)
	}

	var chosenID string
	var chosen openAPIDownEntry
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
		return nil, errors.New("upstream response did not include a valid download url")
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

type openAPIOfflineAddItem struct {
	State    flexBool  `json:"state"`
	Code     flexInt64 `json:"code"`
	ErrCode  flexInt64 `json:"errcode"`
	ErrNo    flexInt64 `json:"errno"`
	Message  string    `json:"message"`
	ErrorMsg string    `json:"error_msg"`
	Error    string    `json:"error"`
	InfoHash string    `json:"info_hash"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
}

func (el openAPIOfflineAddItem) toSubmitItem(fallbackURL string) provider.OfflineTaskSubmitItem {
	code := int64(el.Code)
	if code == 0 {
		code = int64(el.ErrCode)
	}
	if code == 0 {
		code = int64(el.ErrNo)
	}
	msg := strings.TrimSpace(el.Message)
	if msg == "" {
		msg = strings.TrimSpace(el.ErrorMsg)
	}
	if msg == "" {
		msg = strings.TrimSpace(el.Error)
	}
	u := strings.TrimSpace(el.URL)
	if u == "" {
		u = fallbackURL
	}
	ok := el.State.val
	if !el.State.set {
		ok = code == 0
	}
	return provider.OfflineTaskSubmitItem{
		URL:      u,
		State:    ok,
		Code:     code,
		Message:  msg,
		InfoHash: strings.TrimSpace(el.InfoHash),
		Name:     strings.TrimSpace(el.Name),
	}
}

func parseOpenAPIOfflineAddItems(rawData json.RawMessage, reqURLs []string) ([]provider.OfflineTaskSubmitItem, error) {
	trimmed := bytes.TrimSpace(rawData)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return []provider.OfflineTaskSubmitItem{}, nil
	}

	var arr []openAPIOfflineAddItem
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, err
		}
	case '{':
		var wrapped struct {
			Result []openAPIOfflineAddItem `json:"result"`
			Tasks  []openAPIOfflineAddItem `json:"tasks"`
		}
		if err := json.Unmarshal(trimmed, &wrapped); err == nil && (len(wrapped.Result) > 0 || len(wrapped.Tasks) > 0) {
			if len(wrapped.Result) > 0 {
				arr = wrapped.Result
			} else {
				arr = wrapped.Tasks
			}
		} else {
			var single openAPIOfflineAddItem
			if err := json.Unmarshal(trimmed, &single); err != nil {
				return nil, err
			}
			arr = []openAPIOfflineAddItem{single}
		}
	default:
		return nil, fmt.Errorf("unexpected add_task_urls data token %q", string(trimmed[:1]))
	}

	out := make([]provider.OfflineTaskSubmitItem, 0, len(arr))
	for i, el := range arr {
		fallbackURL := ""
		if i < len(reqURLs) {
			fallbackURL = reqURLs[i]
		}
		out = append(out, el.toSubmitItem(fallbackURL))
	}
	return out, nil
}

type openAPIOfflineTaskEl struct {
	InfoHash    string      `json:"info_hash"`
	Name        string      `json:"name"`
	Size        flexInt64   `json:"size"`
	URL         string      `json:"url"`
	WpPathID    flexString  `json:"wp_path_id"`
	FileID      flexString  `json:"file_id"`
	Status      flexInt64   `json:"status"`
	PercentDone flexFloat64 `json:"percentDone"`
	AddTime     flexInt64   `json:"add_time"`
	LastUpdate  flexInt64   `json:"last_update"`
}

type flexFloat64 float64

func (f *flexFloat64) UnmarshalJSON(data []byte) error {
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
		*f = flexFloat64(fv)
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
	*f = flexFloat64(fv)
	return nil
}

func clampPercent(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}
