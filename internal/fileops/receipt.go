package fileops

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"reflect"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

const (
	ErrReceiptDetail      ErrorCode = "recycle_detail_unconfirmed"
	ErrReceiptCategory    ErrorCode = "recycle_category_unconfirmed"
	ErrReceiptCheckpoint  ErrorCode = "recycle_checkpoint_invalid"
	ErrWriteInvalid       ErrorCode = "recycle_write_invalid"
	ErrSourcePresent      ErrorCode = "recycle_source_present"
	ErrNoCandidate        ErrorCode = "recycle_no_matching_item"
	ErrMultipleCandidates ErrorCode = "recycle_multiple_matches"
	ErrReceiptMismatch    ErrorCode = "recycle_receipt_mismatch"
	ErrBinDrift           ErrorCode = "recycle_bin_changed"
)

// 只返回核验结论。候选、回收站历史和未落盘的还原入口不对外暴露。
type ReceiptResult struct {
	CanApply   bool      `json:"can_apply"`
	Applied    bool      `json:"applied"`
	ReasonCode ErrorCode `json:"reason_code,omitempty"`
}

func (x *execution) validCheckpoint(i *Item) bool {
	p, cp, hint := x.plan, i.checkpoint, i.RecoveryHint
	if i.Action != "recycle" || i.IsDir || i.Attempts < 1 || i.RecycleItemID != "" || i.RevertedAt != "" ||
		i.ChannelUsed != p.ChannelPlanned || p.ChannelUsed != p.ChannelPlanned ||
		cp == nil || hint == nil || hint.RevertEndpoint != "" || hint.ParentCID != i.BeforeParentCID ||
		!validCID(hint.ParentCID) || hint.ParentCID == "0" || hint.DeletedAt.IsZero() ||
		len(cp.IDsDigest) != 64 || i.ChecksumAvailable != (i.BeforeSHA1 != "") {
		return false
	}
	if _, err := hex.DecodeString(cp.IDsDigest); err != nil {
		return false
	}
	confirmed, err := time.Parse(time.RFC3339Nano, p.ConfirmedAt)
	if err != nil || hint.DeletedAt.Before(confirmed) || hint.DeletedAt.After(x.svc.now()) {
		return false
	}
	switch i.StepState {
	case "recycle_requested":
		if cp.Receipt != "" {
			return false
		}
		switch hint.WriteReasonCode {
		case "", "recycle_write_transport", "recycle_write_server_error":
		default:
			return false
		}
	case "recycled_pending_verification":
		if hint.WriteReasonCode != "" || cp.Receipt != "" && (!validCID(cp.Receipt) || cp.Receipt == "0") {
			return false
		}
	default:
		return false
	}
	for id, matched := range cp.PreviousMatches {
		if !matched || !validCID(id) || id == "0" || id == cp.Receipt {
			return false
		}
	}
	return true
}

// 首次读回、断点重试和独立补查共用同一判定。整个过程只读原通道。
func (x *execution) findReceipt(ctx context.Context, i *Item) (*provider.RecycleBinEntry, error) {
	if !x.validCheckpoint(i) {
		return nil, ErrReceiptCheckpoint
	}
	if err := x.refresh(ctx, "recycle", x.plan.TotalItems); err != nil {
		return nil, err
	}
	if _, err := x.directory(ctx, i.BeforeParentCID); err != nil {
		return nil, err
	}
	_, err := x.pin.GetFileInfo(ctx, i.FileID)
	if err == nil {
		return nil, ErrSourcePresent
	}
	if !errors.Is(err, provider.ErrNotFound) {
		if isRisk(err) || provider.IsAuthExpired(err) || errors.Is(err, provider.ErrChannelNotConfigured) || provider.IsUnsupportedCapability(err) {
			return nil, err
		}
		var api *provider.APIError
		if errors.As(err, &api) && api.Operation == "getCategory" {
			return nil, ErrReceiptCategory
		}
		return nil, ErrReceiptDetail
	}
	after, err := x.snapshotBin(ctx, i)
	if err != nil {
		return nil, err
	}
	cp, start := i.checkpoint, i.RecoveryHint.DeletedAt
	var match *provider.RecycleBinEntry
	for j := range after.candidates {
		e := &after.candidates[j]
		if cp.PreviousMatches[e.ID] || e.DeletedAt.Before(start.Truncate(time.Second)) || e.DeletedAt.After(start.Add(2*time.Minute)) {
			continue
		}
		if match != nil {
			return nil, ErrMultipleCandidates
		}
		match = e
	}
	if match == nil {
		return nil, ErrNoCandidate
	}
	if cp.Receipt != "" && cp.Receipt != match.ID {
		return nil, ErrReceiptMismatch
	}
	// 排除唯一新候选后，全量 ID 必须与请求前完全一致。
	delete(after.ids, match.ID)
	for id := range cp.PreviousMatches {
		if !after.ids[id] {
			return nil, ErrBinDrift
		}
	}
	if after.idsDigest() != cp.IDsDigest {
		return nil, ErrBinDrift
	}
	if err = x.refresh(ctx, "recycle", x.plan.TotalItems); err != nil {
		return nil, err
	}
	return match, nil
}

// VerifyRecycleReceipt 不进入通用执行队列。即使断点无效或重试并发，也没有发送移入请求的路径。
func (s *Service) VerifyRecycleReceipt(ctx context.Context, a ActorAuth, id, mode string) (result ReceiptResult, err error) {
	defer func() { s.auditRejection(ctx, "verify_receipt", err) }()
	if !s.cfg.Enabled {
		return result, ErrFileOpsDisabled
	}
	if !a.IsAdmin && !a.CanRecycle {
		return result, ErrInsufficientScope
	}
	if mode != "check" && mode != "apply" {
		return result, ErrInvalid
	}
	var account, kind, actor string
	err = s.cfg.DB.QueryRowContext(ctx, "SELECT account_id,actor_kind,actor_id FROM fileops_plans WHERE id=?", id).Scan(&account, &kind, &actor)
	if err != nil {
		return result, err
	}
	if kind != a.Kind || actor != a.ActorID {
		return result, ErrInsufficientScope
	}
	defer s.lock(account)()
	p, err := s.GetPlan(ctx, id)
	if err != nil {
		return result, err
	}
	if err = checkConfirmation(p, ExecuteRequest{}, true); err != nil {
		return result, err
	}
	if p.AccountID != account || p.TotalItems != 1 || p.RecycleCount != 1 || p.PlannedMkdirCount != 0 ||
		p.Status != "failed" && p.Status != "interrupted" {
		return result, ErrState
	}
	i := &p.Items[0]
	if i.Status != "failed" && !(p.Status == "interrupted" && i.Status == "running") {
		return result, ErrState
	}
	r, err := s.authorize(ctx, a, p)
	if err != nil {
		return result, err
	}
	x := execution{remote: r, svc: s, plan: p}
	match, err := x.findReceipt(ctx, i)
	if err != nil {
		switch Code(err) {
		case ErrSourcePresent, ErrNoCandidate, ErrMultipleCandidates, ErrReceiptMismatch, ErrBinDrift, ErrManual,
			ErrReceiptCategory, ErrReceiptDetail:
			result.ReasonCode = Code(err)
			return result, nil
		}
		return result, err
	}
	result.CanApply = true
	if mode == "check" {
		return result, nil
	}
	// 网络读取期间允许取消、重试或收紧授权。提交前在同一事务复核本地快照，
	// 不复用 check 的结果，也不增加原计划的执行次数。
	err = s.immediate(ctx, func(c *sql.Conn) error {
		current, err := loadPlan(ctx, c, id)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(current, p) {
			return ErrState
		}
		policy, err := loadPolicy(ctx, c, p.AccountID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(policy, r.policy) {
			return ErrOutOfScope
		}
		x.bindReceipt(i, match)
		i.StepState, i.Status, i.ReasonCode, i.ErrorMessage = "done", "succeeded", "", ""
		if _, err = c.ExecContext(ctx, `UPDATE fileops_plans SET status='completed',error_message='',finished_at=? WHERE id=?`, s.timestamp(), id); err != nil {
			return err
		}
		return x.saveItem(ctx, c, i, "receipt_verified")
	})
	if err != nil {
		return ReceiptResult{}, err
	}
	s.publish(p, "plan_updated")
	s.publish(p, "plan_completed")
	result.Applied = true
	return result, nil
}
