package fileops

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

func TestRevalidation(t *testing.T) {
	for _, tc := range []struct {
		field  string
		weak   bool
		reason string
	}{
		{"sha1", false, "source_changed"}, {"lost_sha1", false, "source_changed"}, {"size", true, "source_changed"},
		{"parent_cid", true, "source_changed"}, {"name", true, "source_changed"}, {"file_id", true, "source_changed"}, {"is_dir", true, "source_changed"},
		{"scope", false, "out_of_scope"}, {"target", false, "out_of_scope"}, {"collision", false, "target_name_exists"}, {"none", true, ""},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f := setup(t)
			src := f.nodes["21"]
			if tc.weak {
				src.SHA1 = ""
				src.ChecksumAvailable = false
				f.nodes["21"] = src
			}
			p := f.preview(move("21"))
			switch tc.field {
			case "sha1":
				src.SHA1 = strings.Repeat("B", 40)
			case "lost_sha1":
				src.SHA1 = ""
				src.ChecksumAvailable = false
			case "size":
				src.Size++
			case "parent_cid":
				src.ParentCID = "12"
			case "name":
				src.Name = "another"
			case "file_id":
				src.FileID = "991"
			case "is_dir":
				src.IsDir = true
			case "scope":
				f.add("11", "13", "raw", true)
			case "target":
				f.add("12", "13", "sorted", true)
			case "collision":
				f.add("31", "12", src.Name, false)
			}
			f.nodes["21"] = src
			p = f.execute(p)
			i := p.Items[0]
			if tc.reason == "" {
				if p.Status != "completed" || i.ChecksumAvailable {
					t.Fatal(encode(p))
				}
				f.checkWrites("move:21")
			} else {
				if p.SkippedCount != 1 || i.ReasonCode != tc.reason || tc.reason == "source_changed" && i.ErrorMessage != strings.TrimPrefix(tc.field, "lost_") {
					t.Fatal(encode(p))
				}
				f.checkWrites()
			}
		})
	}
}

func TestCheckpointRetryBothOrders(t *testing.T) {
	for _, order := range []string{"move_then_rename", "rename_then_move"} {
		t.Run(order, func(t *testing.T) {
			f := setup(t)
			first, second, state := "move:21", "rename:21", "moved_pending_rename"
			if order == "rename_then_move" {
				f.add("31", "12", f.nodes["21"].Name, false)
				first, second, state = second, first, "renamed_pending_move"
			}
			p := f.preview(both("21", "new"), move("22"), rename("23", "series.nfo"))
			if p.Items[0].StepOrder != order {
				t.Fatal(encode(p))
			}
			f.fault = func(call string) error {
				if call == second {
					return transient
				}
				return nil
			}
			p = f.execute(p)
			if p.Status != "completed_with_issues" || p.Items[0].StepState != state || p.Items[0].ActualName != f.nodes["21"].Name || p.Items[0].ActualParentCID != f.nodes["21"].ParentCID ||
				p.FailedCount != 1 || p.SucceededCount != 1 || p.SkippedCount != 1 {
				t.Fatal(encode(p))
			}
			f.checkWrites(first, second, "move:22")
			f.fault = nil
			p = f.retry(p)
			if p.SucceededCount != 2 || p.Items[0].Attempts != 2 || p.Items[1].Attempts != 1 || p.Items[2].Attempts != 0 {
				t.Fatal(encode(p))
			}
			f.retry(p)
			f.checkWrites(first, second, "move:22", second)
		})
	}
}

func TestRiskPauseAndResume(t *testing.T) {
	for _, code := range []int64{405, 429, 911} {
		f := setup(t)
		p := f.preview(both("21", "new"), move("22"))
		f.fault = func(call string) error {
			if call == "rename:21" {
				return &provider.APIError{Code: code}
			}
			return nil
		}
		p = f.execute(p)
		if p.Status != "paused_risk" || !f.guard.State("demo").Paused || p.Items[0].StepState != "moved_pending_rename" || p.Items[1].Status != "planned" {
			t.Fatal(encode(p))
		}
		f.checkWrites("move:21", "rename:21")
		f.guard.ResumeAccount("demo")
		f.fault = nil
		p = f.retry(p)
		if p.SucceededCount != 2 {
			t.Fatal(encode(p))
		}
		f.checkWrites("move:21", "rename:21", "rename:21", "move:22")
	}
}

func TestCancellationAndRestart(t *testing.T) {
	f := setup(t)
	p := f.preview(move("21"), move("22"))
	ctx := t.Context()
	f.fault = func(call string) error {
		_, err := f.CancelPlan(ctx, admin, p.ID)
		return err
	}
	p = f.execute(p)
	if p.Status != "cancelled" || p.Items[1].Attempts != 0 || p.SucceededCount != 1 {
		t.Fatal(encode(p))
	}
	f.checkWrites("move:21")
	_, err := f.RetryFailed(ctx, admin, p.ID, RetryRequest{})
	want(t, err, ErrState)
	// 模拟单实例在仍有待执行项时重启。
	_, err = f.cfg.DB.Exec("UPDATE fileops_plans SET status='running' WHERE id=?", p.ID)
	must(t, err)
	f.fault = nil
	f.Stop(ctx)
	f.Service = NewService(f.cfg)
	must(t, f.Start(ctx))
	p = f.waitPlan(p.ID)
	if p.Status != "interrupted" {
		t.Fatal(p)
	}
	if f.retry(p).SucceededCount != 2 {
		t.Fatal("未恢复剩余项")
	}
	f.checkWrites("move:21", "move:22")
}

func TestRecycleGates(t *testing.T) {
	for _, locked := range []bool{true, false} {
		f := setup(t)
		ctx := t.Context()
		p := f.preview(recycle("21"))
		for _, bad := range []ExecuteRequest{
			{PlanDigest: p.PlanDigest, IdempotencyKey: "k", ExpectedRecycleCount: 1},
			{PlanDigest: p.PlanDigest, IdempotencyKey: "k", ConfirmRecycle: true, ExpectedRecycleCount: 2},
		} {
			_, err := f.ExecutePlan(ctx, admin, p.ID, bad)
			want(t, err, "recycle_confirmation_required")
		}
		code := ErrPasswordLocked
		if locked {
			f.locked = true
		} else {
			f.probeErr = transient
			code = ErrRecoverability
		}
		_, err := f.CreatePlan(ctx, admin, request(recycle("21")))
		want(t, err, code)
		p = f.execute(p)
		if p.Items[0].ReasonCode != string(code) || p.FailedCount != 1 {
			t.Fatal(encode(p))
		}
		f.checkWrites()
	}
}

func TestRecycleReceiptAndControlledRevert(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	ch, unsubscribe := f.cfg.EventBus.Subscribe(ctx, 50)
	defer unsubscribe()
	p := f.execute(f.preview(recycle("21")))
	i := p.Items[0]
	if i.RecycleItemID != "721" || i.RecoveryHint == nil || i.RecoveryHint.RevertEndpoint == "" || i.RecoveryHint.ParentCID != "11" {
		t.Fatal(encode(p))
	}
	revert := func(a ActorAuth, id string) error {
		_, err := f.RevertRecycledItem(ctx, a, p.ID, id)
		return err
	}
	want(t, revert(admin, "unrecorded"), ErrNotFound)
	want(t, revert(ActorAuth{}, i.ID), ErrInsufficientScope)
	f.add("11", "13", "raw", true)
	want(t, revert(admin, i.ID), ErrOutOfScope)
	f.add("11", "10", "raw", true)
	f.locked = true
	want(t, revert(admin, i.ID), ErrPasswordLocked)
	f.locked = false
	f.add("31", "11", i.BeforeName, false)
	want(t, revert(admin, i.ID), ErrTargetExists)
	delete(f.nodes, "31")
	f.bin[0].Size++
	want(t, revert(admin, i.ID), ErrManual)
	f.bin[0].Size--
	f.bin[0].SourceFileID = "22"
	want(t, revert(admin, i.ID), ErrManual)
	f.bin[0].SourceFileID = i.FileID
	must(t, revert(admin, i.ID))
	want(t, revert(admin, i.ID), ErrState)
	p = f.retry(p)
	if p.RevertedCount != 1 || p.Items[0].RevertedAt == "" || p.SucceededCount != 0 {
		t.Fatal(encode(p))
	}
	f.checkWrites("recycle:21", "revert:721")
	var audit string
	must(t, f.cfg.DB.QueryRow("SELECT group_concat(summary || details_json) FROM audit_events").Scan(&audit))
	seen := map[string]bool{}
	for len(ch) > 0 {
		ev := <-ch
		seen[ev.Type] = true
		audit += encode(ev.Payload)
	}
	if !seen["fileops.plan_updated"] || !seen["fileops.plan_completed"] || !seen["fileops.item_reverted"] || strings.Contains(audit, i.BeforeName) || strings.Contains(audit, p.PlanDigest) {
		t.Fatal(audit)
	}
}

func TestNoBlindRecycleReplay(t *testing.T) {
	for _, mode := range []string{"missing", "duplicate", "stale", "post_risk"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			f.afterRecycle = func() {
				switch mode {
				case "missing":
					f.bin = nil
				case "duplicate":
					f.bin = append(f.bin, f.bin[0])
				case "stale":
					f.bin[0].DeletedAt = f.cloud.now.Add(-time.Hour)
				case "post_risk":
					f.probeErr = provider.ErrRateLimited
				}
			}
			p := f.execute(f.preview(recycle("21")))
			if mode == "post_risk" {
				if p.Status != "paused_risk" {
					t.Fatal(encode(p))
				}
				f.probeErr = nil
				f.guard.ResumeAccount("demo")
				p = f.retry(p)
				if p.SucceededCount != 1 {
					t.Fatal(encode(p))
				}
			} else {
				if p.NeedsManualCount != 1 || p.Items[0].RecycleItemID != "" {
					t.Fatal(encode(p))
				}
				f.retry(p)
			}
			f.checkWrites("recycle:21")
		})
	}
}

func TestRecheckPolicyAndOriginalChannel(t *testing.T) {
	f := setup(t)
	p := f.preview(move("21"))
	f.policy.Enabled = false
	f.update()
	_, err := f.ExecutePlan(t.Context(), admin, p.ID, confirmation(p))
	want(t, err, ErrPolicyDisabled)
	f.policy.Enabled = true
	f.update()
	f.router = provider.NewRouter(provider.RouterConfig{AccountID: "demo", RoutingMode: provider.RoutingCookieOnly, Cookie: f.other, RiskGuard: f.guard})
	_, err = f.ExecutePlan(t.Context(), admin, p.ID, confirmation(p))
	want(t, err, "channel_not_configured")
	f.checkWrites()
	f.cloud, f.other = f.other, f.cloud
	f.other.calls = 0
	p = f.execute(f.preview(move("21")))
	if p.ChannelUsed != provider.ChannelCookie || p.SucceededCount != 1 {
		t.Fatal(encode(p))
	}
	f.checkWrites("move:21")
}

func TestExplicitMkdirAndRecheck(t *testing.T) {
	f := setup(t)
	p := f.execute(f.preview(ItemInput{Action: "mkdir", TargetRootCID: "12", TargetRelPath: "show/season"}))
	if p.SucceededCount != 1 || p.PlannedMkdirs[1].Status != "created" {
		t.Fatal(encode(p))
	}
	p = f.execute(f.preview(ItemInput{Action: "mkdir", TargetParentCID: "12", TargetName: "show"}))
	if p.SkippedCount != 1 {
		t.Fatal(encode(p))
	}
	f.checkWrites("mkdir:show", "mkdir:season")
}

func TestRetryKeyOnlyOnce(t *testing.T) {
	f := setup(t)
	f.fault = func(string) error { return transient }
	p := f.execute(f.preview(move("21")))
	for range 2 {
		_, err := f.RetryFailed(context.Background(), admin, p.ID, RetryRequest{IdempotencyKey: "retry"})
		must(t, err)
		f.waitPlan(p.ID)
	}
	f.checkWrites("move:21", "move:21")
}

func TestReceiptMismatchAfterRisk(t *testing.T) {
	f := setup(t)
	f.receipt = "999"
	f.afterRecycle = func() { f.probeErr = provider.ErrRateLimited }
	p := f.execute(f.preview(recycle("21")))
	if p.Status != "paused_risk" || strings.Contains(encode(p.Items[0]), "receipt") {
		t.Fatal(encode(p))
	}
	f.probeErr = nil
	f.guard.ResumeAccount("demo")
	p = f.retry(p)
	if p.NeedsManualCount != 1 || p.Items[0].RecycleItemID != "" {
		t.Fatal(encode(p))
	}
	f.checkWrites("recycle:21")
}

func TestLostMoveReceiptAndSecondStepCollision(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		f := setup(t)
		p := f.preview(both("21", "new"))
		f.fault = func(call string) error {
			if call == "move:21" {
				src := f.nodes["21"]
				src.ParentCID = "12"
				f.nodes["21"] = src
				if conflict {
					f.add("31", "12", "new", false)
				}
				return transient
			}
			return nil
		}
		p = f.execute(p)
		if conflict {
			if p.Items[0].ReasonCode != "target_name_exists" || p.Items[0].StepState != "moved_pending_rename" {
				t.Fatal(encode(p))
			}
			f.checkWrites("move:21")
		} else {
			if p.SucceededCount != 1 {
				t.Fatal(encode(p))
			}
			f.checkWrites("move:21", "rename:21")
		}
	}
}

func TestBatchTargetAsParentAndPreviewDisposition(t *testing.T) {
	f := setup(t)
	p := f.preview(both("21", "show"), ItemInput{Action: "move_and_rename", FileID: "22", TargetRootCID: "12", TargetRelPath: "show/episode"})
	if p.NeedsManualCount != 2 {
		t.Fatal(encode(p))
	}
	_, err := f.cfg.DB.Exec("UPDATE fileops_plan_items SET status='planned' WHERE id=?", p.Items[0].ID)
	must(t, err)
	_, err = f.ExecutePlan(t.Context(), admin, p.ID, confirmation(p))
	want(t, err, ErrDigest)
	f.checkWrites()
}

func TestPolicyWithdrawnBetweenSteps(t *testing.T) {
	f := setup(t)
	p := f.preview(both("21", "new"))
	f.fault = func(call string) error {
		f.policy.Enabled = false
		_, err := f.UpdatePolicy(t.Context(), admin, "demo", UpdatePolicyRequest{Policy: f.policy})
		return err
	}
	p = f.execute(p)
	if p.Items[0].ReasonCode != "policy_disabled" || p.Items[0].StepState != "moved_pending_rename" {
		t.Fatal(encode(p))
	}
	f.checkWrites("move:21")
}

func TestRejectedRequestAuditExcludesInputs(t *testing.T) {
	f := setup(t)
	p := f.preview(move("21"))
	_, err := f.ExecutePlan(t.Context(), admin, p.ID, ExecuteRequest{PlanDigest: "untrusted-digest", IdempotencyKey: "untrusted-key"})
	want(t, err, ErrDigest)
	var body string
	must(t, f.cfg.DB.QueryRow("SELECT summary || details_json FROM audit_events WHERE event_type='fileops.execute_rejected'").Scan(&body))
	if !strings.Contains(body, string(ErrDigest)) || strings.Contains(body, "untrusted") || strings.Contains(body, p.PlanDigest) {
		t.Fatal(body)
	}
	f.checkWrites()
}
