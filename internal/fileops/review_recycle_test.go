package fileops

import (
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

// 同秒内已有两个历史回收项，第二项与当前目标同名、同父目录、同大小。
// 新回执不带回收项 ID，列表也尚未刷新。不能把旧项当作新项。
func TestReviewStaleBin(t *testing.T) {
	f := setup(t)
	src := f.nodes["21"]
	src.SHA1, src.ChecksumAvailable = "", false
	f.nodes["21"] = src
	stamp := f.cloud.now
	f.cloud.now = stamp.Add(800 * time.Millisecond)
	f.bin = []provider.RecycleBinEntry{
		{ID: "702", CID: "11", Name: "other.txt", Size: 1, DeletedAt: stamp},
		{ID: "701", CID: "11", Name: src.Name, Size: src.Size, DeletedAt: stamp},
	}
	old := src
	old.FileID = "31"
	f.removed["701"] = old
	f.afterRecycle = func() { f.bin = f.bin[1:] }
	p := f.execute(f.preview(recycle("21")))
	item := p.Items[0]
	if item.RecycleItemID == "701" || item.Status == "succeeded" {
		_, err := f.RevertRecycledItem(t.Context(), admin, p.ID, item.ID)
		t.Fatalf("新项 721 尚不可见，得到 %s，绑定 %q，还原调用 %v，旧文件已还原=%v，事后核验=%v",
			item.Status, item.RecycleItemID, f.writes, f.nodes["31"].FileID == "31", err)
	}
	f.checkWrites("recycle:21")
}

// 真实回执丢失的模拟。上游已完成移入，但客户端只收到传输错误。
func TestReviewLostRecycleResponse(t *testing.T) {
	f := setup(t)
	p := f.preview(recycle("21"))
	f.fault = func(call string) error {
		if call != "recycle:21" {
			return nil
		}
		src := f.nodes["21"]
		f.bin = []provider.RecycleBinEntry{{ID: "721", CID: src.ParentCID, Name: src.Name,
			Size: src.Size, SHA1: src.SHA1, DeletedAt: f.cloud.now}}
		f.removed["721"] = src
		delete(f.nodes, "21")
		return transient
	}
	p = f.execute(p)
	f.fault = nil
	if p.Items[0].Status == "failed" {
		p = f.retry(p)
	}
	i := p.Items[0]
	f.checkWrites("recycle:21")
	if i.Status != "needs_manual" && !(i.Status == "succeeded" && i.RecycleItemID == "721" && i.RecoveryHint != nil) {
		t.Fatalf("已移入且列表可核实，结果 %s/%s，回收项 %q，恢复指引=%v", i.Status, i.ReasonCode, i.RecycleItemID, i.RecoveryHint)
	}
}

// 根目录没有上级。不能先返回成功和还原入口，再因原目录先天缺少祖先而拒绝。
func TestReviewRootRecovery(t *testing.T) {
	f := setup(t)
	f.add("0", "", "root", true)
	f.add("21", "0", "episode.mkv", false)
	f.policy.AllowedRootCIDs = []string{"0"}
	_, err := f.UpdatePolicy(t.Context(), admin, "demo", UpdatePolicyRequest{Policy: f.policy, ConfirmRootCIDZero: true})
	must(t, err)
	p, err := f.CreatePlan(t.Context(), admin, request(recycle("21")))
	if err != nil {
		if Code(err) != ErrAncestors && Code(err) != ErrRecoverability {
			t.Fatal(err)
		}
		f.checkWrites()
		return
	}
	p = f.execute(p)
	if len(f.writes) == 0 && (p.Items[0].ReasonCode == string(ErrAncestors) || p.Items[0].ReasonCode == string(ErrRecoverability)) {
		return
	}
	if p.SucceededCount != 1 {
		t.Fatal(p.Items[0].Status, p.Items[0].ReasonCode, f.writes)
	}
	_, err = f.RevertRecycledItem(t.Context(), admin, p.ID, p.Items[0].ID)
	if err != nil {
		t.Fatalf("根目录文件已回收，原目录和授权未变，但还原返回 %v，写调用 %v", err, f.writes)
	}
	f.checkWrites("recycle:21", "revert:721")
}

// 单条还原应按本次操作的条目数检查上限。
func TestReviewSingleRevertLimit(t *testing.T) {
	f := setup(t)
	p := f.execute(f.preview(recycle("21"), recycle("22")))
	if p.SucceededCount != 2 {
		t.Fatal("原批次未成功")
	}
	f.policy.MaxBatchItems = 1
	f.update()
	_, err := f.RevertRecycledItem(t.Context(), admin, p.ID, p.Items[0].ID)
	if err != nil {
		t.Fatalf("批次上限从 20 调为 1，单条还原返回 %v", err)
	}
	f.checkWrites("recycle:21", "recycle:22", "revert:721")
}
