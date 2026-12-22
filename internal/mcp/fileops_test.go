package mcp_test

import (
	"encoding/json"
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
					for _, name := range []string{previewTool, executeTool, retryTool, cancelTool, revertTool} {
						allowed := cloud && (name != revertTool || scope == authweb.ScopeCloudRecycle)
						tool, ok := seen[name]
						if ok != (enabled && allowed) {
							t.Fatalf("%s: %s 可见性错误", scope, name)
						}
						if ok {
							count++
							if tool.Annotations.ReadOnlyHint {
								t.Fatal("写工具标注错误")
							}
							if name == previewTool && len(tool.InputSchema["oneOf"].([]any)) != 2 {
								t.Fatal("预览缺少互斥模式")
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
					Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"rename"}, AllowRecycle: true,
				}})
				if err != nil {
					t.Fatal(err)
				}
				rename := params{"account_id": "demo", "items": []params{{"file_id": "21", "action": "rename", "target_name": "episode.mkv"}}}
				recycle := params{"account_id": "demo", "items": []params{{"file_id": "21", "action": "recycle"}}}
				call(org, inspectTool, params{"account_id": "demo", "file_id": "21"}, &info, "")
				if !slices.Equal(info.AllowedOperations, []string{"rename"}) {
					t.Fatal(info.AllowedOperations)
				}
				call(org, previewTool, recycle, nil, "insufficient_scope")
				call(rec, previewTool, rename, nil, "insufficient_scope")
				call(org, previewTool, params{"account_id": "demo", "items": rename["items"], "compare_run_id": "c"}, nil, "params")
				call(org, previewTool, params{"account_id": "demo", "compare_run_id": "c", "compare_item_ids": []int{1}}, nil, "params")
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
					call(key, executeTool, confirm, nil, "")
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
						call(org, retryTool, params{"plan_id": plan.ID}, nil, "")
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
