package fileops

import (
	"strconv"
	"strings"
	"testing"

	"github.com/CosmoGao/115deck/internal/provider"
)

func TestRecycleAcrossPages(t *testing.T) {
	for _, mode := range []string{"new", "stale", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			src := f.nodes["21"]
			src.SHA1, src.ChecksumAvailable = "", false
			f.nodes["21"] = src
			for j := range provider.MaxListDirLimit {
				f.bin = append(f.bin, provider.RecycleBinEntry{ID: strconv.FormatInt(10000+j, 10), CID: "11", Name: "other", DeletedAt: f.cloud.now})
			}
			// 旧候选在第二页。模拟上游将新项也排在末页，或延迟返回新项。
			f.bin = append(f.bin, provider.RecycleBinEntry{ID: "701", CID: "11", Name: src.Name, Size: src.Size, DeletedAt: f.cloud.now})
			f.afterRecycle = func() {
				newest := f.bin[0]
				f.bin = f.bin[1:]
				if mode != "stale" {
					f.bin = append(f.bin, newest)
				}
				if mode == "concurrent" {
					f.bin[0].ID = "991"
				}
			}
			p := f.execute(f.preview(recycle("21")))
			i := p.Items[0]
			if mode == "new" {
				if i.Status != "succeeded" || i.RecycleItemID != "721" || i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint == "" {
					t.Fatal(i)
				}
			} else {
				if i.Status != "needs_manual" || i.RecycleItemID != "" || i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint != "" {
					t.Fatal(i)
				}
				_, err := f.RevertRecycledItem(t.Context(), admin, p.ID, i.ID)
				want(t, err, ErrState)
				f.retry(p)
			}
			f.checkWrites("recycle:21")
		})
	}
}

func TestRecycleRestartBeforeAcknowledgement(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	src := f.nodes["21"]
	old := provider.RecycleBinEntry{ID: "701", CID: "11", Name: src.Name, Size: src.Size, SHA1: src.SHA1, DeletedAt: f.cloud.now}
	f.bin = []provider.RecycleBinEntry{old}
	p := f.preview(recycle("21"))
	f.fault = func(call string) error {
		stored, err := f.GetPlan(ctx, p.ID)
		if err != nil {
			t.Error(err)
			return err
		}
		i := stored.Items[0]
		if i.StepState != "recycle_requested" || i.checkpoint == nil || !i.checkpoint.PreviousMatches[old.ID] || strings.Contains(encode(i), "previous_matches") {
			t.Error("写前断点未保存或泄露回收站历史")
		}
		// 上游已移入，此时进程退出，没有机会保存成功响应。
		entry := old
		entry.ID = "721"
		f.bin = append(f.bin, entry)
		delete(f.nodes, "21")
		f.Service.stop()
		return transient
	}
	p = f.execute(p)
	if p.Status != "interrupted" || p.Items[0].StepState != "recycle_requested" {
		t.Fatal(p.Status, p.Items[0])
	}
	f.Stop(ctx)
	f.Service = NewService(f.cfg)
	must(t, f.Start(ctx))
	f.fault = nil
	p = f.retry(p)
	i := p.Items[0]
	if i.Status != "succeeded" || i.RecycleItemID != "721" || i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint == "" || i.checkpoint != nil {
		t.Fatal(i)
	}
	f.checkWrites("recycle:21")
}

func TestRecycleUnconfirmedResponseNeverResent(t *testing.T) {
	f := setup(t)
	p := f.preview(recycle("21"))
	f.fault = func(string) error { return transient }
	p = f.execute(p)
	if p.NeedsManualCount != 1 || p.Items[0].RecycleItemID != "" {
		t.Fatal(p.Items[0])
	}
	f.retry(p)
	f.checkWrites("recycle:21")
}

func TestRecycleRetryRechecksGates(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want ErrorCode
	}{
		{"source", &provider.APIError{HTTPStatus: 405}, ErrSourceChanged},
		{"parent", &provider.APIError{Code: 911}, ErrAncestors},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.fault = func(string) error { return tc.err }
			p := f.execute(f.preview(recycle("21")))
			i := p.Items[0]
			if p.Status != "paused_risk" || i.StepState != "pending" || i.checkpoint != nil || i.RecoveryHint != nil {
				t.Fatal(p.Status, i)
			}
			f.guard.ResumeAccount("demo")
			f.fault = nil
			f.policy.AllowRecycle = false
			f.update()
			_, err := f.RetryFailed(t.Context(), admin, p.ID, RetryRequest{})
			want(t, err, ErrRecycleDenied)
			f.policy.AllowRecycle = true
			f.update()
			f.locked = true
			p = f.retry(p)
			if p.Items[0].ReasonCode != string(ErrPasswordLocked) {
				t.Fatal(p.Items[0])
			}
			f.locked = false
			f.mutate = func(v *provider.FileInfo) {
				if tc.name == "source" && v.FileID == "21" {
					v.Size++
				}
				if tc.name == "parent" && v.FileID == "11" {
					v.Ancestors = nil
				}
			}
			p = f.retry(p)
			if p.Items[0].Status != "skipped" || p.Items[0].ReasonCode != string(tc.want) {
				t.Fatal(p.Items[0])
			}
			f.checkWrites("recycle:21")
		})
	}
}

func TestRecycleAuthExpiredDuringVerification(t *testing.T) {
	f := setup(t)
	f.afterRecycle = func() { f.probeErr = provider.ErrAuthExpired }
	p := f.execute(f.preview(recycle("21")))
	i := p.Items[0]
	if i.Status != "failed" || i.StepState != "recycled_pending_verification" || i.checkpoint == nil {
		t.Fatal(i)
	}
	f.probeErr = nil
	p = f.retry(p)
	if p.SucceededCount != 1 || p.Items[0].RecycleItemID != "721" {
		t.Fatal(p.Items[0])
	}
	f.checkWrites("recycle:21")
}

func TestRecycleParentChainLostAfterPreview(t *testing.T) {
	f := setup(t)
	p := f.preview(recycle("21"))
	f.mutate = func(v *provider.FileInfo) {
		if v.FileID == "11" {
			v.Ancestors = nil
		}
	}
	p = f.execute(p)
	if p.Items[0].ReasonCode != string(ErrAncestors) {
		t.Fatal(p.Items[0])
	}
	f.checkWrites()
}

func TestSingleRevertStillChecksGrant(t *testing.T) {
	f := setup(t)
	p := f.execute(f.preview(recycle("21"), recycle("22")))
	f.policy.MaxBatchItems = 1
	f.update()
	key := ActorAuth{Kind: "api_key", ActorID: "demo-key", CanRecycle: true, BoundAccountID: "demo", BoundRootCIDs: []string{"12"}}
	revert := func() error {
		_, err := f.RevertRecycledItem(t.Context(), key, p.ID, p.Items[0].ID)
		return err
	}
	want(t, revert(), ErrOutOfScope)
	key.BoundRootCIDs = []string{"11"}
	key.BoundAccountID = "other"
	want(t, revert(), ErrOutOfScope)
	key.BoundAccountID = "demo"
	f.policy.AllowRecycle = false
	f.update()
	want(t, revert(), ErrRecycleDenied)
	f.policy.AllowRecycle = true
	f.update()
	must(t, revert())
	f.checkWrites("recycle:21", "recycle:22", "revert:721")
}

func TestInspectRootFileExcludesRecycle(t *testing.T) {
	f := setup(t)
	f.add("21", "0", "episode.mkv", false)
	f.policy.AllowedRootCIDs = []string{"0"}
	_, err := f.UpdatePolicy(t.Context(), admin, "demo", UpdatePolicyRequest{Policy: f.policy, ConfirmRootCIDZero: true})
	must(t, err)
	info, err := f.InspectFile(t.Context(), admin, "demo", "21")
	must(t, err)
	if info.UnavailableReasons["recycle"] != string(ErrAncestors) {
		t.Fatal(info)
	}
	f.checkWrites()
}
