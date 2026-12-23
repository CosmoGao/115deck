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

// 同名字段不能以后一个值覆盖前一个，否则会丢掉冲突的列表、身份或警告。
func (o *Object) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return provider.ErrInvalidFileResponse
	}
	obj := Object{}
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok || obj[key] != nil {
			return provider.ErrInvalidFileResponse
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return provider.ErrInvalidFileResponse
		}
		obj[key] = value
	}
	if token, err := d.Token(); err != nil || token != json.Delim('}') {
		return provider.ErrInvalidFileResponse
	}
	*o = obj
	return nil
}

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

// 同一 ID 的别名一旦出现就必须有效且一致，缺失时返回空串。
func (o Object) consistentID(keys ...string) (string, error) {
	var id string
	for _, key := range keys {
		if _, ok := o[key]; !ok {
			continue
		}
		value := o.text(key)
		if !ValidID(value, true) || (id != "" && id != value) {
			return "", provider.ErrInvalidFileResponse
		}
		id = value
	}
	return id, nil
}

// 空数组和 null 不能遮蔽后续路径。非法类型则必须中止。
func detailPath(item, outer Object) ([]Object, error) {
	for _, raw := range []json.RawMessage{item["paths"], item["path"], outer["path"], outer["paths"]} {
		if raw == nil {
			continue
		}
		var nodes []Object
		if json.Unmarshal(raw, &nodes) != nil {
			return nil, provider.ErrInvalidFileResponse
		}
		if len(nodes) > 0 {
			return nodes, nil
		}
	}
	return nil, nil
}

// 类型可缺省，但凡是目录节点，所有显式类型字段都必须表示目录。
func (o Object) validDirectoryKind() bool {
	for _, key := range []string{"file_category", "fc"} {
		if _, ok := o[key]; ok && o.text(key) != "0" {
			return false
		}
	}
	return true
}

// 单独返回被剔除的自身节点，供调用方核实身份和目录类型。
func parsePath(item, outer Object, selfID string, allowTrailingSelf bool) ([]provider.PathAncestor, Object, error) {
	nodes, err := detailPath(item, outer)
	if err != nil {
		return nil, nil, err
	}
	chain := make([]provider.PathAncestor, 0, len(nodes))
	seen := make(map[string]bool, len(nodes))
	for i, node := range nodes {
		cid, err := node.consistentID("file_id", "cid", "category_id", "id", "fid")
		if err != nil || cid == "" || seen[cid] || (i > 0 && cid == "0") {
			return nil, nil, provider.ErrInvalidFileResponse
		}
		// p_cid 不是父目录 ID。尾项为自身时也须先核对父子关系。
		parent, err := node.consistentID("pid", "parent_id", "parent_cid")
		expected := ""
		if i > 0 {
			expected = chain[i-1].CID
		} else if cid == "0" {
			expected = "0"
		}
		if err != nil || parent != "" && expected != "" && parent != expected {
			return nil, nil, provider.ErrInvalidFileResponse
		}
		if cid == selfID {
			if !allowTrailingSelf || i != len(nodes)-1 {
				return nil, nil, provider.ErrInvalidFileResponse
			}
			return chain, node, nil
		}
		// 允许剔除的尾项可能是目标文件，只有保留的祖先必须为目录。
		if !node.validDirectoryKind() {
			return nil, nil, provider.ErrInvalidFileResponse
		}
		seen[cid] = true
		chain = append(chain, provider.PathAncestor{CID: cid, Name: node.text("file_name", "name", "category_name", "n")})
	}
	return chain, nil, nil
}

func (o Object) checkedDetail(ch provider.ChannelType, op string, mapError errorMapper) (Object, error) {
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
	return item, nil
}

// 只把明确的空列表或已知缺失码用于回收核验。空对象、无标识统计和
// 含其他身份字段的响应都不能证明按 ID 查询未命中。
func (o Object) confirmsMissing() bool {
	state := o.text("state")
	code, err := o.errorCode(true)
	if err != nil {
		return false
	}
	for key := range o {
		switch key {
		case "state", "errno", "errNo", "errcode", "code", "data":
		case "error", "error_msg", "message":
			// 缺失码也不应遮蔽查询失败等矛盾文案。
			if code != 0 {
				switch strings.ToLower(strings.TrimSpace(o.text(key))) {
				case "", "not found", "file not found", "文件不存在", "目录不存在":
				default:
					return false
				}
			}
		case "count":
			if o.text(key) != "0" {
				return false
			}
		default:
			return false
		}
	}
	data := o["data"]
	empty := len(data) > 0 && data[0] == '[' && len(bytes.TrimSpace(data[1:len(data)-1])) == 0
	if code == 0 {
		return (state == "true" || state == "1") && empty
	}
	return (code == 430004 || code == 20018) && (o["state"] == nil || state == "false" || state == "0") &&
		(data == nil || empty || string(data) == "null")
}

// 详情和目录补查都必须核对全部身份字段。目录的 id 只用于排除矛盾，不能单独证明身份。
func (o Object) matchesDetailID(id string, isDir bool) (bool, error) {
	keys := []string{"file_id", "fid"}
	if isDir {
		if o["id"] != nil && o.text("id") != id {
			return false, provider.ErrInvalidFileResponse
		}
		keys = append(keys, "cid", "category_id")
	}
	got, err := o.consistentID(keys...)
	if err != nil || got != "" && got != id {
		return false, provider.ErrInvalidFileResponse
	}
	return got != "", nil
}

func (o Object) FileInfo(ch provider.ChannelType, id string, category bool, mapError errorMapper) (*provider.FileInfo, error) {
	op := "getFileInfo"
	if category {
		op = "getCategory"
	}
	item, err := o.checkedDetail(ch, op, mapError)
	if errors.Is(err, provider.ErrNotFound) && !o.confirmsMissing() {
		return nil, provider.ErrInvalidFileResponse
	}
	if err != nil {
		return nil, err
	}
	kind := item.text("file_category", "fc")
	isDir := category || kind == "0" || (item.text("file_id", "fid") == "" && item.text("cid", "category_id") != "")
	matched, err := item.matchesDetailID(id, isDir)
	if err != nil || !matched || (ch == provider.ChannelOpenAPI && kind != "0" && kind != "1") ||
		isDir && !item.validDirectoryKind() {
		return nil, provider.ErrInvalidFileResponse
	}
	// Cookie 文件的 cid 也是父目录。目录的 cid 则代表自身，不能参与父目录校验。
	parentKeys := []string{"parent_id", "parent_cid", "pid"}
	if ch == provider.ChannelCookie && !isDir {
		parentKeys = append(parentKeys, "cid")
	}
	parent, err := item.consistentID(parentKeys...)
	if err != nil {
		return nil, err
	}
	name := item.text("file_name", "category_name", "name", "n")
	if name == "" && id != "0" {
		return nil, provider.ErrInvalidFileResponse
	}
	size, err := strconv.ParseInt(item.text("size_byte", "file_size", "s", "size"), 10, 64)
	if !isDir && (err != nil || size < 0) {
		return nil, provider.ErrInvalidFileResponse
	}
	chain, self, err := parsePath(item, o, id, true)
	// 回溯时目录自身也会拼入祖先链，不能因剔除尾项而漏掉文件标记。
	if err != nil || isDir && !self.validDirectoryKind() {
		return nil, provider.ErrInvalidFileResponse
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
	info := &provider.FileInfo{FileID: id, ParentCID: parent, Ancestors: chain, Name: name, IsDir: isDir, Size: size,
		SHA1: sha, ChecksumAvailable: sha != "", PickCode: item.text("pick_code", "pc"), UpdatedAt: updated, ChannelUsed: ch}
	// 目录详情也可能在外层回显身份或父目录，不允许与用于授权的单项矛盾。
	if isDir && o["data"] != nil {
		if _, err := o.categoryMatch(info); err != nil {
			return nil, err
		}
	}
	return info, nil
}

// categoryMatch 逐项核对已有详情。类型和父目录只能排除矛盾，不能独立证明身份。
func (o Object) categoryMatch(info *provider.FileInfo) (bool, error) {
	matched, err := o.matchesDetailID(info.FileID, info.IsDir)
	if err != nil {
		return false, err
	}
	kind := "1"
	parentKeys := []string{"parent_id", "parent_cid", "pid"}
	if info.IsDir {
		kind = "0"
	} else {
		parentKeys = append(parentKeys, "cid")
	}
	for _, field := range []struct {
		keys     []string
		want     string
		identity bool
	}{
		{[]string{"file_name", "category_name", "name", "n"}, info.Name, true},
		{[]string{"pick_code", "pc"}, info.PickCode, true},
		{[]string{"sha1", "sha"}, info.SHA1, true},
		{[]string{"file_category", "fc"}, kind, false},
		{parentKeys, info.ParentCID, false},
	} {
		if field.want == "" {
			continue
		}
		for _, key := range field.keys {
			if _, ok := o[key]; !ok {
				continue
			}
			value := o.text(key)
			if value != field.want && !((key == "sha1" || key == "sha") && strings.EqualFold(value, field.want)) {
				return false, provider.ErrInvalidFileResponse
			}
			matched = matched || field.identity
		}
	}
	return matched, nil
}

func completePath(chain []provider.PathAncestor, parentCID string) bool {
	return len(chain) > 0 && chain[0].CID == "0" && chain[len(chain)-1].CID == parentCID
}

// CategoryAncestors 只从同一对象的补查结果提取祖先，不用展示用的 size 覆盖字节数。
func (o Object) CategoryAncestors(info *provider.FileInfo, mapError errorMapper) ([]provider.PathAncestor, error) {
	item, err := o.checkedDetail(provider.ChannelCookie, "getCategory", mapError)
	if err != nil {
		return nil, err
	}
	if len(item) == 0 {
		return nil, provider.ErrNotFound
	}
	verified, err := item.categoryMatch(info)
	if err != nil {
		return nil, err
	}
	if _, nested := o["data"]; nested {
		matched, err := o.categoryMatch(info)
		if err != nil {
			return nil, err
		}
		verified = verified || matched
	}
	chain, self, err := parsePath(item, o, info.FileID, true)
	if err != nil || len(chain) == 0 && self == nil {
		return nil, err
	}
	if (!verified && self == nil) || (info.IsDir && !self.validDirectoryKind()) || !completePath(chain, info.ParentCID) {
		return nil, provider.ErrInvalidFileResponse
	}
	return chain, nil
}

// DirPathAncestors 只核对父目录的面包屑，列表数据不参与构造路径。
func (o Object) DirPathAncestors(selfID, parentCID string, mapError errorMapper) ([]provider.PathAncestor, error) {
	if err := o.CheckStatus(provider.ChannelCookie, "listDir", mapError); err != nil {
		return nil, err
	}
	id, err := o.consistentID("cid", "category_id")
	if err != nil || id != "" && id != parentCID {
		return nil, provider.ErrInvalidFileResponse
	}
	chain, _, err := parsePath(nil, o, selfID, false)
	if err != nil || len(chain) == 0 {
		return nil, err
	}
	if !completePath(chain, parentCID) {
		return nil, provider.ErrInvalidFileResponse
	}
	return chain, nil
}

type errorMapper func(string, int, int64, string) error

// 只从错误对象提取认证或风控信号。其余未知结构一律不能用作成功或缺失的证据。
func (o Object) checkErrorFields(ch provider.ChannelType, op string, success bool, mapError errorMapper) error {
	for _, key := range []string{"error", "error_msg", "message"} {
		raw := o[key]
		if raw == nil {
			continue
		}
		if raw[0] == '{' && mapError != nil {
			var info Object
			if json.Unmarshal(raw, &info) == nil {
				n, _ := info.errorCode(false)
				msg := strings.Join([]string{info.text("error"), info.text("message"), info.text("error_msg")}, " ")
				cause := mapError(op, 200, n, msg)
				if provider.IsRiskTrigger(cause) || provider.IsAuthExpired(cause) {
					return provider.SafeFileOpError(cause, ch, op)
				}
			}
		}
		if raw[0] != '"' {
			return provider.ErrInvalidFileResponse
		}
		if success && o.text(key) != "" {
			// 普通成功消息不代表报错。错误字段本身必须为空。
			if key == "message" && (strings.EqualFold(o.text(key), "ok") || strings.EqualFold(o.text(key), "success")) {
				continue
			}
			return provider.ErrInvalidFileResponse
		}
	}
	return nil
}

// CheckStatus 每层独立校验。业务错误优先于成功标志、列表内容和回收站锁状态。
func (o Object) CheckStatus(ch provider.ChannelType, op string, mapError errorMapper) error {
	_, hasState := o["state"]
	state := o.text("state")
	receiptOp := op == "getFileInfo" || op == "getCategory" || op == "recycle" || op == "listRecycleBin"
	// 仅 Cookie 明确成功的详情和移入允许 errno 为空串，其余码仍逐一检查。
	allowEmpty := ch == provider.ChannelCookie && (state == "true" || state == "1") &&
		(op == "getFileInfo" || op == "getCategory" || op == "recycle")
	code, err := o.errorCode(allowEmpty)
	msg := strings.TrimSpace(strings.Join([]string{o.text("error"), o.text("message"), o.text("error_msg")}, " "))
	// 空列表和成功标志不能掩盖同一响应中的认证或风控提示。
	if receiptOp && mapError != nil && msg != "" && (err != nil || code == 0) {
		cause := mapError(op, 200, 0, msg)
		if provider.IsAuthExpired(cause) || provider.IsRiskTrigger(cause) {
			return provider.SafeFileOpError(cause, ch, op)
		}
	}
	if err != nil {
		// 冲突的业务字段仍须优先处理认证和风控，不能用错误响应继续读回。
		if mapError != nil {
			for _, key := range []string{"errno", "errNo", "errcode", "code"} {
				n, _ := strconv.ParseInt(o.text(key), 10, 64)
				cause := mapError(op, 200, n, "")
				if provider.IsAuthExpired(cause) || provider.IsRiskTrigger(cause) {
					return provider.SafeFileOpError(cause, ch, op)
				}
			}
		}
		return err
	}
	var businessErr error
	if code != 0 || (hasState && (state == "0" || state == "false")) {
		if mapError == nil {
			return provider.ErrInvalidFileResponse
		}
		businessErr = provider.SafeFileOpError(mapError(op, 200, code, msg), ch, op)
		if provider.IsRiskTrigger(businessErr) || provider.IsAuthExpired(businessErr) {
			return businessErr
		}
	}
	if receiptOp {
		if err := o.checkErrorFields(ch, op, businessErr == nil, mapError); err != nil {
			return err
		}
	}
	if businessErr != nil {
		return businessErr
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
func (o Object) WriteResult(id, parentCID string, ch provider.ChannelType, op string, mapError errorMapper) (string, error) {
	if err := o.CheckStatus(ch, op, mapError); err != nil {
		return "", err
	}
	if o.text("state") != "true" && o.text("state") != "1" {
		return "", provider.ErrInvalidFileResponse
	}
	data, err := o.single()
	if ch == provider.ChannelCookie && op == "recycle" && string(o["data"]) == `""` {
		// 空串仅表示没有分项载荷。仍需检查顶层 ID，随后读回确认。
		data, err = nil, nil
	}
	if err != nil && !errors.Is(err, provider.ErrNotFound) {
		if op == "recycle" && o.hasRecycleWarning() {
			return "", provider.ErrRecycleWarning
		}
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
	if op == "recycle" {
		return o.recycleReceipt(id, parentCID, data, item)
	}
	rid := item.text("recycle_item_id", "rid", "tid", "id")
	if rid == "" {
		rid = o.text("recycle_item_id", "rid", "tid", "id")
	}
	return rid, nil
}

// 移入可能只有顶层成功标志。若有分项，必须属于本文件，所有回执 ID 都要一致。
func (o Object) recycleReceipt(id, parentCID string, data, item Object) (string, error) {
	if !ValidID(parentCID, true) {
		return "", provider.ErrInvalidFileResponse
	}
	// 只接受外层、单个 data 载荷和该文件 ID 对应的分项。禁止隐藏的第二份分项。
	parts := []Object{o}
	if o["data"] != nil && data != nil {
		parts = append(parts, data)
	}
	keyedAt := -1
	if data[id] != nil {
		keyedAt = len(parts) - 1
		parts = append(parts, item)
	}
	var rid string
	for level, part := range parts {
		if part.hasRecycleWarning() {
			return "", provider.ErrRecycleWarning
		}
		for key := range part {
			switch key {
			case "state", "errno", "errNo", "errcode", "code", "error", "error_msg", "message",
				"warn", "warning", "warn_code", "file_id", "fid", "file_ids", "parent_id", "parent_cid", "pid", "cid",
				"recycle_item_id", "rid", "tid", "id":
			case "data":
				if level != 0 {
					return "", provider.ErrInvalidFileResponse
				}
			default:
				if key != id || level != keyedAt {
					return "", provider.ErrInvalidFileResponse
				}
			}
		}
		parent, err := part.consistentID("parent_id", "parent_cid", "pid", "cid")
		if err != nil || parent != "" && parent != parentCID {
			return "", provider.ErrInvalidFileResponse
		}
		source, err := part.consistentID("file_id", "fid", "file_ids")
		if err != nil || source != "" && source != id {
			return "", provider.ErrInvalidFileResponse
		}
		value, err := part.consistentID("recycle_item_id", "rid", "tid", "id")
		if err != nil || value == "0" || value != "" && rid != "" && value != rid {
			return "", provider.ErrInvalidFileResponse
		}
		if value != "" {
			rid = value
		}
	}
	// 空列表与 Cookie 空串表示无分项。非空载荷中缺少身份和状态的对象不可采信。
	if string(o["data"]) == "null" || (o["data"] != nil || keyedAt >= 0) && item != nil &&
		item.text("state", "file_id", "fid", "rid", "tid", "recycle_item_id", "id") == "" {
		return "", provider.ErrInvalidFileResponse
	}
	return rid, nil
}

// 每层只能有一个列表来源。数组、嵌套对象和数字键不能相互遮蔽。
func (o Object) binPayload() (json.RawMessage, []int, error) {
	// 列表级的源文件标识无法归属到具体分项。
	if o["file_id"] != nil || o["fid"] != nil || o["file_ids"] != nil {
		return nil, nil, provider.ErrInvalidFileResponse
	}
	raw := o["data"]
	if list := o["list"]; list != nil {
		if raw != nil {
			return nil, nil, provider.ErrInvalidFileResponse
		}
		raw = list
	}
	if string(raw) == "null" {
		return nil, nil, provider.ErrInvalidFileResponse
	}
	var keys []int
	for key, value := range o {
		if key == "data" || key == "list" {
			continue
		}
		if key == "" || key[0] < '0' || key[0] > '9' {
			if value[0] == '[' || value[0] == '{' {
				return nil, nil, provider.ErrInvalidFileResponse
			}
			continue
		}
		n, err := strconv.Atoi(key)
		if raw != nil || err != nil || strconv.Itoa(n) != key {
			return nil, nil, provider.ErrInvalidFileResponse
		}
		keys = append(keys, n)
	}
	sort.Ints(keys)
	return raw, keys, nil
}

// 名称按原文一致，大小按字节数一致。不能因某个别名先匹配就忽略其他值。
func (o Object) binNameSize() (string, int64, error) {
	var name string
	for _, key := range []string{"file_name", "name", "n"} {
		if raw := o[key]; raw != nil {
			var v string
			if json.Unmarshal(raw, &v) != nil || v == "" || name != "" && name != v {
				return "", 0, provider.ErrInvalidFileResponse
			}
			name = v
		}
	}
	size := int64(-1)
	for _, key := range []string{"file_size", "size", "s"} {
		if o[key] != nil {
			v, err := strconv.ParseInt(o.text(key), 10, 64)
			if err != nil || v < 0 || size >= 0 && size != v {
				return "", 0, provider.ErrInvalidFileResponse
			}
			size = v
		}
	}
	// 普通文件列表的别名只用于排除矛盾，不能替代回收站字段。
	if size < 0 || o["fn"] != nil && o.text("fn") != name {
		return "", 0, provider.ErrInvalidFileResponse
	}
	for _, key := range []string{"size_byte", "fs"} {
		if o[key] != nil && o.text(key) != strconv.FormatInt(size, 10) {
			return "", 0, provider.ErrInvalidFileResponse
		}
	}
	return name, size, nil
}

// rb_pass 可省略在某一层，但显式给出时必须能判定。分项只能收紧列表的锁状态。
func (o Object) binLocked() (bool, error) {
	if o["rb_pass"] == nil {
		return false, nil
	}
	switch o.text("rb_pass") {
	case "1", "true":
		return true, nil
	case "0", "false":
		return false, nil
	default:
		return false, provider.ErrInvalidFileResponse
	}
}

// RecycleBin 兼容顶层列表、嵌套列表和按数字键排列的对象。缺少锁状态不能证明可恢复。
func (o Object) RecycleBin(ch provider.ChannelType, page url.Values, mapError errorMapper) (*provider.RecycleBinListing, error) {
	if err := o.CheckStatus(ch, "listRecycleBin", mapError); err != nil {
		return nil, err
	}
	raw, keys, err := o.binPayload()
	if err != nil {
		return nil, err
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
		raw, keys, err = nested.binPayload()
		if err != nil {
			return nil, err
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
	if o["rb_pass"] == nil && meta["rb_pass"] == nil {
		return nil, provider.ErrInvalidFileResponse
	}
	outerLocked, err := o.binLocked()
	if err != nil {
		return nil, err
	}
	innerLocked, err := meta.binLocked()
	if err != nil {
		return nil, err
	}
	offset, _ := strconv.ParseInt(page.Get("offset"), 10, 64)
	limit, _ := strconv.ParseInt(page.Get("limit"), 10, 64)
	result := &provider.RecycleBinListing{ChannelUsed: ch, PasswordLocked: outerLocked || innerLocked, Offset: offset, Limit: limit, Entries: []provider.RecycleBinEntry{}}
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
	if raw != nil {
		if json.Unmarshal(raw, &entries) != nil {
			return nil, provider.ErrInvalidFileResponse
		}
	} else {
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
		// 分项仅支持平铺字段，不能忽略嵌套载荷中的锁或源文件标识。
		for _, value := range item {
			if value[0] == '[' || value[0] == '{' {
				return nil, provider.ErrInvalidFileResponse
			}
		}
		locked, err := item.binLocked()
		if err != nil {
			return nil, err
		}
		result.PasswordLocked = result.PasswordLocked || locked
	}
	if result.PasswordLocked {
		return result, nil
	}
	for _, item := range entries {
		if item.hasRecycleWarning() || item["sha1"] != nil && item["sha"] != nil && !strings.EqualFold(item.text("sha1"), item.text("sha")) {
			return nil, provider.ErrInvalidFileResponse
		}
		id, err := item.consistentID("id", "rid", "tid", "recycle_item_id")
		if err != nil {
			return nil, err
		}
		// 回收项 ID 与源文件 ID 属于不同字段。只有完全缺省时才允许无源 ID 核验。
		source, err := item.consistentID("file_id", "fid")
		if err != nil || source == "0" || item["file_ids"] != nil {
			return nil, provider.ErrInvalidFileResponse
		}
		parent, err := item.consistentID("cid", "parent_id", "parent_cid", "pid")
		if err != nil {
			return nil, err
		}
		name, size, err := item.binNameSize()
		if !ValidID(id, false) || err != nil {
			return nil, provider.ErrInvalidFileResponse
		}
		result.Entries = append(result.Entries, provider.RecycleBinEntry{
			ID: id, SourceFileID: source, CID: parent, ParentName: item.text("parent_name"), Name: name,
			Size: size, SHA1: strings.ToUpper(strings.TrimSpace(item.text("sha1", "sha"))), PickCode: item.text("pick_code", "pc"), DeletedAt: timestamp(item.text("dtime")),
		})
	}
	// 无总数不能证明读完了所有页，不能据此计算写前或写后摘要。
	if o.hasRecycleWarning() || meta.hasRecycleWarning() || read("count") == "" || o["count"] != nil && o.text("count") != read("count") ||
		meta["offset"] != nil && meta.text("offset") != page.Get("offset") ||
		o["offset"] != nil && o.text("offset") != page.Get("offset") {
		return nil, provider.ErrInvalidFileResponse
	}
	end := offset + int64(len(entries))
	result.HasMore = end < result.Total
	for _, obj := range []Object{o, meta} {
		if obj["has_more"] != nil {
			switch obj.text("has_more") {
			case "1", "true":
				if !result.HasMore {
					return nil, provider.ErrInvalidFileResponse
				}
			case "0", "false":
				if result.HasMore {
					return nil, provider.ErrInvalidFileResponse
				}
			default:
				return nil, provider.ErrInvalidFileResponse
			}
		}
	}
	if end > result.Total || result.HasMore && len(entries) == 0 {
		return nil, provider.ErrInvalidFileResponse
	}
	return result, nil
}

func (o Object) errorCode(allowEmpty bool) (int64, error) {
	var result int64
	var invalid bool
	for _, key := range []string{"errno", "errNo", "errcode", "code"} {
		if _, ok := o[key]; !ok || allowEmpty && key == "errno" && string(o[key]) == `""` {
			continue
		}
		code, err := strconv.ParseInt(o.text(key), 10, 64)
		if err != nil {
			invalid = true
			continue
		}
		switch code {
		case 405, 429, 911, 700001:
			return code, nil
		case 0:
			continue
		}
		if result != 0 && result != code {
			invalid = true
		}
		result = code
	}
	if invalid {
		return 0, provider.ErrInvalidFileResponse
	}
	return result, nil
}
