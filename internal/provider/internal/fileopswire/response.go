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

func (o Object) FileInfo(ch provider.ChannelType, id string, category bool, mapError errorMapper) (*provider.FileInfo, error) {
	op := "getFileInfo"
	if category {
		op = "getCategory"
	}
	if err := o.CheckStatus(ch, op, mapError); err != nil {
		return nil, err
	}
	item, err := o.single()
	if err != nil {
		return nil, err
	}
	if err := item.CheckStatus(ch, op, mapError); err != nil {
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
	// Cookie 文件的 cid 也是父目录。目录的 cid 则代表自身，不能参与父目录校验。
	parentKeys := []string{"parent_id", "parent_cid", "pid"}
	if ch == provider.ChannelCookie && !isDir {
		parentKeys = append(parentKeys, "cid")
	}
	var parent string
	for _, key := range parentKeys {
		if _, ok := item[key]; !ok {
			continue
		}
		candidate := item.text(key)
		if !ValidID(candidate, true) || (parent != "" && parent != candidate) {
			return nil, provider.ErrInvalidFileResponse
		}
		parent = candidate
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

type errorMapper func(string, int, int64, string) error

// CheckStatus 每层独立校验。业务错误优先于成功标志、列表内容和回收站锁状态。
func (o Object) CheckStatus(ch provider.ChannelType, op string, mapError errorMapper) error {
	code, err := o.errorCode()
	if err != nil {
		return err
	}
	_, hasState := o["state"]
	state := o.text("state")
	if code != 0 || (hasState && (state == "0" || state == "false")) {
		if mapError == nil {
			return provider.ErrInvalidFileResponse
		}
		return provider.SafeFileOpError(mapError(op, 200, code, o.text("error", "message", "error_msg")), ch, op)
	}
	if hasState && state != "true" && state != "1" {
		return provider.ErrInvalidFileResponse
	}
	return nil
}

// 各警告字段独立生效，只有明确的零值才能排除警告。
func (o Object) hasRecycleWarning() bool {
	for _, key := range []string{"warn", "warning", "warn_code"} {
		if _, ok := o[key]; !ok {
			continue
		}
		if warn := o.text(key); warn != "0" && warn != "false" {
			return true
		}
	}
	return false
}

// WriteResult 逐项核对内层状态，特别是还原时按回收项 ID 返回的独立结果。
func (o Object) WriteResult(id string, ch provider.ChannelType, op string, mapError errorMapper) (string, error) {
	if err := o.CheckStatus(ch, op, mapError); err != nil {
		return "", err
	}
	if o.text("state") != "true" && o.text("state") != "1" {
		return "", provider.ErrInvalidFileResponse
	}
	data, err := o.single()
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		return "", err
	}
	if err := data.CheckStatus(ch, op, mapError); err != nil {
		return "", err
	}
	// OpenAPI 的还原回执按回收项 ID 分组。Cookie 允许只返回顶层成功标志。
	// 一旦返回分项结果，两端都必须有且仅有本项，并且其状态明确成功。
	raw, keyed := data[id]
	if op == "revertRecycle" {
		if !keyed && (ch == provider.ChannelOpenAPI || o["data"] != nil) {
			return "", provider.ErrInvalidFileResponse
		}
		for key := range data {
			if ValidID(key, true) && key != id {
				return "", provider.ErrInvalidFileResponse
			}
		}
	}
	item := data
	if keyed {
		var inner Object
		if json.Unmarshal(raw, &inner) != nil || inner == nil {
			return "", provider.ErrInvalidFileResponse
		}
		if err := inner.CheckStatus(ch, op, mapError); err != nil {
			return "", err
		}
		if op == "revertRecycle" && inner["state"] == nil {
			return "", provider.ErrInvalidFileResponse
		}
		item = inner
	}
	if op == "recycle" && (o.hasRecycleWarning() || data.hasRecycleWarning() || item.hasRecycleWarning()) {
		return "", provider.ErrRecycleWarning
	}
	rid := item.text("recycle_item_id", "rid", "tid", "id")
	if rid == "" {
		rid = o.text("recycle_item_id", "rid", "tid", "id")
	}
	if op == "recycle" && rid != "" && !ValidID(rid, false) {
		return "", provider.ErrInvalidFileResponse
	}
	return rid, nil
}

// RecycleBin 兼容顶层列表、嵌套列表和按数字键排列的对象。缺少锁状态不能证明可恢复。
func (o Object) RecycleBin(ch provider.ChannelType, page url.Values, mapError errorMapper) (*provider.RecycleBinListing, error) {
	if err := o.CheckStatus(ch, "listRecycleBin", mapError); err != nil {
		return nil, err
	}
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
		if err := nested.CheckStatus(ch, "listRecycleBin", mapError); err != nil {
			return nil, err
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
	// 各层都必须可判定。任一层锁定即锁定，不能用另一层的零值覆盖异常或锁定。
	var known, locked bool
	for _, obj := range []Object{o, meta} {
		if _, ok := obj["rb_pass"]; !ok {
			continue
		}
		known = true
		switch obj.text("rb_pass") {
		case "1", "true":
			locked = true
		case "0", "false":
		default:
			return nil, provider.ErrInvalidFileResponse
		}
	}
	if !known {
		return nil, provider.ErrInvalidFileResponse
	}
	offset, _ := strconv.ParseInt(page.Get("offset"), 10, 64)
	limit, _ := strconv.ParseInt(page.Get("limit"), 10, 64)
	result := &provider.RecycleBinListing{ChannelUsed: ch, PasswordLocked: locked, Offset: offset, Limit: limit, Entries: []provider.RecycleBinEntry{}}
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
		if err := item.CheckStatus(ch, "listRecycleBin", mapError); err != nil {
			return nil, err
		}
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
