package mcp

import (
	"bytes"
	"encoding/json"
)

const (
	// JSONRPCVersion 固定为 JSON-RPC 2.0。
	JSONRPCVersion = "2.0"

	// ProtocolVersionLatest 为当前优先协商的 MCP 协议版本。
	ProtocolVersionLatest = "2025-03-26"
	// ProtocolVersionLegacy 为向后兼容支持的 MCP 协议版本。
	ProtocolVersionLegacy = "2024-11-05"

	// JSON-RPC 2.0 标准错误码与服务端保留鉴权错误码。
	ErrCodeParseError     = -32700
	ErrCodeInvalidRequest = -32600
	ErrCodeMethodNotFound = -32601
	ErrCodeInvalidParams  = -32602
	ErrCodeInternalError  = -32603
	ErrCodeUnauthorized   = -32001
	ErrCodeForbidden      = -32003
)

// Request 表示一条 JSON-RPC 2.0 请求或通知消息。
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// IsNotification 判断当前消息是否为不带 id 的 JSON-RPC 2.0 通知。
func (r Request) IsNotification() bool {
	return len(bytes.TrimSpace(r.ID)) == 0
}

// Response 表示一条 JSON-RPC 2.0 响应消息。
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError 表示 JSON-RPC 2.0 错误对象。
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// InitializeParams 为 MCP initialize 请求的入参。
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion,omitempty"`
	Capabilities    map[string]any `json:"capabilities,omitempty"`
	ClientInfo      *PeerInfo      `json:"clientInfo,omitempty"`
}

// PeerInfo 描述 MCP 客户端或服务端标识信息。
type PeerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// InitializeResult 为 MCP initialize 请求的返回结果。
type InitializeResult struct {
	ProtocolVersion string             `json:"protocolVersion"`
	Capabilities    ServerCapabilities `json:"capabilities"`
	ServerInfo      PeerInfo           `json:"serverInfo"`
	Instructions    string             `json:"instructions,omitempty"`
}

// ServerCapabilities 声明 115Deck MCP 服务端支持的能力集。
type ServerCapabilities struct {
	Tools *ToolsCapability `json:"tools,omitempty"`
}

// ToolsCapability 声明工具发现能力。
type ToolsCapability struct {
	ListChanged bool `json:"listChanged"`
}

// ToolAnnotations 为 MCP 工具提供只读与非破坏性元信息提示。
type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint"`
	DestructiveHint bool `json:"destructiveHint"`
	IdempotentHint  bool `json:"idempotentHint"`
	OpenWorldHint   bool `json:"openWorldHint"`
}

// ToolDefinition 描述单个 MCP 工具的名称、说明、JSON Schema 入参与行为提示。
type ToolDefinition struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

// ToolsListResult 为 MCP tools/list 请求的返回结果。
type ToolsListResult struct {
	Tools []ToolDefinition `json:"tools"`
}

// ToolCallParams 为 MCP tools/call 请求的入参。
type ToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// ContentBlock 为 MCP 工具调用返回的内容块。
type ContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// ToolCallResult 为 MCP tools/call 请求的返回结果。
type ToolCallResult struct {
	Content []ContentBlock `json:"content"`
	IsError bool           `json:"isError,omitempty"`
}

func negotiateProtocolVersion(requested string) string {
	switch requested {
	case ProtocolVersionLatest, ProtocolVersionLegacy:
		return requested
	default:
		return ProtocolVersionLatest
	}
}

func newResultResponse(id json.RawMessage, result any) *Response {
	return &Response{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeResponseID(id),
		Result:  result,
	}
}

func newErrorResponse(id json.RawMessage, code int, message string, data any) *Response {
	return &Response{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeResponseID(id),
		Error: &RPCError{
			Code:    code,
			Message: message,
			Data:    data,
		},
	}
}

func normalizeResponseID(id json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(id)
	if len(trimmed) == 0 {
		return json.RawMessage("null")
	}
	return append(json.RawMessage(nil), trimmed...)
}
