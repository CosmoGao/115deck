package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/CosmoGao/115deck/internal/config"
	"github.com/CosmoGao/115deck/internal/fileops"
)

func TestFileOpsScrubPaths(t *testing.T) {
	host := t.TempDir()
	const app = "123456"
	ctx := context.WithValue(t.Context(), scrubLiteralsKey{}, func() sensitiveLiterals {
		return sensitiveLiterals{all: []string{config.DefaultDataDir, host, app}, appIDs: []string{app}}
	})
	s := NewServer(Dependencies{})
	want := map[string]string{
		"target_rel_path":     "series/database/clip.mkv",
		"rel_dir":             "series/data",
		"before_path_display": "series/data/clip.mkv",
		"plan_id":             "aa123456-0000-4000-8000-000000000000",
		"plan_digest":         app + strings.Repeat("a", 58),
	}
	var got map[string]string
	if err := json.Unmarshal(s.scrubPayload(ctx, want), &got); err != nil {
		t.Fatal(err)
	}
	for field, value := range want {
		if got[field] != value {
			t.Errorf("%s 被误改写", field)
		}
	}
	raw := string(s.scrubPayload(ctx, map[string]string{
		"target_rel_path":     "series/" + app + "/clip.mkv",
		"before_path_display": "series/token=hidden-value",
		"rel_dir":             host + "/sub",
		"error_message":       "read " + host + " cookie=hidden-cookie",
	}))
	for _, hidden := range []string{host, app, "hidden-value", "hidden-cookie"} {
		if strings.Contains(raw, hidden) {
			t.Fatal("敏感字段未被清除")
		}
	}
}

func TestFileOpsPageEscapedSize(t *testing.T) {
	// 单条路径不足 4096 字节，转义后以 200 条为一页会超出 stdio 帧上限。
	path := strings.Repeat(strings.Repeat("&", 254)+"/", 15) + "clip.mkv"
	plan := fileops.Plan{ID: "preview", Items: make([]fileops.Item, 200)}
	for i := range plan.Items {
		plan.Items[i].TargetRelPath = path
	}
	s := NewServer(Dependencies{})
	resp := s.renderPlan(t.Context(), json.RawMessage("1"), planResponse{plan: &plan, filter: fileops.ListFilter{PageSize: 200}, detail: true})
	if resp.Error != nil || len(mustMarshalJSON(resp)) >= maxStdioFrameBytes {
		t.Fatal("未限制实际响应帧大小")
	}
	var page struct {
		fileops.Page[fileops.Item]
		HasMore bool `json:"has_more"`
	}
	raw := resp.Result.(ToolCallResult).Content[0].Text
	if err := json.Unmarshal([]byte(raw), &page); err != nil || !page.HasMore || page.PageSize < 1 ||
		len(page.Items) != page.PageSize || page.Items[0].TargetRelPath != path || page.Total != len(plan.Items) {
		t.Fatal("缩小首页后丢失目标或分页信息")
	}
}
