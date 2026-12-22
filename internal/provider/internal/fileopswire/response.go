// Package fileopswire 归一化两个协议的文件管理响应。保留原始数值，避免大整数 ID 经浮点数丢失精度。
package fileopswire

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/CosmoGao/115deck/internal/provider"
)

// Object 延迟解析可能在顶层、data 对象或数组中的字段。
type Object map[string]json.RawMessage

func (o Object) text(keys ...string) string {
	for _, key := range keys {
		v := o[key]
		if len(v) == 0 || string(v) == "null" {
			continue
		}
		if v[0] == '"' {
			var s string
			if json.Unmarshal(v, &s) == nil && s != "" {
				return s
			}
		} else if v[0] >= '0' && v[0] <= '9' || v[0] == '-' || string(v) == "true" || string(v) == "false" {
			return string(v)
		}
	}
	return ""
}

func timestamp(value string) time.Time {
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n > 0 {
		return time.Unix(n, 0).UTC()
	}
	return time.Time{}
}

// ValidID 禁止用逗号、数组下标等把单项请求扩展成批量操作。
func ValidID(id string, allowRoot bool) bool {
	if id == "0" {
		return allowRoot
	}
	if id == "" || id[0] == '0' {
		return false
	}
	_, err := strconv.ParseUint(id, 10, 64)
	return err == nil
}

func ValidateRename(id, name string) error {
	if !ValidID(id, false) {
		return provider.ErrInvalidFileID
	}
	if strings.TrimSpace(name) == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return provider.ErrInvalidName
	}
	return nil
}

func Page(offset, limit int64) url.Values {
	if limit <= 0 {
		limit = 100
	}
	return url.Values{"offset": {strconv.FormatInt(max(offset, 0), 10)}, "limit": {strconv.FormatInt(min(limit, provider.MaxListDirLimit), 10)}}
}

// SafeError 保留分类、状态码和退避时间，避免透传上游回显的文件名、请求地址或认证信息。
func SafeError(err error, ch provider.ChannelType, op string) error {
	if err == nil {
		return nil
	}
	var api *provider.APIError
	if errors.As(err, &api) {
		sentinel := api.Sentinel
		if api.HTTPStatus == 911 {
			sentinel = provider.ErrCaptchaRequired
		}
		if api.HTTPStatus == 404 || api.Code == 430004 || api.Code == 20018 || strings.Contains(api.Message, "不存在") || strings.Contains(strings.ToLower(api.Message), "not found") {
			if !provider.IsRiskTrigger(err) && !provider.IsAuthExpired(err) {
				sentinel = provider.ErrNotFound
			}
		}
		if op == "recycle" && ch == provider.ChannelCookie && sentinel == nil && api.HTTPStatus == 200 {
			sentinel = provider.ErrRecycleWarning
		}
		return &provider.APIError{Channel: ch, Operation: op, HTTPStatus: api.HTTPStatus, Code: api.Code, Sentinel: sentinel, RetryAfter: api.RetryAfter}
	}
	return &provider.APIError{Channel: ch, Operation: op, Message: "file operation request failed", Cause: err}
}

// single 兼容详情对象和单元素数组。多项响应无法确认唯一身份。
func (o Object) single() (Object, error) {
	v, ok := o["data"]
	if !ok {
		return o, nil
	}
	if bytes.Equal(v, []byte("null")) {
		return nil, provider.ErrNotFound
	}
	if len(v) > 0 && v[0] == '[' {
		var items []Object
		if json.Unmarshal(v, &items) != nil || len(items) > 1 {
			return nil, provider.ErrInvalidFileResponse
		}
		if len(items) == 0 {
			return nil, provider.ErrNotFound
		}
		return items[0], nil
	}
	var data Object
	if json.Unmarshal(v, &data) != nil {
		return nil, provider.ErrInvalidFileResponse
	}
	return data, nil
}

func (o Object) FileInfo(ch provider.ChannelType, id string, category bool) (*provider.FileInfo, error) {
	item, err := o.single()
	if err != nil {
		return nil, err
	}
	fileID := item.text("file_id", "fid")
	kind := item.text("file_category", "fc")
	isDir := category || kind == "0" || (fileID == "" && item.text("cid", "category_id") != "")
	if isDir && (fileID == "" || (fileID == "0" && id != "0")) {
		fileID = item.text("cid", "category_id")
	}
	if fileID == "" && len(item) == 0 {
		return nil, provider.ErrNotFound
	}
	if fileID != id || (ch == provider.ChannelOpenAPI && kind != "0" && kind != "1") || (category && kind == "1") {
		return nil, provider.ErrInvalidFileResponse
	}
	parent := item.text("parent_id", "parent_cid", "pid")
	if ch == provider.ChannelCookie && !isDir && item.text("cid") != "" {
		parent = item.text("cid")
	}
	name := item.text("file_name", "category_name", "name", "n")
	if name == "" && id != "0" {
		return nil, provider.ErrInvalidFileResponse
	}
	size, err := strconv.ParseInt(item.text("size_byte", "file_size", "s", "size"), 10, 64)
	if !isDir && (err != nil || size < 0) {
		return nil, provider.ErrInvalidFileResponse
	}
	chain := []provider.PathAncestor{}
	paths := item["paths"]
	if paths == nil {
		paths = item["path"]
	}
	if paths == nil {
		paths = o["path"]
	}
	if paths == nil {
		paths = o["paths"]
	}
	if paths != nil {
		var nodes []Object
		if json.Unmarshal(paths, &nodes) != nil {
			return nil, provider.ErrInvalidFileResponse
		}
		seen := map[string]bool{}
		for i, n := range nodes {
			cid := n.text("file_id", "cid", "category_id", "id", "fid")
			if !ValidID(cid, true) || seen[cid] || (i > 0 && cid == "0") {
				return nil, provider.ErrInvalidFileResponse
			}
			if cid == id {
				if i != len(nodes)-1 {
					return nil, provider.ErrInvalidFileResponse
				}
				break
			}
			seen[cid] = true
			chain = append(chain, provider.PathAncestor{CID: cid, Name: n.text("file_name", "name", "category_name", "n")})
		}
	}
	if len(chain) > 0 {
		last := chain[len(chain)-1].CID
		if parent != "" && parent != last {
			return nil, provider.ErrInvalidFileResponse
		}
		parent = last
	}
	if id != "0" && !ValidID(parent, true) {
		return nil, provider.ErrInvalidFileResponse
	}
	sha := strings.ToUpper(strings.TrimSpace(item.text("sha1", "sha")))
	updated := timestamp(item.text("utime", "user_utime", "te"))
	if updated.IsZero() {
		updated = timestamp(item.text("ptime", "user_ptime", "t"))
	}
	return &provider.FileInfo{FileID: id, ParentCID: parent, Ancestors: chain, Name: name, IsDir: isDir, Size: size,
		SHA1: sha, ChecksumAvailable: sha != "", PickCode: item.text("pick_code", "pc"), UpdatedAt: updated, ChannelUsed: ch}, nil
}

// WriteResult 逐项核对内层状态，特别是还原时按回收项 ID 返回的独立结果。
func (o Object) WriteResult(id string, ch provider.ChannelType, op string, mapError func(string, int, int64, string) error) (string, error) {
	if o.text("state") != "true" && o.text("state") != "1" {
		return "", provider.ErrInvalidFileResponse
	}
	data, err := o.single()
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return "", err
	}
	// 还原回执可能按回收项 ID 分组，不能将其他项的成功视为本项成功。
	if op == "revertRecycle" {
		for key := range data {
			if ValidID(key, true) && key != id {
				return "", provider.ErrInvalidFileResponse
			}
		}
	}
	if raw, ok := data[id]; ok && len(raw) > 0 && raw[0] == '{' {
		var inner Object
		if json.Unmarshal(raw, &inner) != nil {
			return "", provider.ErrInvalidFileResponse
		}
		if op == "revertRecycle" && inner.text("state") == "" {
			return "", provider.ErrInvalidFileResponse
		}
		data = inner
	}
	if op == "recycle" {
		for _, obj := range []Object{o, data} {
			if warn := obj.text("warn", "warning", "warn_code"); warn != "" && warn != "0" && warn != "false" {
				return "", provider.ErrRecycleWarning
			}
		}
	}
	state := data.text("state")
	code, err := data.errorCode()
	if err != nil {
		return "", err
	}
	if (state != "" && state != "1" && state != "true") || code != 0 {
		return "", SafeError(mapError(op, 200, code, data.text("error", "message", "error_msg")), ch, op)
	}
	rid := data.text("recycle_item_id", "rid", "tid", "id")
	if rid == "" {
		rid = o.text("recycle_item_id", "rid", "tid", "id")
	}
	if op == "recycle" && rid != "" && !ValidID(rid, false) {
		return "", provider.ErrInvalidFileResponse
	}
	return rid, nil
}

// RecycleBin 兼容顶层列表、嵌套列表和按数字键排列的对象。缺少锁状态不能证明可恢复。
func (o Object) RecycleBin(ch provider.ChannelType, page url.Values) (*provider.RecycleBinListing, error) {
	raw := o["data"]
	if raw == nil {
		raw = o["list"]
	}
	meta := o
	if len(raw) > 0 && raw[0] == '{' {
		var nested Object
		if json.Unmarshal(raw, &nested) != nil {
			return nil, provider.ErrInvalidFileResponse
		}
		meta = nested
		raw = nested["list"]
		if raw == nil {
			raw = nested["data"]
		}
	}
	read := func(key string) string {
		if _, ok := meta[key]; ok {
			return meta.text(key)
		}
		return o.text(key)
	}
	if o.text("state") != "true" && o.text("state") != "1" && !(ch == provider.ChannelCookie && o.text("errno") == "0" && o.text("state") == "") {
		return nil, provider.ErrInvalidFileResponse
	}
	locked := read("rb_pass")
	if top := o.text("rb_pass"); top == "1" || top == "true" {
		locked = top
	}
	if locked != "0" && locked != "1" && locked != "false" && locked != "true" {
		return nil, provider.ErrInvalidFileResponse
	}
	offset, _ := strconv.ParseInt(page.Get("offset"), 10, 64)
	limit, _ := strconv.ParseInt(page.Get("limit"), 10, 64)
	result := &provider.RecycleBinListing{ChannelUsed: ch, PasswordLocked: locked == "1" || locked == "true", Offset: offset, Limit: limit, Entries: []provider.RecycleBinEntry{}}
	if count := read("count"); count != "" {
		n, err := strconv.ParseInt(count, 10, 64)
		if err != nil || n < 0 {
			return nil, provider.ErrInvalidFileResponse
		}
		result.Total = n
	}
	if result.PasswordLocked {
		return result, nil
	}
	var entries []Object
	if raw != nil && string(raw) != "null" {
		if json.Unmarshal(raw, &entries) != nil {
			return nil, provider.ErrInvalidFileResponse
		}
	} else {
		var keys []int
		for key := range meta {
			if k, err := strconv.Atoi(key); err == nil && k >= 0 {
				keys = append(keys, k)
			}
		}
		sort.Ints(keys)
		for _, k := range keys {
			var entry Object
			if json.Unmarshal(meta[strconv.Itoa(k)], &entry) != nil {
				return nil, provider.ErrInvalidFileResponse
			}
			entries = append(entries, entry)
		}
		if len(keys) == 0 && read("count") != "0" {
			return nil, provider.ErrInvalidFileResponse
		}
	}
	for _, item := range entries {
		id := item.text("id", "rid", "tid")
		size, err := strconv.ParseInt(item.text("file_size", "size", "s"), 10, 64)
		if !ValidID(id, false) || err != nil || size < 0 {
			return nil, provider.ErrInvalidFileResponse
		}
		result.Entries = append(result.Entries, provider.RecycleBinEntry{
			ID: id, CID: item.text("cid", "parent_id"), ParentName: item.text("parent_name"), Name: item.text("file_name", "name", "n"),
			Size: size, SHA1: strings.ToUpper(strings.TrimSpace(item.text("sha1", "sha"))), PickCode: item.text("pick_code", "pc"), DeletedAt: timestamp(item.text("dtime")),
		})
	}
	if read("count") == "" {
		result.Total = offset + int64(len(entries))
	}
	result.HasMore = offset+int64(len(entries)) < result.Total
	if result.HasMore && len(entries) == 0 {
		return nil, provider.ErrInvalidFileResponse
	}
	return result, nil
}

// CheckCode 防止上游同时返回成功标志与非零错误码时误记成功。
func (o Object) CheckCode(op string, mapError func(string, int, int64, string) error) error {
	code, err := o.errorCode()
	if err != nil {
		return err
	}
	if code != 0 {
		return mapError(op, 200, code, o.text("message"))
	}
	return nil
}

func (o Object) errorCode() (int64, error) {
	for _, key := range []string{"errno", "errNo", "errcode", "code"} {
		if _, ok := o[key]; !ok {
			continue
		}
		code, err := strconv.ParseInt(o.text(key), 10, 64)
		if err != nil {
			return 0, provider.ErrInvalidFileResponse
		}
		if code != 0 {
			return code, nil
		}
	}
	return 0, nil
}
