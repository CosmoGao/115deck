package transfer

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// PrepareCallbackHeaders 校验并按阿里云 OSS 规范对 115 下发的 x-oss-callback 与 x-oss-callback-var 做 Base64 编码。
// - 若输入本身为原始 JSON 对象字符串（以 '{' 开头），在校验为合法 JSON 对象后原样按字节 Base64 编码，不改写任何字段；
// - 若输入已是 Base64 编码的 JSON 对象字符串，校验解码结果为合法 JSON 对象后原样透传；
// - callback 为 115 必需项，缺失直接返回 ErrMissingCallback；callbackVar 可选。
func PrepareCallbackHeaders(callback, callbackVar string) (encodedCallback, encodedCallbackVar string, err error) {
	encodedCallback, err = encodeCallbackHeader(callback, true)
	if err != nil {
		return "", "", err
	}
	encodedCallbackVar, err = encodeCallbackHeader(callbackVar, false)
	if err != nil {
		return "", "", err
	}
	return encodedCallback, encodedCallbackVar, nil
}

func encodeCallbackHeader(raw string, required bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		if required {
			return "", ErrMissingCallback
		}
		return "", nil
	}

	if strings.HasPrefix(trimmed, "{") {
		if !isValidJSONObject([]byte(trimmed)) {
			return "", fmt.Errorf("%w: callback payload is not a valid JSON object", ErrInvalidCallback)
		}
		return base64.StdEncoding.EncodeToString([]byte(trimmed)), nil
	}

	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: callback header is neither JSON object nor valid base64: %v", ErrInvalidCallback, err)
	}
	if !isValidJSONObject(bytes.TrimSpace(decoded)) {
		return "", fmt.Errorf("%w: decoded base64 callback header is not a valid JSON object", ErrInvalidCallback)
	}
	return trimmed, nil
}

// ParseCallbackResponse 严格解析并校验阿里云 OSS 转发回的 115 回调 JSON 响应：
//   - 必须为合法 JSON 对象（拒绝空响应、非 JSON、尾随垃圾数据）；
//   - 必须显式包含布尔字段 state 且 state == true；
//   - 必须在 data.file_id（或顶层 file_id / fid）返回非空、非 "0" 的有效 file_id；
//   - 使用 json.Decoder.UseNumber 避免 64 位整数 file_id 发生 float64 精度丢失。
func ParseCallbackResponse(raw []byte) (CallbackResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return CallbackResponse{}, fmt.Errorf("%w: empty callback response body", ErrInvalidCallbackResponse)
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return CallbackResponse{}, fmt.Errorf("%w: malformed JSON: %v", ErrInvalidCallbackResponse, err)
	}
	if root == nil {
		return CallbackResponse{}, fmt.Errorf("%w: callback response is null", ErrInvalidCallbackResponse)
	}
	// 拒绝 JSON 对象之后夹带多余非空白内容。
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return CallbackResponse{}, fmt.Errorf("%w: unexpected trailing data after JSON object", ErrInvalidCallbackResponse)
	}

	stateRaw, hasState := root["state"]
	if !hasState {
		return CallbackResponse{}, fmt.Errorf("%w: missing required field \"state\"", ErrInvalidCallbackResponse)
	}
	stateBool, ok := stateRaw.(bool)
	if !ok {
		return CallbackResponse{}, fmt.Errorf("%w: field \"state\" must be boolean, got %T", ErrInvalidCallbackResponse, stateRaw)
	}

	resp := CallbackResponse{
		State:   stateBool,
		Code:    extractIntField(root, "code", "errno"),
		Message: extractStringField(root, "message", "error", "msg"),
		RawBody: append(json.RawMessage(nil), trimmed...),
	}

	if !stateBool {
		return CallbackResponse{}, fmt.Errorf("%w: 115 callback returned state=false (code=%d, message=%q)", ErrCallbackFailed, resp.Code, resp.Message)
	}

	// 优先从 data 对象提取，其次兼容扁平顶层字段。
	dataObj, _ := root["data"].(map[string]any)
	fileID := extractValidID(dataObj, "file_id", "fid")
	if fileID == "" {
		fileID = extractValidID(root, "file_id", "fid")
	}
	if fileID == "" {
		return CallbackResponse{}, fmt.Errorf("%w: %w: state=true but missing valid file_id", ErrCallbackFailed, ErrInvalidCallbackResponse)
	}

	resp.FileID = fileID
	resp.PickCode = firstNonEmpty(
		extractStringField(dataObj, "pick_code", "pickcode"),
		extractStringField(root, "pick_code", "pickcode"),
	)
	resp.FileName = firstNonEmpty(
		extractStringField(dataObj, "file_name", "name"),
		extractStringField(root, "file_name", "name"),
	)
	resp.SHA1 = strings.ToUpper(firstNonEmpty(
		extractStringField(dataObj, "sha1", "file_sha1"),
		extractStringField(root, "sha1", "file_sha1"),
	))
	if sz := extractInt64Field(dataObj, "file_size", "size"); sz > 0 {
		resp.FileSize = sz
	} else if sz := extractInt64Field(root, "file_size", "size"); sz > 0 {
		resp.FileSize = sz
	}

	return resp, nil
}

func isValidJSONObject(data []byte) bool {
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return false
	}
	var extra any
	return dec.Decode(&extra) == io.EOF
}

func extractValidID(m map[string]any, keys ...string) string {
	if len(m) == 0 {
		return ""
	}
	for _, k := range keys {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		switch v := val.(type) {
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed != "" && trimmed != "0" {
				return trimmed
			}
		case json.Number:
			s := strings.TrimSpace(v.String())
			if isPositiveIntegerLiteral(s) {
				return s
			}
		}
	}
	return ""
}

func isPositiveIntegerLiteral(s string) bool {
	if !isASCIIUnsignedInt(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '0' {
			return true
		}
	}
	return false
}

func extractStringField(m map[string]any, keys ...string) string {
	if len(m) == 0 {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func extractIntField(m map[string]any, keys ...string) int {
	return int(extractInt64Field(m, keys...))
}

func extractInt64Field(m map[string]any, keys ...string) int64 {
	if len(m) == 0 {
		return 0
	}
	for _, k := range keys {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		switch v := val.(type) {
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return n
			}
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
