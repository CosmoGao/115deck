package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/mcp"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/cookie"
	"github.com/CosmoGao/115deck/internal/provider/openapi"
	"github.com/CosmoGao/115deck/internal/risk"
	"github.com/CosmoGao/115deck/internal/server/fileopstest"
)

type sampleCredentials struct{}

func (sampleCredentials) GetCookie(context.Context) (cookie.CookieSet, error) {
	return cookie.CookieSet{UID: "demo", CID: "demo", SEID: "demo"}, nil
}

func (sampleCredentials) GetAccessToken(context.Context) (string, int64, error) {
	return "demo", 1, nil
}

func (sampleCredentials) RefreshAccessToken(context.Context, int64) (string, int64, error) {
	return "", 0, provider.ErrAuthExpired
}

type ancestorCloud struct {
	mode                            string
	fileAncestor                    atomic.Bool
	getCount                        atomic.Int32
	movedTo, locked, probes, writes atomic.Int32
}

type fields = map[string]any

// 10 为授权目录，11 为样本目录，12 为目标目录，13 在授权范围之外。
func (c *ancestorCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		c.writes.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	c.getCount.Add(1)
	q := r.URL.Query()
	if r.URL.Path == "/open/folder/get_info" && c.mode == "openapi" {
		fmt.Fprint(w, `{"state":true,"data":{"file_id":21,"file_name":"one.txt","file_category":1,"parent_id":11,"size_byte":24}}`)
		return
	}
	if r.Header.Get("Cookie") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	names := map[string]string{"0": "root", "10": "demo", "11": "input", "12": "output", "13": "other",
		"21": "one.txt", "22": "two.txt", "23": "three.txt", "24": "four.txt", "25": "five.txt", "26": "keep.txt"}
	parents := map[string]string{"0": "0", "10": "0", "11": "10", "12": "10", "13": "0",
		"21": "11", "22": "11", "23": "11", "24": "11", "25": "11", "26": "11"}
	if moved := c.movedTo.Load(); moved != 0 {
		parents["21"] = strconv.Itoa(int(moved))
	}
	path := func(id string) []fields {
		var nodes []fields
		for {
			node := fields{"cid": id, "pid": parents[id], "name": names[id], "p_cid": "999"}
			if id == "11" && c.fileAncestor.Load() {
				node["file_category"] = 1
			}
			nodes = append(nodes, node)
			if id == "0" {
				break
			}
			id = parents[id]
		}
		slices.Reverse(nodes)
		return nodes
	}
	entry := func(id string) fields {
		if id[0] == '2' {
			return fields{"fid": id, "cid": parents[id], "n": names[id], "s": 24, "sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
		}
		return fields{"cid": id, "pid": parents[id], "n": names[id]}
	}
	out := fields{"state": true}
	id := q.Get("cid")
	switch r.URL.Path {
	case "/files/get_info":
		id = q.Get("file_id")
		if names[id] == "" || c.mode == "missing" && id == "11" {
			out["data"] = []fields{}
		} else {
			out["data"] = []fields{entry(id)}
		}
	case "/category/get":
		if c.mode != "category" || names[id] == "" {
			out["data"] = []fields{}
			break
		}
		out["file_name"], out["file_category"], out["size"] = names[id], 0, "1.2 MB"
		out["paths"] = path(parents[id])
		if id[0] == '2' {
			out["file_category"], out["size"] = 1, "24 B"
		}
	case "/files":
		out["cid"] = id
		if _, ok := names[id]; !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if q.Get("limit") == "1" {
			switch c.mode {
			case "breadcrumb":
				out["path"] = path(id)
			case "sort":
				out = fields{"state": false, "errNo": 20130827}
			}
			out["data"] = []fields{}
			break
		}
		var entries []fields
		for child, parent := range parents {
			if child != "0" && parent == id {
				entries = append(entries, entry(child))
			}
		}
		out["data"], out["count"] = entries, len(entries)
	case "/rb":
		c.probes.Add(1)
		out["rb_pass"], out["count"], out["data"] = c.locked.Load(), 0, []fields{}
	default:
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

type ancestorEnv struct {
	*fileopstest.Env
	key      string
	upstream *ancestorCloud
}

func newAncestorEnv(t *testing.T, mode string) *ancestorEnv {
	t.Helper()
	return newAncestorEnvWithGuard(t, mode, fileopstest.FastGuard())
}

func newAncestorEnvWithGuard(t *testing.T, mode string, guard *risk.Guard) *ancestorEnv {
	t.Helper()
	upstream := &ancestorCloud{mode: mode}
	srv := httptest.NewServer(upstream)
	t.Cleanup(func() {
		srv.Close()
		if n := upstream.writes.Load(); n != 0 {
			t.Errorf("上游写请求 %d 次", n)
		}
	})
	var client provider.CloudProvider = cookie.NewClient(cookie.Config{WebAPIBaseURL: srv.URL, CookieSource: sampleCredentials{}})
	if mode == "openapi" {
		client = openapi.NewClient(openapi.Config{APIBaseURL: srv.URL, TokenSource: sampleCredentials{}})
	}
	env := fileopstest.NewWithProvider(t, true, client, guard)
	_, err := env.Ops.UpdatePolicy(t.Context(), fileops.ActorAuth{IsAdmin: true}, "demo", fileops.UpdatePolicyRequest{Policy: fileops.Policy{
		Enabled: true, AllowedRootCIDs: []string{"10"}, AllowedActions: []string{"mkdir", "rename", "move", "move_and_rename"}, AllowRecycle: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := env.Auth.CreateAPIKey(t.Context(), authweb.CreateAPIKeyInput{Name: "sample", Scopes: []authweb.Scope{authweb.ScopeCloudOrganize, authweb.ScopeCloudRecycle},
		FileOpsGrant: &authweb.FileOpsGrant{AccountID: "demo", AllowedRootCIDs: []string{"10"}}})
	if err != nil {
		t.Fatal(err)
	}
	return &ancestorEnv{env, key, upstream}
}

func (e *ancestorEnv) rest(t *testing.T, path string, body any, status int, out any) {
	t.Helper()
	method := http.MethodGet
	var buf bytes.Buffer
	if body != nil {
		method = http.MethodPost
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, e.URL+"/api/v1"+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	res, err := e.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		t.Fatalf("%s HTTP %d，预期 %d", path, res.StatusCode, status)
	}
	if err = json.NewDecoder(res.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func (e *ancestorEnv) tool(t *testing.T, transport, name string, args any, out any) {
	t.Helper()
	e.checkTool(t, transport, name, args, out, false)
}

func (e *ancestorEnv) checkTool(t *testing.T, transport, name string, args any, out any, wantError bool) {
	t.Helper()
	c := mcpTestClient{server: e.Server, transport: transport}
	var result mcp.ToolCallResult
	resp := c.rpc(t, e.key, "tools/call", fields{"name": name, "arguments": args}, &result)
	if resp.Error != nil || result.IsError != wantError || len(result.Content) != 1 {
		t.Fatalf("%s %s: %+v %+v", transport, name, resp.Error, result)
	}
	if err := json.Unmarshal([]byte(result.Content[0].Text), out); err != nil {
		t.Fatal(err)
	}
}

const planPath = "/modules/fileops/plans"

func TestCookieAncestorTransports(t *testing.T) {
	for _, mode := range []string{"category", "breadcrumb", "walk", "sort"} {
		t.Run(mode, func(t *testing.T) {
			e := newAncestorEnv(t, mode)
			var list provider.DirListing
			e.rest(t, "/accounts/demo/dirs?cid=11", nil, 200, &list)
			var listed []string
			for _, entry := range list.Entries {
				listed = append(listed, entry.FileID)
			}
			slices.Sort(listed)
			if list.ChannelUsed != provider.ChannelCookie || !slices.Equal(listed, []string{"21", "22", "23", "24", "25", "26"}) {
				t.Fatal(list)
			}
			for _, id := range []string{"21", "22", "23", "24", "25", "11", "10"} {
				var info fileops.Inspection
				e.rest(t, "/accounts/demo/files/"+id, nil, 200, &info)
				want := []string{"0", "10", "11"}
				ops := []string{"rename", "move", "move_and_rename", "recycle"}
				if id == "11" || id == "10" {
					ops = []string{"mkdir"}
					want = want[:2]
					if id == "10" {
						want = want[:1]
					}
				}
				var ids []string
				for _, n := range info.Ancestors {
					ids = append(ids, n.CID)
				}
				if info.FileID != id || info.ChannelUsed != provider.ChannelCookie || info.ParentCID != want[len(want)-1] || !slices.Equal(ids, want) || !slices.Equal(info.AllowedOperations, ops) {
					t.Fatalf("详情不符 %+v", info)
				}
				for _, transport := range []string{"HTTP", "stdio"} {
					var got fileops.Inspection
					e.tool(t, transport, inspectTool, fields{"account_id": "demo", "file_id": id}, &got)
					if got.FileID != id || got.ParentCID != info.ParentCID || !slices.Equal(got.Ancestors, info.Ancestors) || !slices.Equal(got.AllowedOperations, ops) || !maps.Equal(got.UnavailableReasons, info.UnavailableReasons) {
						t.Fatalf("%s 详情与 REST 不一致 %+v", transport, got)
					}
				}
			}
			for _, transport := range []string{"REST", "HTTP", "stdio"} {
				t.Run(transport, func(t *testing.T) {
					checkAncestorPlans(t, e, transport)
				})
			}
		})
	}
}

func TestCookieAncestorStdioDefaultRate(t *testing.T) {
	if testing.Short() {
		t.Skip("默认单账号限流下两批预览需要约一分钟")
	}
	for _, mode := range []string{"category", "breadcrumb", "walk", "sort"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			e := newAncestorEnvWithGuard(t, mode, risk.NewGuard(risk.Config{}))
			start := time.Now()
			checkAncestorPlans(t, e, "stdio")
			// 两批共用一个账号。首个令牌可立即使用，其余每次读取都要等待配额。
			reads := e.upstream.getCount.Load()
			if elapsed := time.Since(start); elapsed < time.Duration(reads-1)*time.Second {
				t.Fatalf("%d 次读取仅耗时 %v，未遵守默认限流", reads, elapsed)
			}
		})
	}
}

func organizeSampleItems() []fields {
	return []fields{
		{"action": "rename", "file_id": "22", "target_name": "new.txt"},
		{"action": "move", "file_id": "23", "target_parent_cid": "12"},
		{"action": "move_and_rename", "file_id": "24", "target_root_cid": "10", "target_rel_path": "output/set/part/a.txt"},
		{"action": "move_and_rename", "file_id": "25", "target_root_cid": "10", "target_rel_path": "output/set/part/b.txt"},
	}
}

func TestCookieFileAncestorRejectsPreview(t *testing.T) {
	for _, mode := range []string{"category", "breadcrumb"} {
		t.Run(mode, func(t *testing.T) {
			e := newAncestorEnv(t, mode)
			e.upstream.fileAncestor.Store(true)
			for batch, items := range map[string][]fields{
				"recycle":  {{"action": "recycle", "file_id": "21"}},
				"organize": organizeSampleItems(),
			} {
				args := fields{"account_id": "demo", "items": items}
				for _, transport := range []string{"REST", "HTTP", "stdio"} {
					t.Run(batch+"/"+transport, func(t *testing.T) {
						var out struct{ Error struct{ Code string } }
						if transport == "REST" {
							e.rest(t, planPath, args, http.StatusConflict, &out)
						} else {
							e.checkTool(t, transport, previewTool, args, &out, true)
						}
						if out.Error.Code != "invalid_file_response" {
							t.Fatal(out)
						}
					})
				}
			}
			plans, err := e.Ops.ListPlans(t.Context(), fileops.ListFilter{AccountID: "demo"})
			if err != nil || plans.Total != 0 {
				t.Fatalf("预览被拒后保存了 %d 个计划，错误 %v", plans.Total, err)
			}
		})
	}
}

func checkAncestorPlans(t *testing.T, e *ancestorEnv, transport string) {
	t.Helper()
	preview := func(items ...fields) fileops.Plan {
		t.Helper()
		args := fields{"account_id": "demo", "items": items}
		var plan fileops.Plan
		if transport == "REST" {
			e.rest(t, planPath, args, 201, &plan)
		} else {
			e.tool(t, transport, previewTool, args, &plan)
		}
		if plan.PlanDigest == "" || plan.ChannelPlanned != provider.ChannelCookie || len(plan.Items) != len(items) || len(plan.PreservedSiblings) != 1 || plan.PreservedSiblings[0].ParentCID != "11" {
			t.Fatalf("预览不符 %+v", plan)
		}
		stored, err := e.Ops.GetPlan(t.Context(), plan.ID)
		if err != nil || stored.PlanDigest != plan.PlanDigest {
			t.Fatalf("预览摘要与保存的计划不一致，错误 %v", err)
		}
		for i, item := range plan.Items {
			if item.Status != "planned" || item.Action != items[i]["action"] || item.FileID != items[i]["file_id"] || item.BeforeParentCID != "11" || item.BeforePathDisplay != "demo/input/"+item.BeforeName {
				t.Fatalf("预览项不符 %+v", item)
			}
		}
		return plan
	}
	before := e.upstream.probes.Load()
	rec := preview(fields{"action": "recycle", "file_id": "21"})
	kept := rec.PreservedSiblings[0]
	if !rec.HasRecycle || rec.RecycleCount != 1 || e.upstream.probes.Load() != before+1 || len(rec.PlannedMkdirs) != 0 || kept.Count != 5 ||
		!slices.Equal(kept.Names, []string{"five.txt", "four.txt", "keep.txt", "three.txt", "two.txt"}) {
		t.Fatalf("回收预览不符 %+v", rec)
	}
	plan := preview(organizeSampleItems()...)
	kept = plan.PreservedSiblings[0]
	if plan.HasRecycle || len(plan.PlannedMkdirs) != 2 || kept.Count != 2 || !slices.Equal(kept.Names, []string{"keep.txt", "one.txt"}) {
		t.Fatalf("整理预览不符 %+v", plan)
	}
	for i, want := range []string{"output/set", "output/set/part"} {
		dir := plan.PlannedMkdirs[i]
		if dir.RootCID != "10" || dir.RelDir != want || dir.Status != "planned" {
			t.Fatal(dir)
		}
	}
	for i, want := range []string{"11/new.txt", "12/three.txt", "10/output/set/part/a.txt", "10/output/set/part/b.txt"} {
		item := plan.Items[i]
		if item.TargetRootCID+"/"+item.TargetRelPath != want {
			t.Fatal(item)
		}
	}
}

func TestAncestorDenials(t *testing.T) {
	for _, tc := range []struct {
		mode   string
		status int
		code   fileops.ErrorCode
	}{
		{"openapi", 409, fileops.ErrAncestors},
		{"missing", 409, fileops.ErrAncestors},
		{"outside", 403, fileops.ErrOutOfScope},
		{"locked", 409, fileops.ErrPasswordLocked},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			e := newAncestorEnv(t, tc.mode)
			if tc.mode == "outside" {
				e.upstream.movedTo.Store(13)
			}
			if tc.mode == "locked" {
				e.upstream.locked.Store(1)
			}
			if tc.code == fileops.ErrAncestors {
				var info fileops.Inspection
				e.rest(t, "/accounts/demo/files/21", nil, 200, &info)
				if info.FileID != "21" || info.ParentCID != "11" || len(info.Ancestors) != 0 || len(info.AllowedOperations) != 0 || info.UnavailableReasons["rename"] != string(tc.code) {
					t.Fatal(info)
				}
			}
			action := fields{"action": "rename", "file_id": "21", "target_name": "new.txt"}
			if tc.mode == "locked" {
				action = fields{"action": "recycle", "file_id": "21"}
			}
			var out struct{ Error struct{ Code string } }
			e.rest(t, planPath, fields{"account_id": "demo", "items": []fields{action}}, tc.status, &out)
			if out.Error.Code != string(tc.code) {
				t.Fatal(out)
			}
		})
	}
}

func TestCookieMoveAfterPreview(t *testing.T) {
	for _, parent := range []int32{12, 13} {
		t.Run(fmt.Sprint(parent), func(t *testing.T) {
			e := newAncestorEnv(t, "category")
			var plan fileops.Plan
			e.rest(t, planPath, fields{"account_id": "demo", "items": []fields{{"action": "rename", "file_id": "21", "target_name": "new.txt"}}}, 201, &plan)
			e.upstream.movedTo.Store(parent)
			e.rest(t, planPath+"/"+plan.ID+"/execute", fileops.ExecuteRequest{PlanDigest: plan.PlanDigest, IdempotencyKey: "sample"}, 202, &fileops.Plan{})
			deadline := time.Now().Add(5 * time.Second)
			for {
				p, err := e.Ops.GetPlan(t.Context(), plan.ID)
				if err != nil {
					t.Fatal(err)
				}
				if p.Status != "running" {
					code := p.Items[0].ReasonCode
					if code != "source_changed" && !(parent == 13 && code == "out_of_authorized_scope") {
						t.Fatalf("未拒绝源变更 %+v", p.Items[0])
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("执行超时")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
