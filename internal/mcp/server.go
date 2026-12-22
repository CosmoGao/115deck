package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/buildinfo"
	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/download"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/insights/compare"
	"github.com/CosmoGao/115deck/internal/insights/naming"
	"github.com/CosmoGao/115deck/internal/insights/snapshot"
	"github.com/CosmoGao/115deck/internal/insights/storage"
	"github.com/CosmoGao/115deck/internal/lock"
	"github.com/CosmoGao/115deck/internal/module"
	insightsmod "github.com/CosmoGao/115deck/internal/modules/insights"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
	"github.com/CosmoGao/115deck/internal/offline"
)

const maxMCPRequestBodyBytes = 2 << 20 // 2 MiB

// Dependencies 聚合纯 Go MCP Server 所需的全部只读与受控触发领域服务。
// 严禁注入管理员改密、115 凭据导入/删除、API Key CRUD 或通知写配置能力。
type Dependencies struct {
	Config    config.Config
	DB        *db.DB
	Lock      *lock.FileLock
	Registry  *module.Registry
	Accounts  *accounts.Manager
	Sync      *syncmod.Scheduler
	Insights  *insightsmod.PatrolService
	Snapshots *snapshot.Service
	Compares  *compare.Service
	Naming    *naming.Service
	Storage   *storage.Service
	Download  *download.Service
	Offline   *offline.Service
	FileOps   *fileops.Service
}

type toolHandlerFunc func(ctx context.Context, principal authweb.Principal, rawArgs json.RawMessage) (any, error)

type registeredTool struct {
	def      ToolDefinition
	anyScope []authweb.Scope
	handler  toolHandlerFunc
}

type paramError struct {
	msg string
}

func (e *paramError) Error() string {
	return e.msg
}

func invalidParams(format string, args ...any) error {
	return &paramError{msg: fmt.Sprintf(format, args...)}
}

// Server 为 115Deck 纯 Go 零外部依赖 MCP JSON-RPC 2.0 协议引擎。
// 工具目录与最小权限裁决统一收口于此，供 Streamable HTTP（POST /api/v1/mcp）与 StdioBridge 共享。
type Server struct {
	deps       Dependencies
	tools      []registeredTool
	toolByName map[string]registeredTool
}

// NewServer 注册工具，按请求主体与部署开关决定可见性。
func NewServer(deps Dependencies) *Server {
	s := &Server{
		deps:       deps,
		toolByName: make(map[string]registeredTool),
	}
	s.registerDefaultTools()
	// 老版本嵌入端未装配模块时保留原工具目录。正式服务始终注入模块，关闭写入也保留查询。
	if deps.FileOps != nil {
		s.registerFileOpsTools()
	}
	return s
}

func (s *Server) registerTool(scope authweb.Scope, def ToolDefinition, handler toolHandlerFunc) {
	s.registerScopedTool([]authweb.Scope{scope}, def, handler)
}

func (s *Server) registerScopedTool(scopes []authweb.Scope, def ToolDefinition, handler toolHandlerFunc) {
	item := registeredTool{
		def:      def,
		anyScope: scopes,
		handler:  handler,
	}
	s.tools = append(s.tools, item)
	s.toolByName[def.Name] = item
}

// HandleHTTP 为 Streamable HTTP 传输入口（POST /api/v1/mcp）。
// 调用方须已通过外层双模鉴权（RequireAuth + RequireScope(ScopeRead)），工具级权限在内核精确复检。
func (s *Server) HandleHTTP(w http.ResponseWriter, r *http.Request) {
	principal, ok := authweb.PrincipalFromContext(r.Context())
	if !ok {
		writeHTTPJSON(w, http.StatusUnauthorized, map[string]any{
			"error": map[string]string{
				"code":    "unauthorized",
				"message": "authentication required",
			},
		})
		return
	}
	if !principal.HasScope(authweb.ScopeRead) {
		writeHTTPJSON(w, http.StatusForbidden, map[string]any{
			"error": map[string]string{
				"code":    "insufficient_scope",
				"message": "insufficient scope: requires read",
			},
		})
		return
	}

	defer func() { _ = r.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPRequestBodyBytes+1))
	if err != nil {
		writeJSONRPCBytes(w, http.StatusOK, mustMarshalJSON(newErrorResponse(nil, ErrCodeParseError, "failed to read request body", nil)))
		return
	}
	if len(body) > maxMCPRequestBodyBytes {
		writeJSONRPCBytes(w, http.StatusRequestEntityTooLarge, mustMarshalJSON(newErrorResponse(nil, ErrCodeInvalidRequest, "request body too large", nil)))
		return
	}

	respBytes, hasResponse := s.HandleMessage(r.Context(), principal, body)
	if !hasResponse {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSONRPCBytes(w, http.StatusOK, respBytes)
}

// HandleMessage 解析并执行单条 JSON-RPC 2.0 消息或批量消息数组。
// 若所有输入均为通知类消息，则 hasResponse 返回 false（HTTP 层应返回 202 Accepted）。
func (s *Server) HandleMessage(ctx context.Context, principal authweb.Principal, raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return mustMarshalJSON(newErrorResponse(nil, ErrCodeParseError, "empty JSON-RPC payload", nil)), true
	}

	// 支持标准 JSON-RPC 2.0 批量请求数组。
	if trimmed[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return mustMarshalJSON(newErrorResponse(nil, ErrCodeParseError, "invalid JSON-RPC batch payload", nil)), true
		}
		if len(batch) == 0 {
			return mustMarshalJSON(newErrorResponse(nil, ErrCodeInvalidRequest, "JSON-RPC batch must not be empty", nil)), true
		}
		responses := make([]*Response, 0, len(batch))
		for _, item := range batch {
			var req Request
			if err := json.Unmarshal(item, &req); err != nil {
				responses = append(responses, newErrorResponse(nil, ErrCodeInvalidRequest, "invalid JSON-RPC request object in batch", nil))
				continue
			}
			if resp := s.handleRequest(ctx, principal, req); resp != nil {
				responses = append(responses, resp)
			}
		}
		if len(responses) == 0 {
			return nil, false
		}
		return mustMarshalJSON(responses), true
	}

	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return mustMarshalJSON(newErrorResponse(nil, ErrCodeParseError, "invalid JSON payload", nil)), true
	}
	resp := s.handleRequest(ctx, principal, req)
	if resp == nil {
		return nil, false
	}
	return mustMarshalJSON(resp), true
}

func (s *Server) handleRequest(ctx context.Context, principal authweb.Principal, req Request) *Response {
	if req.JSONRPC != JSONRPCVersion || strings.TrimSpace(req.Method) == "" {
		if req.IsNotification() {
			return nil
		}
		return newErrorResponse(req.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request", nil)
	}

	// JSON-RPC 通知类消息（无 id）绝不返回响应体。
	if req.IsNotification() {
		return nil
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(req)
	case "ping":
		return newResultResponse(req.ID, map[string]any{})
	case "tools/list":
		return s.handleToolsList(principal, req)
	case "tools/call":
		return s.handleToolsCall(ctx, principal, req)
	default:
		return newErrorResponse(req.ID, ErrCodeMethodNotFound, "method not found", nil)
	}
}

func (s *Server) handleInitialize(req Request) *Response {
	var params InitializeParams
	if len(bytes.TrimSpace(req.Params)) > 0 && string(bytes.TrimSpace(req.Params)) != "null" {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return newErrorResponse(req.ID, ErrCodeInvalidParams, "invalid initialize params", nil)
		}
	}

	info := buildinfo.Current()
	res := InitializeResult{
		ProtocolVersion: negotiateProtocolVersion(strings.TrimSpace(params.ProtocolVersion)),
		Capabilities: ServerCapabilities{
			Tools: &ToolsCapability{
				ListChanged: false,
			},
		},
		ServerInfo: PeerInfo{
			Name:    "115deck",
			Version: info.Version,
		},
		Instructions: "115Deck MCP Server follows least-privilege access control: read API keys only expose read-only query and audit tools; operate does not grant cloud file management. Cloud tools require opt-in and separate scoped grants. Preview first, then confirm the exact plan. Permanent deletion and sensitive administration are unavailable.",
	}
	return newResultResponse(req.ID, res)
}

// 发现与调用始终走同一个权限判断，计划内每项动作由领域服务再次校验。
func (s *Server) denial(t registeredTool, p authweb.Principal) fileops.ErrorCode {
	if !p.HasAnyScope(t.anyScope...) {
		return fileops.ErrInsufficientScope
	}
	if slices.Contains(t.anyScope, authweb.ScopeCloudOrganize) || slices.Contains(t.anyScope, authweb.ScopeCloudRecycle) {
		if s.deps.FileOps == nil || !s.deps.FileOps.Enabled() {
			return fileops.ErrFileOpsDisabled
		}
	}
	return ""
}

func (s *Server) handleToolsList(principal authweb.Principal, req Request) *Response {
	if !principal.HasScope(authweb.ScopeRead) {
		return newErrorResponse(req.ID, ErrCodeForbidden, "insufficient_scope: requires read scope", map[string]any{
			"code":           "insufficient_scope",
			"required_scope": string(authweb.ScopeRead),
		})
	}

	visible := make([]ToolDefinition, 0, len(s.tools))
	for _, t := range s.tools {
		if s.denial(t, principal) == "" {
			visible = append(visible, t.def)
		}
	}
	return newResultResponse(req.ID, ToolsListResult{Tools: visible})
}

func scopeNames(scopes []authweb.Scope) []string {
	out := make([]string, len(scopes))
	for i, scope := range scopes {
		out[i] = string(scope)
	}
	return out
}

func (s *Server) handleToolsCall(ctx context.Context, principal authweb.Principal, req Request) *Response {
	if !principal.HasScope(authweb.ScopeRead) {
		return newErrorResponse(req.ID, ErrCodeForbidden, "insufficient_scope: requires read scope", map[string]any{
			"code":           "insufficient_scope",
			"required_scope": string(authweb.ScopeRead),
		})
	}

	if len(bytes.TrimSpace(req.Params)) == 0 {
		return newErrorResponse(req.ID, ErrCodeInvalidParams, "missing tools/call params", nil)
	}
	var params ToolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return newErrorResponse(req.ID, ErrCodeInvalidParams, "invalid tools/call params", nil)
	}
	toolName := strings.TrimSpace(params.Name)
	if toolName == "" {
		return newErrorResponse(req.ID, ErrCodeInvalidParams, "tool name is required", nil)
	}

	tool, ok := s.toolByName[toolName]
	if !ok {
		return newErrorResponse(req.ID, ErrCodeInvalidParams, "unknown tool", nil)
	}

	// 核心安全防线：tools/call 强制二次权限复检，严防 read Key 绕过 tools/list 直接按工具名触发写操作。
	if code := s.denial(tool, principal); code != "" {
		required := strings.Join(scopeNames(tool.anyScope), "|")
		message := string(code)
		if code == fileops.ErrInsufficientScope {
			message = fmt.Sprintf("insufficient_scope: tool %q requires %s scope", tool.def.Name, required)
		}
		return newErrorResponse(req.ID, ErrCodeForbidden, message, map[string]any{
			"code": code, "required_scope": required, "tool": tool.def.Name,
		})
	}

	rawArgs := bytes.TrimSpace(params.Arguments)
	if len(rawArgs) == 0 || bytes.Equal(rawArgs, []byte("null")) {
		rawArgs = json.RawMessage("{}")
	}

	literals := sync.OnceValue(func() sensitiveLiterals { return s.collectSensitiveLiterals(ctx) })
	ctx = context.WithValue(ctx, scrubLiteralsKey{}, literals)
	payload, err := tool.handler(ctx, principal, rawArgs)
	if err != nil {
		if errors.Is(err, fileops.ErrInsufficientScope) {
			return newErrorResponse(req.ID, ErrCodeForbidden, string(fileops.ErrInsufficientScope), map[string]any{"code": fileops.ErrInsufficientScope, "tool": tool.def.Name})
		}
		var pe *paramError
		if errors.As(err, &pe) {
			return newErrorResponse(req.ID, ErrCodeInvalidParams, s.scrubText(ctx, pe.Error()), nil)
		}
		errCode, errMsg := s.classifyToolError(ctx, err)
		errJSON := mustMarshalJSON(map[string]any{
			"error": map[string]string{
				"code":    errCode,
				"message": errMsg,
			},
		})
		return newResultResponse(req.ID, ToolCallResult{
			Content: []ContentBlock{{Type: "text", Text: string(errJSON)}},
			IsError: true,
		})
	}

	if view, ok := payload.(planResponse); ok {
		return s.renderPlan(ctx, req.ID, view)
	}
	return textResponse(req.ID, s.scrubPayload(ctx, payload))
}

func textResponse(id json.RawMessage, dataJSON []byte) *Response {
	return newResultResponse(id, ToolCallResult{
		Content: []ContentBlock{{Type: "text", Text: string(dataJSON)}},
	})
}

func writeHTTPJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONRPCBytes(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
	_, _ = w.Write([]byte("\n"))
}

func mustMarshalJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"error":{"code":"internal_error","message":"failed to encode JSON"}}`)
	}
	return b
}
