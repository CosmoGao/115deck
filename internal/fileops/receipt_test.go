package fileops

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

// 模拟移入已完成，但首次读回失败。使用普通执行路径生成持久化断点。
func (f *fixture) unverified(id string) *Plan {
	f.t.Helper()
	f.afterRecycle = func() { f.probeErr = transient }
	p := f.execute(f.preview(recycle(id)))
	f.afterRecycle, f.probeErr = nil, nil
	if p.Status != "failed" || p.Items[0].StepState != "recycled_pending_verification" {
		f.t.Fatal(p.Status, p.Items[0])
	}
	return p
}

func (f *fixture) verify(p *Plan, mode string, reason ErrorCode) *Plan {
	f.t.Helper()
	ctx := f.t.Context()
	n := len(f.writes)
	got, err := f.VerifyRecycleReceipt(ctx, admin, p.ID, mode)
	must(f.t, err)
	ok := reason == ""
	if got.CanApply != ok || got.Applied != (ok && mode == "apply") || got.ReasonCode != reason || len(f.writes) != n {
		f.t.Fatalf("核验结果 %+v，预期模式 %s 原因 %s，写入 %v", got, mode, reason, f.writes)
	}
	after, err := f.GetPlan(ctx, p.ID)
	must(f.t, err)
	if !got.Applied {
		if !reflect.DeepEqual(p, after) {
			f.t.Fatal("未补齐却改变了原计划")
		}
		return after
	}
	i := after.Items[0]
	if after.Status != "completed" || after.SucceededCount != 1 || after.FailedCount+after.NeedsManualCount != 0 ||
		i.Status != "succeeded" || i.StepState != "done" || i.Attempts != p.Items[0].Attempts || i.ReasonCode != "" ||
		i.RecycleItemID != "7"+i.FileID || i.checkpoint != nil || i.RecoveryHint == nil ||
		i.RecoveryHint.RevertEndpoint != "/api/v1/modules/fileops/plans/"+p.ID+"/items/"+i.ID+"/revert" {
		f.t.Fatal(after.Status, i)
	}
	return after
}

func TestReceiptTwoIndependentPlans(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(map[bool]string{false: "visible", true: "delayed"}[delayed], func(t *testing.T) {
			f := setup(t)
			first := f.unverified("21")
			// 旧版未拿到回执，只有请求时间、摘要和旧候选。
			_, err := f.cfg.DB.Exec(`UPDATE fileops_plan_items SET step_state='recycle_requested',reason_code='invalid_file_response' WHERE plan_id=?`, first.ID)
			must(t, err)
			first, err = f.GetPlan(t.Context(), first.ID)
			must(t, err)
			old := f.bin[0]
			if delayed {
				f.bin = nil
			}
			f.cloud.now = f.cloud.now.Add(time.Hour)
			f.receipt = "722"
			second := f.unverified("22")
			if delayed {
				f.bin = append(f.bin, old)
			}
			f.Stop(t.Context())
			f.Service = NewService(f.cfg)
			must(t, f.Start(t.Context()))
			for _, mode := range []string{"check", "apply"} {
				f.verify(first, mode, ErrBinDrift)
				if delayed {
					f.verify(second, mode, ErrBinDrift)
				} else {
					f.verify(second, mode, "")
				}
			}
			f.checkWrites("recycle:21", "recycle:22")
		})
	}
}

func TestReceiptRestartAfterSubmission(t *testing.T) {
	f := setup(t)
	f.afterRecycle = func() { f.Service.stop() }
	p := f.execute(f.preview(recycle("21")))
	if p.Status != "interrupted" || p.Items[0].StepState != "recycled_pending_verification" {
		t.Fatal(p.Status, p.Items[0])
	}
	f.Stop(t.Context())
	f.Service = NewService(f.cfg)
	must(t, f.Start(t.Context()))
	f.verify(p, "check", "")
	f.verify(p, "apply", "")
	_, err := f.VerifyRecycleReceipt(t.Context(), admin, p.ID, "apply")
	want(t, err, ErrState)
	f.checkWrites("recycle:21")
}

func TestReceiptEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixture)
		code   ErrorCode
	}{
		{"source", func(f *fixture) { f.nodes["21"] = f.removed["721"] }, ErrSourcePresent},
		{"empty", func(f *fixture) { f.bin = nil }, ErrNoCandidate},
		{"other-source", func(f *fixture) { f.bin[0].SourceFileID = "22" }, ErrNoCandidate},
		{"other-parent", func(f *fixture) { f.bin[0].CID = "12" }, ErrNoCandidate},
		{"other-name", func(f *fixture) { f.bin[0].Name = "different" }, ErrNoCandidate},
		{"size", func(f *fixture) { f.bin[0].Size++ }, ErrNoCandidate},
		{"no-hash", func(f *fixture) { f.bin[0].SHA1 = "" }, ErrNoCandidate},
		{"hash", func(f *fixture) { f.bin[0].SHA1 = strings.Repeat("B", 40) }, ErrNoCandidate},
		{"early", func(f *fixture) { f.bin[0].DeletedAt = f.cloud.now.Add(-time.Second) }, ErrNoCandidate},
		{"late", func(f *fixture) { f.bin[0].DeletedAt = f.cloud.now.Add(121 * time.Second) }, ErrNoCandidate},
		{"receipt", func(f *fixture) { f.bin[0].ID = "999" }, ErrReceiptMismatch},
		{"duplicate", func(f *fixture) { e := f.bin[0]; e.ID = "999"; f.bin = append(f.bin, e) }, ErrMultipleCandidates},
		{"drift", func(f *fixture) { f.bin = append(f.bin, provider.RecycleBinEntry{ID: "999"}) }, ErrBinDrift},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.receipt = "721"
			p := f.unverified("21")
			// 即使已知回执与源标识同时命中，仍须逐次核对其他证据。
			f.bin[0].SourceFileID = "21"
			f.verify(p, "check", "")
			tc.change(f)
			f.verify(p, "apply", tc.code)
			f.verify(p, "check", tc.code)
			f.checkWrites("recycle:21")
		})
	}
}

func TestReceiptRechecksAuthorization(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	a := ActorAuth{Kind: "api_key", ActorID: "owner", BoundAccountID: "demo", BoundRootCIDs: []string{"10"}, CanRecycle: true}
	p, err := f.CreatePlan(ctx, a, request(recycle("21")))
	must(t, err)
	f.afterRecycle = func() { f.probeErr = transient }
	_, err = f.ExecutePlan(ctx, a, p.ID, confirmation(p))
	must(t, err)
	p = f.waitPlan(p.ID)
	f.probeErr = nil
	deny := func(actor ActorAuth, code ErrorCode) {
		t.Helper()
		for _, mode := range []string{"check", "apply"} {
			_, err := f.VerifyRecycleReceipt(ctx, actor, p.ID, mode)
			want(t, err, code)
			current, err := f.GetPlan(ctx, p.ID)
			must(t, err)
			if !reflect.DeepEqual(current, p) {
				t.Fatal("拒绝后计划变化")
			}
		}
	}
	calls := f.calls
	deny(admin, ErrInsufficientScope)
	other := a
	other.ActorID = "other"
	deny(other, ErrInsufficientScope)
	other = a
	other.CanRecycle = false
	deny(other, ErrInsufficientScope)
	other = a
	other.BoundAccountID = "other"
	deny(other, ErrOutOfScope)
	f.policy.AllowRecycle = false
	f.update()
	deny(a, ErrRecycleDenied)
	if f.calls != calls {
		t.Fatal("拒绝授权前不应查询云端")
	}
	f.policy.AllowRecycle = true
	f.update()
	other = a
	other.BoundRootCIDs = []string{"12"}
	deny(other, ErrOutOfScope)
	f.policy.AllowedRootCIDs = []string{"12"}
	f.update()
	deny(a, ErrOutOfScope)
	f.policy.AllowedRootCIDs = []string{"10"}
	f.update()
	f.locked = true
	deny(a, ErrPasswordLocked)
	f.locked = false
	f.probeErr = provider.ErrAuthExpired
	deny(a, "upstream_auth_expired")
	f.probeErr = provider.ErrRateLimited
	deny(a, "risk_circuit_open")
	f.router.InvalidatePinnedChannels()
	deny(a, "channel_not_configured")
	f.checkWrites("recycle:21")
}

func TestReceiptInvalidCheckpoint(t *testing.T) {
	for _, mutation := range []string{
		"recovery_hint=''", "recovery_hint='{}'", "recovery_hint='?'",
		"recovery_hint=json_set(recovery_hint,'$.checkpoint.ids_digest','broken')",
		"recovery_hint=json_set(recovery_hint,'$.checkpoint.receipt','0')",
		"recovery_hint=json_set(recovery_hint,'$.parent_cid','12')",
		"recovery_hint=json_remove(recovery_hint,'$.deleted_at')",
		"channel_used='cookie'", "step_state='pending'", "recycle_item_id='99'",
	} {
		f := setup(t)
		p := f.unverified("21")
		_, err := f.cfg.DB.Exec("UPDATE fileops_plan_items SET "+mutation+" WHERE plan_id=?", p.ID)
		must(t, err)
		calls := f.calls
		for _, mode := range []string{"check", "apply"} {
			_, err = f.VerifyRecycleReceipt(t.Context(), admin, p.ID, mode)
			want(t, err, ErrReceiptCheckpoint)
		}
		if mutation == "step_state='pending'" {
			// 即使误用了普通重试，只要已有断点就不得再次移入。
			if got := f.retry(p).Items[0]; got.ReasonCode != string(ErrReceiptCheckpoint) {
				t.Fatal(got)
			}
		}
		if f.calls != calls {
			t.Fatal("断点无效时仍有上游请求", mutation)
		}
		f.checkWrites("recycle:21")
	}
}

func TestReceiptRejectsBatchAndConcurrentChange(t *testing.T) {
	f := setup(t)
	p := f.preview(recycle("21"), recycle("22"))
	f.afterRecycle = func() { f.probeErr = transient }
	p = f.execute(p)
	_, err := f.VerifyRecycleReceipt(t.Context(), admin, p.ID, "apply")
	want(t, err, ErrState)
	f.probeErr = nil
	f.checkWrites("recycle:21")
	p = f.unverified("22")
	f.mutate = func(i *provider.FileInfo) {
		if i.FileID == "11" {
			_, err := f.cfg.DB.Exec("UPDATE fileops_plans SET status='running' WHERE id=?", p.ID)
			must(t, err)
		}
	}
	_, err = f.VerifyRecycleReceipt(t.Context(), admin, p.ID, "apply")
	want(t, err, ErrState)
	current, err := f.GetPlan(t.Context(), p.ID)
	must(t, err)
	if current.Status != "running" || current.Items[0].RecycleItemID != "" {
		t.Fatal("并发变更被覆盖")
	}
	f.checkWrites("recycle:21", "recycle:22")
}

func TestReceiptRejectedWriteSurvivesStop(t *testing.T) {
	for _, tc := range []struct {
		cause error
		code  ErrorCode
	}{
		{provider.ErrRecycleWarning, "recycle_warning"},
		{provider.ErrInvalidFileResponse, ErrWriteInvalid},
	} {
		f := setup(t)
		f.fault = func(string) error {
			f.Service.stop()
			return tc.cause
		}
		p := f.execute(f.preview(recycle("21")))
		if p.Status != "interrupted" || p.Items[0].RecoveryHint.WriteReasonCode != tc.code {
			t.Fatal(p.Status, p.Items[0])
		}
		f.Stop(t.Context())
		f.Service = NewService(f.cfg)
		must(t, f.Start(t.Context()))
		calls := f.calls
		_, err := f.VerifyRecycleReceipt(t.Context(), admin, p.ID, "apply")
		want(t, err, ErrReceiptCheckpoint)
		if f.calls != calls {
			t.Fatal("不应绕过写入警告继续核验")
		}
		f.checkWrites("recycle:21")
	}
}

func TestReceiptLegacyRequestAfterCrash(t *testing.T) {
	f := setup(t)
	p := f.unverified("21")
	// 模拟旧版进程在移入后、持久化回执前退出，重启只修复本地运行态。
	_, err := f.cfg.DB.Exec(`UPDATE fileops_plans SET status='running',failed_count=0;
		UPDATE fileops_plan_items SET status='running',step_state='recycle_requested',reason_code='',error_message=''`)
	must(t, err)
	f.Stop(t.Context())
	f.Service = NewService(f.cfg)
	must(t, f.Start(t.Context()))
	p, err = f.GetPlan(t.Context(), p.ID)
	must(t, err)
	if p.Status != "interrupted" || p.Items[0].RecoveryHint.WriteReasonCode != "" {
		t.Fatal(p.Status, p.Items[0])
	}
	f.verify(p, "check", "")
	f.verify(p, "apply", "")
	f.checkWrites("recycle:21")
}
