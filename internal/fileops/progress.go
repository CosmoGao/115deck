package fileops

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

type execution struct {
	remote
	svc  *Service
	plan *Plan
	dirs map[string]*PlanDir
}

// 明细、计数和审计在同一事务落盘。请求完成后即使服务正在退出也须记录断点。
func (x *execution) save(i *Item, event string) error {
	s, p := x.svc, x.plan
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := s.immediate(ctx, func(c *sql.Conn) error {
		return x.saveItem(ctx, c, i, event)
	})
	if err == nil {
		s.publish(p, "plan_updated")
	}
	return err
}

func (x *execution) saveItem(ctx context.Context, c *sql.Conn, i *Item, event string) error {
	s, p := x.svc, x.plan
	ts := s.timestamp()
	hint := ""
	if i.RecoveryHint != nil {
		hint = encode(recoveryRecord{RecoveryHint: *i.RecoveryHint, Checkpoint: i.checkpoint})
	}
	res, err := c.ExecContext(ctx, `UPDATE fileops_plan_items SET step_state=?,actual_parent_cid=?,actual_name=?,recycle_item_id=?,
   recovery_hint=?,reverted_at=NULLIF(?,''),status=?,reason_code=?,error_message=?,attempts=?,channel_used=?,executed_at=NULLIF(?,''),updated_at=?
   WHERE id=? AND plan_id=?`, i.StepState, i.ActualParentCID, i.ActualName, i.RecycleItemID, hint, i.RevertedAt, i.Status, i.ReasonCode, i.ErrorMessage,
		i.Attempts, i.ChannelUsed, i.ExecutedAt, ts, i.ID, p.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrState
	}
	counts := Counts{TotalItems: p.TotalItems, PlannedMkdirCount: p.PlannedMkdirCount}
	for _, entry := range p.Items {
		switch entry.Status {
		case "succeeded":
			counts.SucceededCount++
		case "skipped":
			counts.SkippedCount++
		case "failed":
			counts.FailedCount++
		case "needs_manual":
			counts.NeedsManualCount++
		case "reverted":
			counts.RevertedCount++
		}
	}
	p.Counts = counts
	err = c.QueryRowContext(ctx, `UPDATE fileops_plans SET succeeded_count=?,skipped_count=?,failed_count=?,needs_manual_count=?,reverted_count=?,updated_at=?
   WHERE id=? RETURNING status`, p.SucceededCount, p.SkippedCount, p.FailedCount, p.NeedsManualCount, p.RevertedCount, ts, p.ID).Scan(&p.Status)
	if err != nil {
		return err
	}
	summary := strconv.Itoa(i.Seq) + " " + i.Action + " " + i.StepState + " " + i.Status + " " + i.ReasonCode
	if i.RecoveryHint != nil && i.RecoveryHint.WriteReasonCode != "" {
		summary += " " + string(i.RecoveryHint.WriteReasonCode)
	}
	return s.audit(ctx, c, p.AccountID, p.ID, event, summary)
}

func (x *execution) saveDir(d *PlanDir, err error) error {
	if err != nil {
		d.Status, d.ReasonCode = "failed", string(Code(err))
		if Code(err) == ErrTargetExists {
			d.Status = "skipped"
		}
	}
	ctx := context.Background()
	s, p := x.svc, x.plan
	return s.immediate(ctx, func(c *sql.Conn) error {
		_, e := c.ExecContext(ctx, `UPDATE fileops_plan_dirs SET created_cid=?,status=?,reason_code=?,updated_at=? WHERE plan_id=? AND id=?`,
			d.CreatedCID, d.Status, d.ReasonCode, s.timestamp(), p.ID, d.ID)
		if e != nil {
			return e
		}
		return s.audit(ctx, c, p.AccountID, p.ID, "directory_updated", strconv.Itoa(d.Seq)+" "+d.Status+" "+d.ReasonCode)
	})
}

func (s *Service) finish(id, status, reason string) error {
	ctx := context.Background()
	var p Plan
	err := s.immediate(ctx, func(c *sql.Conn) error {
		ts := s.timestamp()
		res, err := c.ExecContext(ctx, `UPDATE fileops_plans SET status=?,error_message=?,updated_at=?,finished_at=? WHERE id=? AND status='running'`,
			status, reason, ts, ts, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		p, err = scanPlan(c.QueryRowContext(ctx, "SELECT "+planColumns+" FROM fileops_plans WHERE id=?", id))
		if err != nil {
			return err
		}
		return s.audit(ctx, c, p.AccountID, id, "plan_"+status, reason)
	})
	if err != nil || p.ID == "" {
		return err
	}
	s.publish(&p, "plan_updated")
	switch status {
	case "completed", "completed_with_issues":
		s.publish(&p, "plan_completed")
	case "failed", "interrupted", "paused_risk":
		s.publish(&p, "plan_failed")
	}
	return nil
}

func (s *Service) run(ctx context.Context, a ActorAuth, id string) {
	status, reason := "interrupted", ""
	defer func() {
		if err := s.finish(id, status, reason); err != nil {
			_ = s.finish(id, "interrupted", "checkpoint_failed")
		}
	}()
	p, err := s.GetPlan(ctx, id)
	if err != nil || p.Status != "running" {
		return
	}
	if p.PlanDigest != p.digest() {
		status, reason = "failed", string(ErrDigest)
		return
	}
	r, err := s.authorize(ctx, a, p)
	if err != nil {
		reason = string(Code(err))
		return
	}
	x := execution{r, s, p, map[string]*PlanDir{}}
	for j := range p.PlannedMkdirs {
		d := &p.PlannedMkdirs[j]
		x.dirs[d.RootCID+"/"+d.RelDir] = d
	}
	for j := range p.Items {
		i := &p.Items[j]
		if i.Status != "planned" && i.Status != "failed" && i.Status != "running" {
			continue
		}
		if ctx.Err() != nil || p.Status != "running" {
			return
		}
		i.Attempts++
		i.ChannelUsed, i.Status, i.ReasonCode, i.ErrorMessage = p.ChannelPlanned, "running", "", ""
		if err = x.save(i, "item_started"); err != nil || p.Status != "running" {
			return
		}
		err = x.execute(ctx, i)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			i.Status, i.StepState = "succeeded", "done"
		} else {
			i.ReasonCode = string(Code(err))
			switch Code(err) {
			case ErrOutOfScope:
				i.Status, i.ReasonCode = "skipped", "out_of_scope"
			case ErrSourceChanged, ErrTargetChanged, ErrTargetExists, ErrAncestors:
				i.Status = "skipped"
			case ErrManual, "recycle_warning", ErrReceiptCheckpoint, ErrWriteInvalid, ErrSourcePresent,
				ErrNoCandidate, ErrMultipleCandidates, ErrReceiptMismatch, ErrBinDrift:
				i.Status = "needs_manual"
			default:
				i.Status = "failed"
			}
			if isRisk(err) {
				i.Status = "running"
			}
			if i.ErrorMessage == "" {
				i.ErrorMessage = i.ReasonCode
			}
		}
		i.ExecutedAt = s.timestamp()
		if e := x.save(i, "item_updated"); e != nil {
			return
		}
		if isRisk(err) {
			status, reason = "paused_risk", i.ReasonCode
			return
		}
		if errors.Is(err, ErrState) || p.Status != "running" {
			return
		}
	}
	switch {
	case p.FailedCount == p.TotalItems:
		status = "failed"
	case p.FailedCount+p.SkippedCount+p.NeedsManualCount > 0:
		status = "completed_with_issues"
	default:
		status = "completed"
	}
}
