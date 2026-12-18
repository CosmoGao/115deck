package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/CosmoGao/115deck/internal/mcp"
)

// 在 HTTP 请求与响应仍然一一对应时校验整帧，避免依赖 stdout 的分次写入边界。
type mcpTransport struct {
	next   http.RoundTripper
	key    string
	stderr io.Writer
}

func (t mcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 连接和 HTTP 错误仍由 StdioBridge 处理，包括认证与权限错误码。
		return resp, err
	}
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	defer resp.Body.Close()

	// StdioBridge 用 bytes.Reader 构造请求。只读副本，不消费或重发原请求。
	if req.GetBody == nil {
		return nil, errors.New("无法校验 MCP 请求 ID")
	}
	body, err := req.GetBody()
	if err != nil {
		return nil, err
	}
	defer body.Close()
	requestBody, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	// 无法解析的请求没有可关联的 ID，仍可接收服务端 id=null 的解析错误帧。
	request, _ := decodeResponse(requestBody)
	ids, batch := mcpRequestIDs(request)
	if len(ids) == 0 {
		// 通知不应产生响应，即使代理误回了登录页或 JSON。
		resp.Body = http.NoBody
		resp.ContentLength = 0
		return resp, nil
	}

	// 与 StdioBridge 的 4 MiB 单帧上限一致，不允许截断后碰巧得到合法 JSON。
	const maxFrame = 4 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	if err != nil {
		return nil, err
	}
	var frame any
	if len(raw) <= maxFrame && resp.StatusCode == http.StatusOK {
		frame, err = decodeResponse(raw)
	}
	if err != nil || !t.validateAndRedact(frame, ids, batch) {
		fmt.Fprintln(t.stderr, "[115deck-mcp] 上游未返回与请求匹配的 JSON-RPC 2.0 响应")
		failures := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			failures = append(failures, map[string]any{
				"jsonrpc": mcp.JSONRPCVersion,
				"id":      redactResponse(id, t.key),
				"error":   mcp.RPCError{Code: mcp.ErrCodeInternalError, Message: "Invalid upstream JSON-RPC response"},
			})
		}
		frame = failures
		if !batch {
			frame = failures[0]
		}
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(frame); err != nil {
		return nil, err
	}
	data.Truncate(data.Len() - 1) // 换行由 StdioBridge 统一写入，不计入帧长。
	resp.StatusCode = http.StatusOK
	resp.ContentLength = int64(data.Len())
	resp.Body = io.NopCloser(&data)
	return resp, nil
}

func mcpRequestIDs(request any) ([]any, bool) {
	items, batch := request.([]any)
	if !batch || len(items) == 0 {
		items, batch = []any{request}, false
	}
	var ids []any
	for _, item := range items {
		obj, ok := item.(map[string]any)
		id, present := obj["id"]
		if ok && !present {
			continue
		}
		if !validRPCID(id) {
			id = nil
		}
		ids = append(ids, id)
	}
	return ids, batch
}

func validRPCID(id any) bool {
	switch id.(type) {
	case nil, string, json.Number:
		return true
	}
	return false
}

// validateAndRedact 校验响应并仅保留协议字段。对用户数据脱敏时不改写协议字段名或版本。
func (t mcpTransport) validateAndRedact(frame any, ids []any, batch bool) bool {
	items, isBatch := frame.([]any)
	if batch != isBatch {
		return false
	}
	if !batch {
		items = []any{frame}
	}
	if len(items) != len(ids) {
		return false
	}
	// 批量响应可以乱序，但每个非通知请求都必须有且仅有一个响应。
	pending := make(map[any]int, len(ids))
	for _, id := range ids {
		pending[id]++
	}
	for _, item := range items {
		obj, _ := item.(map[string]any)
		id, hasID := obj["id"]
		_, hasMethod := obj["method"]
		result, hasResult := obj["result"]
		rpcErr, hasError := obj["error"]
		if obj["jsonrpc"] != mcp.JSONRPCVersion || !hasID || !validRPCID(id) || pending[id] == 0 ||
			hasMethod || hasResult == hasError {
			return false
		}
		pending[id]--
		clear(obj)
		obj["jsonrpc"] = mcp.JSONRPCVersion
		obj["id"] = redactResponse(id, t.key)
		if hasError {
			fields, _ := rpcErr.(map[string]any)
			code, _ := fields["code"].(json.Number)
			message, validMessage := fields["message"].(string)
			if _, err := code.Int64(); err != nil || !validMessage {
				return false
			}
			safe := map[string]any{"code": code, "message": redactKey(message, t.key)}
			if data, ok := fields["data"]; ok {
				safe["data"] = redactResponse(data, t.key)
			}
			obj["error"] = safe
		} else {
			obj["result"] = redactResponse(result, t.key)
		}
	}
	return true
}
