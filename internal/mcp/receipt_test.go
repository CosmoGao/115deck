package mcp_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/server/fileopstest"
)

// 两种协议都经过真实 HTTP 客户端。模拟上游在首次移入后立刻隐藏源文件，
// 暂时无法证明按 ID 查询未命中，随后才给出明确的缺失码。
func TestReceiptHTTP(t *testing.T) {
	for _, tc := range []struct {
		name              string
		channel           provider.ChannelType
		status            int
		ack, step, reason string
	}{
		{"empty-errno", provider.ChannelCookie, 200, `{"state":true,"errno":""}`, "recycled_pending_verification", "recycle_category_unconfirmed"},
		{"empty-data", provider.ChannelCookie, 200, `{"state":true,"data":""}`, "recycled_pending_verification", "recycle_category_unconfirmed"},
		{"lost", provider.ChannelCookie, 503, "", "recycle_requested", "recycle_category_unconfirmed"},
		{"wrong-parent", provider.ChannelCookie, 200, `{"state":true,"data":{"21":{"pid":10,"rid":88}}}`, "recycle_requested", "recycle_write_invalid"},
		{"hidden-item", provider.ChannelOpenAPI, 200, `{"state":true,"data":{"state":true,"data":[{"file_id":"99","warning":1}]}}`, "recycle_requested", "recycle_write_invalid"},
		{"open", provider.ChannelOpenAPI, 200, `{"state":true,"data":{"tid":"88"}}`, "recycled_pending_verification", "recycle_detail_unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var ready atomic.Bool
			var conflict atomic.Value
			if tc.reason == "recycle_write_invalid" {
				// 即使后续所有读回都能匹配，也必须先拒绝异常写回执。
				ready.Store(true)
			}
			var writes, lists, binReads atomic.Int32
			var deleted atomic.Int64
			sum := strings.Repeat("C", 40)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					if writes.Add(1) != 1 || (r.URL.Path != "/rb/delete" && r.URL.Path != "/open/ufile/delete") {
						t.Error("意外写入")
						w.WriteHeader(400)
						return
					}
					deleted.Store(time.Now().Unix())
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.ack)
					return
				}
				fault, _ := conflict.Load().(string)
				out := fields{"state": true}
				switch r.URL.Path {
				case "/files/get_info", "/open/folder/get_info":
					id := r.URL.Query().Get("file_id")
					if id == "11" {
						dir := fields{"file_id": "11", "file_category": 0, "file_name": "input", "parent_id": "10", "path": []fields{{"cid": 0}, {"cid": 10}}}
						if fault == "parent" {
							dir["cid"] = 12
						}
						out["data"] = dir
					} else if id != "21" {
						t.Error("意外查询")
					} else if deleted.Load() == 0 {
						out["data"] = fields{"file_id": "21", "file_category": 1, "file_name": "sample", "size_byte": 5, "sha1": sum, "parent_id": "11", "path": []fields{{"cid": 0}, {"cid": 10}, {"cid": 11}}}
					} else if fault == "detail" {
						out["data"], out["error"] = []fields{}, fields{"kind": "unknown"}
					} else if tc.channel == provider.ChannelCookie {
						out["errno"], out["data"] = "", []fields{}
					} else if !ready.Load() {
						out["data"] = fields{}
					} else {
						out = fields{"state": false, "code": 430004}
					}
				case "/category/get":
					if fault == "category" {
						out["data"], out["error_msg"] = []fields{}, "lookup failed"
					} else if !ready.Load() {
						out = fields{"count": 0, "folder_count": 0, "file_name": "", "file_category": 0, "paths": []fields{}}
					} else {
						out = fields{"state": false, "errno": 430004}
					}
				case "/files", "/open/ufile/files":
					lists.Add(1)
					out["data"], out["count"] = []fields{{"fid": "21", "cid": "11", "pid": "11", "fc": 1, "fs": 5, "s": 5, "n": "sample", "fn": "sample"}}, 1
				case "/rb", "/open/rb/list":
					binReads.Add(1)
					rows := []fields{}
					if stamp := deleted.Load(); stamp != 0 {
						row := fields{"id": "88", "cid": "11", "file_name": "sample", "file_size": 5, "sha1": sum, "dtime": stamp}
						if tc.channel == provider.ChannelOpenAPI {
							row["fid"] = "21"
						}
						rows = append(rows, row)
					}
					out["rb_pass"], out["data"], out["count"] = 0, rows, len(rows)
					switch fault {
					case "entry-lock":
						rows[0]["rb_pass"] = 1
					case "source":
						rows[0]["fid"] = 23
					case "source-conflict":
						rows[0]["file_id"], rows[0]["fid"] = "21", 23
					case "size":
						rows[0]["s"] = 6
					case "name":
						rows[0]["n"] = "other"
					case "list":
						out["list"] = []fields{{"id": "87", "file_size": 5}}
					}
				default:
					t.Error("意外读取")
					w.WriteHeader(400)
					return
				}
				_ = json.NewEncoder(w).Encode(out)
			}))
			defer upstream.Close()
			var client provider.CloudProvider = cookie.NewClient(cookie.Config{CookieSource: sampleCredentials{}, WebAPIBaseURL: upstream.URL})
			if tc.channel == provider.ChannelOpenAPI {
				client = openapi.NewClient(openapi.Config{APIBaseURL: upstream.URL, TokenSource: sampleCredentials{}})
			}
			env := fileopstest.NewWithProvider(t, true, client, fileopstest.FastGuard())
			ctx := t.Context()
			_, err := env.Ops.UpdatePolicy(ctx, fileops.ActorAuth{IsAdmin: true}, "demo", fileops.UpdatePolicyRequest{Policy: fileops.Policy{Enabled: true, AllowedRootCIDs: []string{"10"}, AllowRecycle: true}})
			if err != nil {
				t.Fatal(err)
			}
			view, key, err := env.Auth.CreateAPIKey(ctx, authweb.CreateAPIKeyInput{Name: "sample", Scopes: []authweb.Scope{authweb.ScopeCloudRecycle}, FileOpsGrant: &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"10"}}})
			if err != nil {
				t.Fatal(err)
			}
			e := ancestorEnv{Env: env, key: key}
			var p *fileops.Plan
			e.tool(t, "HTTP", previewTool, fields{"account_id": "demo", "items": []fields{{"action": "recycle", "file_id": "21"}}}, &p)
			if writes.Load() != 0 || p.ChannelPlanned != tc.channel {
				t.Fatal("预览错误")
			}
			e.tool(t, "HTTP", executeTool, fields{"plan_id": p.ID, "plan_digest": p.PlanDigest, "idempotency_key": "demo-" + p.ID, "confirm_recycle": true, "expected_recycle_count": 1}, &fileops.Plan{})
			deadline := time.Now().Add(5 * time.Second)
			for {
				p, err = env.Ops.GetPlan(ctx, p.ID)
				if err != nil {
					t.Fatal(err)
				}
				if p.Status != "running" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("计划未完成")
				}
				time.Sleep(5 * time.Millisecond)
			}
			i := p.Items[0]
			if tc.reason == "recycle_write_invalid" {
				if i.Status != "needs_manual" || i.ReasonCode != tc.reason || i.StepState != tc.step || i.RecycleItemID != "" ||
					i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint != "" || i.RecoveryHint.Instructions == "" || writes.Load() != 1 {
					t.Fatal("异常回执未保留人工核对途径", i)
				}
				return
			}
			if i.Status != "failed" || i.StepState != tc.step || i.ReasonCode != tc.reason || i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint != "" || i.RecycleItemID != "" ||
				(i.RecoveryHint.WriteReasonCode == "recycle_write_server_error") != (tc.status == 503) {
				t.Fatal(p.Status, i)
			}
			before, scans := binReads.Load(), lists.Load()
			var denied fileops.ReceiptResult
			e.tool(t, "HTTP", receiptTool, fields{"plan_id": p.ID, "mode": "check"}, &denied)
			if denied.CanApply || string(denied.ReasonCode) != tc.reason || binReads.Load() != before {
				t.Fatal(denied)
			}
			ready.Store(true)
			// 对同一断点逐一引入冲突，验证两种模式都保留完整原计划，恢复正常后仍可补齐。
			for _, test := range []struct {
				fault           string
				reason, failure fileops.ErrorCode
			}{
				{"detail", fileops.ErrReceiptDetail, ""},
				{"category", fileops.ErrReceiptCategory, ""},
				{"parent", "", "invalid_file_response"},
				{"entry-lock", "", fileops.ErrPasswordLocked},
				{"source", fileops.ErrNoCandidate, ""},
				{"source-conflict", "", fileops.ErrRecoverability},
				{"name", "", fileops.ErrRecoverability},
				{"size", "", fileops.ErrRecoverability},
				{"list", "", fileops.ErrRecoverability},
			} {
				fault := test.fault
				if fault == "category" && tc.channel != provider.ChannelCookie {
					continue
				}
				conflict.Store(fault)
				for _, mode := range []string{"check", "apply"} {
					args := fields{"plan_id": p.ID, "mode": mode}
					if test.reason != "" {
						var res fileops.ReceiptResult
						e.tool(t, "HTTP", receiptTool, args, &res)
						if res.CanApply || res.Applied || res.ReasonCode != test.reason {
							t.Fatal(fault, mode, res)
						}
					} else {
						var res struct {
							Error struct {
								Code string `json:"code"`
							} `json:"error"`
						}
						e.checkTool(t, "HTTP", receiptTool, args, &res, true)
						if res.Error.Code != string(test.failure) {
							t.Fatal(fault, mode, res)
						}
					}
					cur, err := env.Ops.GetPlan(ctx, p.ID)
					if err != nil || !reflect.DeepEqual(cur, p) || writes.Load() != 1 {
						t.Fatal("冲突补查改变计划或追加云写入", fault, mode, err)
					}
				}
			}
			conflict.Store("")
			before = binReads.Load()
			var check fileops.ReceiptResult
			e.rest(t, planPath+"/"+p.ID+"/recycle-receipt", fields{"mode": "check"}, 200, &check)
			got, err := env.Ops.GetPlan(ctx, p.ID)
			if err != nil || !check.CanApply || check.Applied || !reflect.DeepEqual(p, got) {
				t.Fatal(check, err)
			}
			// 检查之后收回权限，原密钥也不能据旧结论提交。
			if _, err = env.Auth.UpdateAPIKeyPermissions(ctx, view.ID, authweb.APIKeyPermissions{Scopes: []authweb.Scope{authweb.ScopeRead}}); err != nil {
				t.Fatal(err)
			}
			var rejection fields
			e.rest(t, planPath+"/"+p.ID+"/recycle-receipt", fields{"mode": "apply"}, 403, &rejection)
			if _, err = env.Auth.UpdateAPIKeyPermissions(ctx, view.ID, authweb.APIKeyPermissions{Scopes: view.Scopes, FileOpsGrant: view.FileOpsGrant}); err != nil {
				t.Fatal(err)
			}
			var applied fileops.ReceiptResult
			e.tool(t, "HTTP", receiptTool, fields{"plan_id": p.ID, "mode": "apply"}, &applied)
			var page struct {
				Items []fileops.Item `json:"items"`
			}
			e.tool(t, "HTTP", plansTool, fields{"plan_id": p.ID}, &page)
			item := page.Items[0]
			if !applied.Applied || item.RecycleItemID != "88" || item.RecoveryHint == nil || item.RecoveryHint.RevertEndpoint != "/api/v1"+planPath+"/"+p.ID+"/items/"+item.ID+"/revert" ||
				binReads.Load() != before+2 || lists.Load() != scans || writes.Load() != 1 {
				t.Fatal(applied, item, writes.Load())
			}
		})
	}
}
