package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/server/fileopsapi"
)

func (s *Server) registerFileOpsTools() {
	read := []authweb.Scope{authweb.ScopeRead}
	write := []authweb.Scope{authweb.ScopeCloudOrganize, authweb.ScopeCloudRecycle}
	recycle := []authweb.Scope{authweb.ScopeCloudRecycle}
	register := func(scopes []authweb.Scope, name, desc string, schema map[string]any, destructive bool, call toolHandlerFunc) {
		readonly := scopes[0] == authweb.ScopeRead
		s.registerScopedTool(scopes, ToolDefinition{
			Name: name, Description: desc, InputSchema: schema,
			Annotations: &ToolAnnotations{ReadOnlyHint: readonly, IdempotentHint: readonly, DestructiveHint: destructive, OpenWorldHint: true},
		}, func(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
			result, err := call(ctx, p, raw)
			var params *paramError
			if err == nil || errors.As(err, &params) {
				return result, err
			}
			return nil, fileopsapi.Code(err)
		})
	}

	account := nonemptyString("115 账号 ID")
	plan := nonemptyString("预览返回的计划 ID")
	key := nonemptyString("本次操作的幂等键，最多 256 字节")
	register(read, "deck_inspect_remote_file", "实时核对文件或目录、祖先链、校验值和当前调用方可用动作。", objectSchema(map[string]any{
		"account_id": account, "file_id": cidSchema("云端文件或目录 ID"),
	}, []string{"account_id", "file_id"}), false, s.inspectFile)

	query := objectSchema(map[string]any{
		"plan_id": plan, "account_id": account, "status": nonemptyString("列表按计划状态，详情按条目状态筛选"),
		"page": propInt("页码，默认 1", 1), "page_size": propInt("每页默认 50 条，最多 200 条", 1),
		"limit": propInt("计划列表每页条数，不能与 page_size 同传", 1),
	}, nil)
	query["oneOf"] = []any{
		map[string]any{"required": []string{"plan_id"}, "properties": map[string]any{"account_id": excluded(), "limit": excluded()}},
		map[string]any{"properties": map[string]any{"plan_id": excluded()}, "not": map[string]any{"required": []string{"limit", "page_size"}}},
	}
	register(read, "deck_get_fileops_plan", "传 plan_id 查询计划摘要和分页条目，省略时列出近期计划。", query, false, s.queryPlans)
	register(write, "deck_preview_cloud_fileops", "仅保存预览，不写云端。显式提供 items 或选择比对条目。核对动作、保留项和计划摘要后再确认。", previewSchema(), false, s.previewPlan)

	execute := objectSchema(map[string]any{
		"plan_id": plan, "plan_digest": nonemptyString("本次预览返回的完整摘要"), "idempotency_key": key,
		"confirm_recycle":        map[string]any{"type": "boolean", "const": true, "description": "含回收项必须明确确认"},
		"expected_recycle_count": propInt("含回收项必须核对预览中的回收数量", 1),
	}, []string{"plan_id", "plan_digest", "idempotency_key"})
	execute["oneOf"] = []any{
		map[string]any{"properties": map[string]any{"confirm_recycle": excluded(), "expected_recycle_count": excluded()}},
		map[string]any{"required": []string{"confirm_recycle", "expected_recycle_count"}},
	}
	register(write, "deck_execute_cloud_fileops", "仅由预览主体确认并执行该份计划。含回收项必须同时传 confirm_recycle=true 和 expected_recycle_count。", execute, true, s.executePlan)
	register(write, "deck_retry_cloud_fileops_failed", "仅重试已确认计划的失败或中断步骤。", objectSchema(map[string]any{"plan_id": plan, "idempotency_key": key}, []string{"plan_id"}), true, s.retryPlan)
	register(write, "deck_cancel_cloud_fileops", "取消计划，已完成的动作不会自动撤销。", objectSchema(map[string]any{"plan_id": plan}, []string{"plan_id"}), false, s.cancelPlan)
	register(recycle, "deck_revert_cloud_recycle_item", "仅还原经本计划回收且原目录仍获授权的单个条目。", objectSchema(map[string]any{"plan_id": plan, "item_id": nonemptyString("计划明细的本地条目 ID")}, []string{"plan_id", "item_id"}), true, s.revertItem)
}

func nonemptyString(desc string) map[string]any {
	p := propString(desc)
	p["minLength"] = 1
	return p
}

func cidSchema(desc string) map[string]any {
	p := propString(desc)
	p["pattern"] = "^(0|[1-9][0-9]*)$"
	return p
}

func excluded() map[string]any { return map[string]any{"not": map[string]any{}} }

func previewSchema() map[string]any {
	item := objectSchema(map[string]any{
		"action":            propEnum("单项动作", []string{"mkdir", "rename", "move", "move_and_rename", "recycle"}),
		"file_id":           cidSchema("源文件 ID，建目录时不传"),
		"target_root_cid":   cidSchema("目标根目录"),
		"target_rel_path":   nonemptyString("相对目标根目录的路径，含最终名称"),
		"target_parent_cid": cidSchema("已存在的目标父目录"),
		"target_name":       nonemptyString("目标名称，单纯移动时保留原名"),
	}, []string{"action"})
	target := map[string]any{"oneOf": []any{
		map[string]any{"required": []string{"target_root_cid"}, "properties": map[string]any{"target_parent_cid": excluded()}},
		map[string]any{"required": []string{"target_parent_cid"}, "properties": map[string]any{"target_rel_path": excluded()}},
	}}
	name := map[string]any{"anyOf": []any{
		map[string]any{"required": []string{"target_name"}},
		map[string]any{"required": []string{"target_root_cid", "target_rel_path"}},
	}}
	branch := func(action string, conditions ...any) map[string]any {
		props := map[string]any{"action": map[string]any{"const": action}}
		b := map[string]any{"properties": props}
		if action == "mkdir" {
			props["file_id"] = excluded()
		} else {
			b["required"] = []string{"file_id"}
		}
		if action == "recycle" {
			for _, k := range []string{"target_root_cid", "target_name", "target_parent_cid", "target_rel_path"} {
				props[k] = excluded()
			}
		}
		if len(conditions) > 0 {
			b["allOf"] = conditions
		}
		return b
	}
	item["oneOf"] = []any{
		branch("mkdir", target, name), branch("rename", name, map[string]any{"not": map[string]any{"required": []string{"target_parent_cid"}, "anyOf": anyRequired("target_root_cid", "target_rel_path")}}),
		branch("move", target), branch("move_and_rename", target, name), branch("recycle"),
	}
	schema := objectSchema(map[string]any{
		"account_id":              nonemptyString("已授权账号 ID"),
		"items":                   map[string]any{"type": "array", "minItems": 1, "maxItems": 2000, "items": item},
		"compare_run_id":          nonemptyString("已完成的比对批次 ID"),
		"compare_item_ids":        map[string]any{"type": "array", "minItems": 1, "maxItems": 2000, "uniqueItems": true, "items": propInt("选中的比对明细 ID", 1)},
		"target_root_cid":         cidSchema("比对整理的目标根目录"),
		"action":                  propEnum("比对模式默认整理，回收仅可选择 remote_only", []string{"organize", "recycle"}),
		"preview_idempotency_key": nonemptyString("预览幂等键，最多 256 字节"),
	}, []string{"account_id"})
	schema["oneOf"] = []any{
		map[string]any{"required": []string{"items"}, "properties": map[string]any{"compare_run_id": excluded(), "compare_item_ids": excluded(), "target_root_cid": excluded(), "action": excluded()}},
		map[string]any{"required": []string{"compare_run_id", "compare_item_ids"}, "properties": map[string]any{"items": excluded()},
			"if":   map[string]any{"required": []string{"action"}, "properties": map[string]any{"action": map[string]any{"const": "recycle"}}},
			"else": map[string]any{"required": []string{"target_root_cid"}}},
	}
	return schema
}

func (s *Server) inspectFile(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		Account string `json:"account_id"`
		ID      string `json:"file_id"`
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Account) == "" || in.ID == "" {
		return nil, invalidParams("account_id and file_id are required")
	}
	return fileopsapi.Inspect(ctx, s.deps.FileOps, s.deps.Accounts, fileopsapi.Actor(p), in.Account, in.ID)
}

func (s *Server) queryPlans(ctx context.Context, _ authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		ID       *string `json:"plan_id"`
		Account  *string `json:"account_id"`
		Status   string  `json:"status"`
		Page     *int    `json:"page"`
		PageSize *int    `json:"page_size"`
		Limit    *int    `json:"limit"`
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if in.ID != nil && (strings.TrimSpace(*in.ID) == "" || in.Account != nil || in.Limit != nil) || in.Limit != nil && in.PageSize != nil {
		return nil, invalidParams("invalid plan query mode")
	}
	f := fileops.ListFilter{Status: in.Status}
	if in.Account != nil {
		if strings.TrimSpace(*in.Account) == "" {
			return nil, invalidParams("empty account_id")
		}
		f.AccountID = *in.Account
	}
	for _, n := range []*int{in.Page, in.PageSize, in.Limit} {
		if n != nil && (*n < 1 || *n > 1<<30) {
			return nil, invalidParams("invalid pagination")
		}
	}
	if in.Page != nil {
		f.Page = *in.Page
	}
	if in.PageSize != nil {
		f.PageSize = *in.PageSize
	}
	if in.Limit != nil {
		f.PageSize = *in.Limit
	}
	if s.deps.FileOps == nil {
		return nil, fileops.ErrorCode("service_unavailable")
	}
	if in.ID == nil {
		return s.deps.FileOps.ListPlans(ctx, f)
	}
	plan, err := s.deps.FileOps.GetPlan(ctx, *in.ID)
	if err != nil {
		return nil, err
	}
	plan.Items = nil
	page, err := s.deps.FileOps.ListItems(ctx, *in.ID, f)
	if err != nil {
		return nil, err
	}
	return map[string]any{"plan": plan, "items": page.Items, "total": page.Total, "page": page.Page, "page_size": page.PageSize}, nil
}

func (s *Server) previewPlan(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in fileops.CreatePlanRequest
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.AccountID) == "" {
		return nil, invalidParams("account_id is required")
	}
	if in.Items != nil {
		if len(in.Items) == 0 || in.CompareRunID != "" || in.CompareItemIDs != nil || in.TargetRootCID != "" || in.Action != "" {
			return nil, invalidParams("items cannot be mixed with compare selection")
		}
	} else if strings.TrimSpace(in.CompareRunID) == "" || len(in.CompareItemIDs) == 0 || in.Action != "recycle" && in.TargetRootCID == "" {
		return nil, invalidParams("compare selection requires run, items and an organization target")
	}
	return s.deps.FileOps.CreatePlan(ctx, fileopsapi.Actor(p), in)
}

func (s *Server) executePlan(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		ID string `json:"plan_id"`
		fileops.ExecuteRequest
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ID) == "" || in.PlanDigest == "" || in.IdempotencyKey == "" {
		return nil, invalidParams("plan_id, plan_digest and idempotency_key are required")
	}
	if in.ConfirmRecycle != (in.ExpectedRecycleCount > 0) || in.ExpectedRecycleCount < 0 {
		return nil, invalidParams("recycle confirmation and count must be supplied together")
	}
	return s.deps.FileOps.ExecutePlan(ctx, fileopsapi.Actor(p), in.ID, in.ExecuteRequest)
}

func (s *Server) retryPlan(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		ID string `json:"plan_id"`
		fileops.RetryRequest
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ID) == "" {
		return nil, invalidParams("plan_id is required")
	}
	return s.deps.FileOps.RetryFailed(ctx, fileopsapi.Actor(p), in.ID, in.RetryRequest)
}

func (s *Server) cancelPlan(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		ID string `json:"plan_id"`
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ID) == "" {
		return nil, invalidParams("plan_id is required")
	}
	return s.deps.FileOps.CancelPlan(ctx, fileopsapi.Actor(p), in.ID)
}

func (s *Server) revertItem(ctx context.Context, p authweb.Principal, raw json.RawMessage) (any, error) {
	var in struct {
		ID   string `json:"plan_id"`
		Item string `json:"item_id"`
	}
	if err := decodeStrictArgs(raw, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ID) == "" || strings.TrimSpace(in.Item) == "" {
		return nil, invalidParams("plan_id and item_id are required")
	}
	return s.deps.FileOps.RevertRecycledItem(ctx, fileopsapi.Actor(p), in.ID, in.Item)
}
