package mcp_test

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/server/fileopstest"
)

const (
	inspectTool = "deck_inspect_remote_file"
	plansTool   = "deck_get_fileops_plan"
	previewTool = "deck_preview_cloud_fileops"
	executeTool = "deck_execute_cloud_fileops"
	retryTool   = "deck_retry_cloud_fileops_failed"
	cancelTool  = "deck_cancel_cloud_fileops"
	receiptTool = "deck_verify_cloud_recycle_receipt"
	revertTool  = "deck_revert_cloud_recycle_item"
)

func TestFileOpsTransports(t *testing.T) {
	for _, transport := range []string{"HTTP", "stdio"} {
		for _, enabled := range []bool{false, true} {
			t.Run(transport+"/enabled="+strconv.FormatBool(enabled), func(t *testing.T) {
				env := fileopstest.New(t, enabled)
				c := mcpTestClient{server: env.Server, transport: transport}
				keys := map[authweb.Scope]string{}
				type params = map[string]any
				call := func(key, name string, args params, out any, deny string) {
					t.Helper()
					var result mcp.ToolCallResult
					resp := c.rpc(t, key, "tools/call", params{"name": name, "arguments": args}, &result)
					if deny != "" {
						if resp.Error == nil {
							t.Fatalf("%s 未拒绝 %+v", name, result)
						}
						if deny == "params" {
							if resp.Error.Code != mcp.ErrCodeInvalidParams {
								t.Fatalf("%s 参数错误 %+v", name, resp.Error)
							}
						} else if resp.Error.Code != mcp.ErrCodeForbidden || resp.Error.Data.(map[string]any)["code"] != deny {
							t.Fatalf("%s 权限错误 %+v", name, resp.Error)
						}
						return
					}
					if resp.Error != nil || result.IsError || len(result.Content) != 1 {
						t.Fatalf("%s 调用错误 %+v %+v", name, resp.Error, result)
					}
					text := result.Content[0].Text
					if strings.Contains(text, "sample-hidden") || strings.Contains(text, key) {
						t.Fatal("工具结果未脱敏")
					}
					if out != nil {
						if err := json.Unmarshal([]byte(text), out); err != nil {
							t.Fatal(err)
						}
					}
				}
				for _, scope := range []authweb.Scope{authweb.ScopeRead, authweb.ScopeOperate, authweb.ScopeCloudOrganize, authweb.ScopeCloudRecycle} {
					in := authweb.CreateAPIKeyInput{Name: string(scope), Scopes: []authweb.Scope{scope}}
					cloud := scope == authweb.ScopeCloudOrganize || scope == authweb.ScopeCloudRecycle
					if cloud {
						in.FileOpsGrant = &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"10"}}
					}
					_, key, err := env.Auth.CreateAPIKey(t.Context(), in)
					if err != nil {
						t.Fatal(err)
					}
					keys[scope] = key
					var catalog mcp.ToolsListResult
					if res := c.rpc(t, key, "tools/list", nil, &catalog); res.Error != nil {
						t.Fatal(res.Error)
					}
					seen := map[string]mcp.ToolDefinition{}
					for _, tool := range catalog.Tools {
						seen[tool.Name] = tool
					}
					for _, name := range []string{inspectTool, plansTool} {
						if seen[name].Annotations == nil || !seen[name].Annotations.ReadOnlyHint {
							t.Fatalf("缺少只读工具 %s", name)
						}
					}
					count := 13
					if scope == authweb.ScopeOperate {
						count += 6
					}
					for _, name := range []string{previewTool, executeTool, retryTool, cancelTool, receiptTool, revertTool} {
						allowed := cloud && (name != revertTool && name != receiptTool || scope == authweb.ScopeCloudRecycle)
						tool, ok := seen[name]
						if ok != (enabled && allowed) {
							t.Fatalf("%s: %s 可见性错误", scope, name)
						}
						if ok {
							count++
							if tool.Annotations.ReadOnlyHint {
								t.Fatal("写工具标注错误")
							}
							if name == previewTool {
								checkPreviewSchema(t, tool.InputSchema)
							}
							if name == executeTool && !slices.Equal(tool.InputSchema["required"].([]any), []any{"plan_id", "plan_digest", "idempotency_key"}) {
								t.Fatal("确认参数缺失")
							}
							call(key, name, params{}, nil, "params")
						} else {
							reason := "insufficient_scope"
							if allowed {
								reason = "fileops_disabled"
							}
							call(key, name, params{}, nil, reason)
						}
					}
					if len(seen) != count {
						t.Fatalf("%s 工具数 %d，预期 %d", scope, len(seen), count)
					}
				}
				read, org, rec := keys[authweb.ScopeRead], keys[authweb.ScopeCloudOrganize], keys[authweb.ScopeCloudRecycle]
				var info fileops.Inspection
				call(read, inspectTool, params{"account_id": "demo", "file_id": "24"}, &info, "")
				if info.Name != "token=[REDACTED]" || len(info.AllowedOperations) != 0 {
					t.Fatalf("详情未脱敏或越权 %+v", info)
				}
				call(read, plansTool, params{}, nil, "")
				if !enabled {
					return
				}
				_, err := env.Ops.UpdatePolicy(t.Context(), fileops.ActorAuth{IsAdmin: true}, "demo", fileops.UpdatePolicyRequest{Policy: fileops.Policy{
					Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"rename", "move"}, AllowRecycle: true,
				}})
				if err != nil {
					t.Fatal(err)
				}
				rename := params{"account_id": "demo", "items": []params{{"file_id": "21", "action": "rename", "target_name": "episode.mkv"}}}
				recycle := params{"account_id": "demo", "items": []params{{"file_id": "21", "action": "recycle"}}}
				call(org, inspectTool, params{"account_id": "demo", "file_id": "21"}, &info, "")
				if !slices.Equal(info.AllowedOperations, []string{"rename", "move"}) {
					t.Fatal(info.AllowedOperations)
				}
				call(org, previewTool, recycle, nil, "insufficient_scope")
				call(rec, previewTool, rename, nil, "insufficient_scope")
				call(org, previewTool, params{"account_id": "demo", "items": rename["items"], "compare_run_id": "c"}, nil, "params")
				call(org, previewTool, params{"account_id": "demo", "compare_run_id": "c", "compare_item_ids": []int{1}}, nil, "params")
				for _, item := range []params{
					{"action": "move", "file_id": "21", "target_root_cid": "10", "target_parent_cid": "12"},
					{"action": "rename", "file_id": "21", "target_name": "clip.mkv", "target_rel_path": "clip.mkv"},
					{"action": "rename", "file_id": "0", "target_name": "clip.mkv"},
				} {
					var result mcp.ToolCallResult
					resp := c.rpc(t, org, "tools/call", params{"name": previewTool, "arguments": params{"account_id": "demo", "items": []params{item}}}, &result)
					if resp.Error != nil || !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "invalid_input") {
						t.Fatalf("无效预览未被拒绝 %+v %+v", resp.Error, result)
					}
				}
				var plan fileops.Plan
				call(org, previewTool, params{"account_id": "demo", "compare_run_id": "batch", "compare_item_ids": []int{7}, "target_root_cid": "11"}, &plan, "")
				if len(plan.Items) != 1 || plan.Items[0].FileID != "21" || plan.Items[0].TargetName != "preview.mkv" {
					t.Fatalf("比对选项错误 %+v", plan)
				}
				call(org, cancelTool, params{"plan_id": plan.ID}, &plan, "")
				if plan.Status != "cancelled" || env.Writes() != 0 {
					t.Fatal("取消失败或预览写入云端")
				}
				for _, key := range []string{org, rec} {
					args, other := rename, rec
					if key == rec {
						args, other = recycle, org
					}
					call(key, previewTool, args, &plan, "")
					confirm := params{"plan_id": plan.ID, "plan_digest": plan.PlanDigest, "idempotency_key": "example-" + plan.ID}
					if key == rec {
						confirm["confirm_recycle"] = true
						confirm["expected_recycle_count"] = 1
					}
					call(other, executeTool, confirm, nil, "insufficient_scope")
					if key == org {
						env.FailNextRename()
					}
					checkResult := func(name string, args params) {
						t.Helper()
						var out struct {
							fileops.Plan
							Page int `json:"page"`
						}
						call(key, name, args, &out, "")
						if out.Page != 1 || out.ID != plan.ID || out.PlanDigest != plan.PlanDigest || len(out.Items) != 1 {
							t.Fatalf("%s 缺少计划首页或摘要", name)
						}
					}
					checkResult(executeTool, confirm)
					wait := func(status string) fileops.Item {
						t.Helper()
						deadline := time.Now().Add(5 * time.Second)
						for time.Now().Before(deadline) {
							var page struct {
								Plan fileops.Plan `json:"plan"`
								fileops.Page[fileops.Item]
							}
							call(read, plansTool, params{"plan_id": plan.ID, "status": status}, &page, "")
							if page.Plan.Status != "running" {
								if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Status != status || len(page.Plan.Items) != 0 {
									t.Fatalf("筛选条目错误 %+v", page)
								}
								return page.Items[0]
							}
							time.Sleep(10 * time.Millisecond)
						}
						t.Fatal("计划执行超时")
						return fileops.Item{}
					}
					if key == org {
						wait("failed")
						checkResult(retryTool, params{"plan_id": plan.ID})
					}
					item := wait("succeeded")
					if key == rec {
						if item.RecycleItemID == "" {
							t.Fatal("缺少回收凭据")
						}
						call(rec, revertTool, params{"plan_id": plan.ID, "item_id": item.ID}, &item, "")
						if item.Status != "reverted" {
							t.Fatal("还原失败")
						}
					}
				}
				var plans fileops.Page[fileops.Plan]
				call(read, plansTool, params{"account_id": "demo", "limit": 1}, &plans, "")
				if plans.Total != 3 || len(plans.Items) != 1 || env.Writes() != 4 {
					t.Fatalf("计划数 %d，写操作 %d", plans.Total, env.Writes())
				}
			})
		}
	}
}

func checkPreviewSchema(t *testing.T, schema map[string]any) {
	t.Helper()
	type obj = map[string]any
	if len(schema["oneOf"].([]any)) != 2 {
		t.Fatal("预览缺少互斥模式")
	}
	item := schema["properties"].(obj)["items"].(obj)["items"].(obj)
	fileID := regexp.MustCompile(item["properties"].(obj)["file_id"].(obj)["pattern"].(string))
	if !fileID.MatchString("21") || fileID.MatchString("0") || fileID.MatchString("01") {
		t.Fatal("源文件 ID 必须是无前导零的正整数")
	}
	required, _ := item["dependentRequired"].(obj)
	if deps, _ := required["target_rel_path"].([]any); !slices.Equal(deps, []any{"target_root_cid"}) {
		t.Fatal("相对路径必须同时声明根目录")
	}
	excluded, _ := item["not"].(obj)
	if fields, _ := excluded["required"].([]any); !slices.Equal(fields, []any{"target_root_cid", "target_parent_cid"}) {
		t.Fatal("父目录和根目录应互斥")
	}
}

func TestFileOpsPlanPages(t *testing.T) {
	env := fileopstest.New(t, true)
	_, err := env.Ops.UpdatePolicy(t.Context(), fileops.ActorAuth{IsAdmin: true}, "demo", fileops.UpdatePolicyRequest{
		Policy: fileops.Policy{Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"mkdir", "move_and_rename"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := env.Auth.CreateAPIKey(t.Context(), authweb.CreateAPIKeyInput{
		Name: "example", Scopes: []authweb.Scope{authweb.ScopeCloudOrganize},
		FileOpsGrant: &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"10"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	type obj = map[string]any
	const target = "series/database/clip.mkv"
	items := []obj{{"action": "move_and_rename", "file_id": "21", "target_root_cid": "10", "target_rel_path": target}}
	for i := range 50 {
		items = append(items, obj{"action": "mkdir", "target_root_cid": "10", "target_rel_path": "set-" + strconv.Itoa(i) + "/data/sub"})
	}
	args := obj{"account_id": "demo", "items": items, "preview_idempotency_key": "preview-pages"}
	var id, digest string
	for _, transport := range []string{"HTTP", "stdio"} {
		c := mcpTestClient{server: env.Server, transport: transport}
		call := func(tool string, args obj, out any) {
			t.Helper()
			var result mcp.ToolCallResult
			resp := c.rpc(t, key, "tools/call", obj{"name": tool, "arguments": args}, &result)
			if resp.Error != nil || result.IsError || len(result.Content) != 1 {
				t.Fatalf("%s %s 调用失败 %+v", transport, tool, resp.Error)
			}
			raw := result.Content[0].Text
			if strings.Contains(raw, "sample-hidden") || json.Unmarshal([]byte(raw), out) != nil {
				t.Fatal("结果未脱敏或无法解析")
			}
		}
		var first struct {
			fileops.Plan
			Page int  `json:"page"`
			Size int  `json:"page_size"`
			More bool `json:"has_more"`
		}
		call(previewTool, args, &first)
		if first.Page != 1 || first.Size != 50 || !first.More || len(first.Items) != first.Size || len(first.PlannedMkdirs) != first.Size || first.Items[0].TargetRelPath != target {
			t.Fatalf("%s 首页的数量或相对路径不符", transport)
		}
		if id == "" {
			id, digest = first.ID, first.PlanDigest
		}
		stored, err := env.Ops.GetPlan(t.Context(), id)
		if err != nil || first.ID != id || digest == "" || first.PlanDigest != digest || stored.PlanDigest != digest || stored.Items[0].TargetRelPath != target {
			t.Fatalf("预览与落库计划不一致 %v", err)
		}
		var gotItems []fileops.Item
		var gotDirs []fileops.PlanDir
		for n := 1; n <= 5; n++ {
			var page struct {
				Plan fileops.Plan `json:"plan"`
				fileops.Page[fileops.Item]
				More bool `json:"has_more"`
			}
			call(plansTool, obj{"plan_id": id, "page": n, "page_size": first.Size}, &page)
			if page.Plan.PlanDigest != digest || page.Page.Page != n || page.Total != len(items) || len(page.Plan.Items) != 0 ||
				len(page.Items) > first.Size || len(page.Plan.PlannedMkdirs) > first.Size || page.More != (n < 4) {
				t.Fatalf("%s 第 %d 页摘要或边界不符", transport, n)
			}
			gotItems = append(gotItems, page.Items...)
			gotDirs = append(gotDirs, page.Plan.PlannedMkdirs...)
		}
		if !slices.Equal(gotItems, stored.Items) || !slices.Equal(gotDirs, stored.PlannedMkdirs) {
			t.Fatalf("%s 分页核对时发生遗漏、重复或目标改写", transport)
		}
		for n, want := range []string{"demo.srt", "token=[REDACTED]"} {
			var page struct {
				Plan fileops.Plan `json:"plan"`
			}
			call(plansTool, obj{"plan_id": id, "page": n + 1, "page_size": 1}, &page)
			groups := page.Plan.PreservedSiblings
			if len(groups) != 1 || groups[0].Count != 2 || !slices.Equal(groups[0].Names, []string{want}) {
				t.Fatalf("保留项分页有误 %+v", groups)
			}
		}
	}
	var cancelled struct {
		fileops.Plan
		More bool `json:"has_more"`
	}
	c := mcpTestClient{server: env.Server, transport: "stdio"}
	var result mcp.ToolCallResult
	resp := c.rpc(t, key, "tools/call", obj{"name": cancelTool, "arguments": obj{"plan_id": id}}, &result)
	if resp.Error != nil || result.IsError || len(result.Content) != 1 || json.Unmarshal([]byte(result.Content[0].Text), &cancelled) != nil ||
		!cancelled.More || cancelled.PlanDigest != digest || len(cancelled.Items) != 50 || cancelled.Status != "cancelled" {
		t.Fatal("取消时未返回计划首页")
	}
	plans, err := env.Ops.ListPlans(t.Context(), fileops.ListFilter{})
	if err != nil || plans.Total != 1 || env.Writes() != 0 {
		t.Fatal("幂等预览重复落库或触发了云端写入")
	}
}
