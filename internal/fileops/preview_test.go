package fileops

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

func TestPolicyAndInspection(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	key := ActorAuth{Kind: "api_key", ActorID: "reader", BoundAccountID: "demo", BoundRootCIDs: []string{"11"}}
	check := func(a ActorAuth, in ItemInput, code ErrorCode) {
		t.Helper()
		_, err := f.CreatePlan(ctx, a, request(in))
		want(t, err, code)
	}
	f.cfg.Enabled = false
	check(admin, move("21"), ErrFileOpsDisabled)
	_, err := f.ExecutePlan(ctx, admin, "missing", ExecuteRequest{})
	want(t, err, ErrFileOpsDisabled)
	_, err = f.RetryFailed(ctx, admin, "missing", RetryRequest{})
	want(t, err, ErrFileOpsDisabled)
	_, err = f.RevertRecycledItem(ctx, admin, "missing", "missing")
	want(t, err, ErrFileOpsDisabled)
	out, err := f.InspectFile(ctx, admin, "demo", "21")
	must(t, err)
	if len(out.AllowedOperations) > 0 || out.UnavailableReasons["move"] != "fileops_disabled" {
		t.Fatal(out)
	}
	f.cfg.Enabled = true
	f.policy.Enabled = false
	f.update()
	check(admin, move("21"), ErrPolicyDisabled)
	f.policy.Enabled = true
	f.update()
	check(key, move("21"), ErrInsufficientScope)
	key.CanOrganize = true
	check(key, recycle("21"), ErrInsufficientScope)
	check(key, move("21"), ErrOutOfScope)
	out, err = f.InspectFile(ctx, key, "demo", "21")
	must(t, err)
	if !slices.Contains(out.AllowedOperations, "rename") || out.UnavailableReasons["recycle"] != "insufficient_scope" || out.ParentCID != "11" || out.ChannelUsed != "openapi" {
		t.Fatal(out)
	}
	p, err := f.CreatePlan(ctx, key, request(rename("21", "x")))
	must(t, err)
	_, err = f.ExecutePlan(ctx, admin, p.ID, confirmation(p))
	want(t, err, ErrInsufficientScope)
	key.BoundAccountID = "other"
	check(key, rename("21", "x"), ErrOutOfScope)
	key.BoundAccountID = "demo"
	key.BoundRootCIDs = nil
	check(key, move("21"), ErrInsufficientScope)
	key.CanRecycle = true
	key.CanOrganize = false
	key.BoundRootCIDs = []string{"10"}
	_, err = f.CreatePlan(ctx, key, request(recycle("21"), move("22")))
	want(t, err, ErrInsufficientScope)
	_, err = f.UpdatePolicy(ctx, key, "demo", UpdatePolicyRequest{})
	want(t, err, ErrAdminRequired)
	f.policy.AllowRecycle = false
	f.update()
	check(admin, recycle("21"), ErrRecycleDenied)
	f.policy.AllowedRootCIDs = []string{"0"}
	_, err = f.UpdatePolicy(ctx, admin, "demo", UpdatePolicyRequest{Policy: f.policy})
	want(t, err, "root_confirmation_required")
	_, err = f.UpdatePolicy(ctx, admin, "demo", UpdatePolicyRequest{Policy: f.policy, ConfirmRootCIDZero: true})
	must(t, err)
	for _, bad := range []string{"", "00", " 0", "x", "1,2", "-1", "+1"} {
		f.policy.AllowedRootCIDs = []string{bad}
		_, err = f.UpdatePolicy(ctx, admin, "demo", UpdatePolicyRequest{Policy: f.policy})
		want(t, err, ErrInvalid)
	}
	f.policy.AllowedRootCIDs = []string{"10"}
	for _, op := range []string{"recycle", "other"} {
		p := f.policy
		p.AllowedActions = []string{op}
		_, err = f.UpdatePolicy(ctx, admin, "demo", UpdatePolicyRequest{Policy: p})
		want(t, err, ErrInvalid)
	}
	f.policy.MaxBatchItems = 1
	f.update()
	_, err = f.CreatePlan(ctx, admin, request(move("21"), move("22")))
	want(t, err, "batch_limit_exceeded")
	f.caps.Move = false
	check(admin, move("21"), ErrUnsupported)
	f.caps.Move = true
	for _, bad := range []string{"11", "21", "12"} {
		f.mutate = func(v *provider.FileInfo) {
			if v.FileID == bad {
				v.Ancestors = nil
			}
		}
		if bad == "11" {
			check(admin, rename("21", "x"), ErrAncestors)
		} else {
			check(admin, move("21"), ErrAncestors)
		}
	}
	f.checkWrites()
}

func TestSelectedOnlyAndDirectories(t *testing.T) {
	f := setup(t)
	p := f.preview(ItemInput{Action: "move_and_rename", FileID: "21", TargetRootCID: "10", TargetRelPath: "sorted/show/season/ep01.mkv"})
	if len(p.PreservedSiblings) != 1 || p.PreservedSiblings[0].Count != 4 || !slices.Equal(p.PreservedSiblings[0].Names, []string{"ep01_cutA.srt", "ep01_cutB.mkv", "poster.jpg", "series.nfo"}) ||
		len(p.PlannedMkdirs) != 2 || p.PlannedMkdirs[0].RelDir != "sorted/show" || p.PlannedMkdirs[1].RelDir != "sorted/show/season" {
		t.Fatal(encode(p))
	}
	p = f.execute(p)
	if p.Status != "completed" || p.Items[0].ActualName != "ep01.mkv" || p.Items[0].ActualParentCID != p.PlannedMkdirs[1].CreatedCID || f.nodes["11"].Name != "raw" {
		t.Fatal(encode(p))
	}
	for _, id := range []string{"22", "23", "24", "25"} {
		if f.nodes[id].ParentCID != "11" {
			t.Fatal(id)
		}
	}
	f.checkWrites("mkdir:show", "mkdir:season", "move:21", "rename:21")
}

func TestCompareSelection(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	_, err := f.cfg.DB.Exec(`INSERT INTO compare_runs(id,account_id,local_root,status,started_at,updated_at) VALUES('cmp','demo','demo','completed','','');
 INSERT INTO compare_items(id,run_id,category,rel_path,remote_file_id) VALUES(1,'cmp','moved_or_renamed','season/a','21'),(2,'cmp','moved_or_renamed','season/b','22'),(3,'cmp','remote_only','c','23')`)
	must(t, err)
	req := CreatePlanRequest{AccountID: "demo", CompareRunID: "cmp", CompareItemIDs: []int64{2, 1}, TargetRootCID: "12"}
	p, err := f.CreatePlan(ctx, admin, req)
	must(t, err)
	if p.Items[0].CompareItemID != 2 || p.Items[0].FileID != "22" || p.Items[1].TargetName != "a" || p.PlannedMkdirCount != 1 {
		t.Fatal(encode(p))
	}
	req.Action = "recycle"
	_, err = f.CreatePlan(ctx, admin, req)
	want(t, err, ErrInvalid)
	req.CompareItemIDs = []int64{3}
	q, err := f.CreatePlan(ctx, admin, req)
	must(t, err)
	if !q.HasRecycle || q.Items[0].FileID != "23" {
		t.Fatal(q)
	}
	req.CompareItemIDs = []int64{4}
	_, err = f.CreatePlan(ctx, admin, req)
	want(t, err, ErrNotFound)
	f.checkWrites()
	_, err = f.cfg.DB.Exec("DELETE FROM compare_runs WHERE id='cmp'")
	must(t, err)
	p = f.execute(p)
	if p.SucceededCount != 2 {
		t.Fatal(encode(p))
	}
	f.checkWrites("mkdir:season", "move:22", "rename:22", "move:21", "rename:21")
}

func TestNamesAndCollisions(t *testing.T) {
	f := setup(t)
	for _, name := range []string{"", "..", ".", "../x", "x/y", "a\\b", "x\n", "/a", " a", strings.Repeat("x", 256)} {
		_, err := f.CreatePlan(t.Context(), admin, request(rename("21", name)))
		want(t, err, ErrInvalid)
	}
	for _, rel := range []string{"x/../y", "x//y", "x/", "/a"} {
		_, err := f.CreatePlan(t.Context(), admin, request(ItemInput{Action: "mkdir", TargetRootCID: "12", TargetRelPath: rel}))
		want(t, err, ErrInvalid)
	}
	_, err := f.CreatePlan(t.Context(), admin, request(move("11")))
	want(t, err, ErrInvalid)
	_, err = f.CreatePlan(t.Context(), admin, request(move("21"), recycle("21")))
	want(t, err, ErrInvalid)
	f.add("31", "12", "ep01_cutA.mkv", false)
	f.add("32", "12", "target", true)
	p := f.preview(both("21", "series.nfo"), both("22", "x"), ItemInput{Action: "move_and_rename", FileID: "23", TargetRootCID: "10", TargetRelPath: "sorted/x"}, both("24", "target"))
	if p.NeedsManualCount != 3 || p.SkippedCount != 1 || p.Items[0].ReasonCode != "double_name_collision" || p.Items[1].ReasonCode != "batch_duplicate_target" || p.Items[2].ReasonCode != "batch_duplicate_target" || p.Items[3].ReasonCode != "target_name_exists" {
		t.Fatal(encode(p))
	}
	f.execute(p)
	f.checkWrites()
	f.policy.AllowedActions = []string{"move_and_rename"}
	f.update()
	_, err = f.CreatePlan(t.Context(), admin, request(ItemInput{Action: "move_and_rename", FileID: "21", TargetRootCID: "12", TargetRelPath: "missing/a"}))
	want(t, err, "action_not_allowed")
}

func TestConfirmationIdempotencyAndExpiry(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	req := request(move("21"))
	req.PreviewIdempotencyKey = "once"
	p, err := f.CreatePlan(ctx, admin, req)
	must(t, err)
	q, err := f.CreatePlan(ctx, admin, req)
	must(t, err)
	if q.ID != p.ID || len(p.PlanDigest) != 64 {
		t.Fatal(q)
	}
	req.Items[0] = move("22")
	_, err = f.CreatePlan(ctx, admin, req)
	want(t, err, ErrConflict)
	bad := confirmation(p)
	bad.PlanDigest = "changed"
	_, err = f.ExecutePlan(ctx, admin, p.ID, bad)
	want(t, err, ErrDigest)
	bad = confirmation(p)
	bad.IdempotencyKey = " "
	_, err = f.ExecutePlan(ctx, admin, p.ID, bad)
	want(t, err, ErrInvalid)
	f.checkWrites()
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.ExecutePlan(ctx, admin, p.ID, confirmation(p)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := f.execute(p); got.SucceededCount != 1 || got.Items[0].Attempts != 1 {
		t.Fatal(encode(got))
	}
	f.checkWrites("move:21")
	exp := f.preview(move("22"))
	other := confirmation(exp)
	other.IdempotencyKey = confirmation(p).IdempotencyKey
	_, err = f.ExecutePlan(ctx, admin, exp.ID, other)
	want(t, err, ErrConflict)
	f.cloud.now = f.cloud.now.Add(30 * time.Minute)
	_, err = f.ExecutePlan(ctx, admin, exp.ID, confirmation(exp))
	want(t, err, ErrExpired)
	if f.waitPlan(exp.ID).Status != "expired" {
		t.Fatal("计划过期未落库")
	}
	changed := f.preview(move("23"))
	_, err = f.cfg.DB.Exec("UPDATE fileops_plan_items SET target_parent_cid='13' WHERE plan_id=?", changed.ID)
	must(t, err)
	_, err = f.ExecutePlan(ctx, admin, changed.ID, confirmation(changed))
	want(t, err, ErrDigest)
	f.checkWrites("move:21")
}
