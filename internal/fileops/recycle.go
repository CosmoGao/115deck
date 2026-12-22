package fileops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/provider"
)

func (r remote) bin(ctx context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	page, err := r.pin.ListRecycleBin(ctx, offset, limit)
	if err != nil {
		if isRisk(err) || provider.IsAuthExpired(err) {
			return nil, err
		}
		return nil, ErrRecoverability
	}
	if page.PasswordLocked {
		return nil, ErrPasswordLocked
	}
	if page.Offset != offset || page.HasMore && len(page.Entries) == 0 {
		return nil, ErrRecoverability
	}
	return page, nil
}

func matchesEntry(i *Item, e provider.RecycleBinEntry) bool {
	return validCID(e.ID) && e.ID != "0" && e.CID == i.BeforeParentCID && e.Name == i.BeforeName && e.Size == i.BeforeSize &&
		(!i.ChecksumAvailable || strings.EqualFold(i.BeforeSHA1, e.SHA1)) && !e.DeletedAt.IsZero()
}

func (x *execution) recycle(ctx context.Context, i *Item) error {
	if i.StepState == "pending" {
		if err := x.wait(ctx); err != nil {
			return err
		}
		if err := x.checkSource(ctx, i); err != nil {
			return err
		}
		probe, err := x.bin(ctx, 0, 1)
		if err != nil {
			return err
		}
		if err := x.guard(ctx, "recycle"); err != nil {
			return err
		}
		started := x.svc.now()
		res, err := x.pin.Recycle(ctx, i.FileID, i.BeforeParentCID)
		if err != nil {
			return err
		}
		// 先记回执，再读回收站。后续遇到风控或网络故障只恢复核验，不再移入。
		i.StepState = "recycled_pending_verification"
		i.receipt = res.RecycleItemID
		if len(probe.Entries) > 0 {
			i.previousID = probe.Entries[0].ID
		}
		i.RecoveryHint = &RecoveryHint{ParentCID: i.BeforeParentCID, DeletedAt: started,
			Instructions: "保留期以 115 官方回收站为准，请在到期前通过官方客户端核对原目录、名称和时间后还原。"}
		if err = x.save(i, "recycle_submitted"); err != nil {
			return err
		}
		return x.verifyReceipt(ctx, i)
	}
	if i.StepState != "recycled_pending_verification" || i.RecoveryHint == nil {
		return ErrManual
	}
	return x.verifyReceipt(ctx, i)
}

func (x *execution) verifyReceipt(ctx context.Context, i *Item) error {
	page, err := x.bin(ctx, 0, 100)
	if err != nil {
		return err
	}
	start := i.RecoveryHint.DeletedAt
	var match *provider.RecycleBinEntry
	for j := range page.Entries {
		e := &page.Entries[j]
		if e.ID == i.previousID || !matchesEntry(i, *e) || e.DeletedAt.Before(start.Truncate(time.Second)) || e.DeletedAt.After(start.Add(2*time.Minute)) {
			continue
		}
		if match != nil {
			return ErrManual
		}
		match = e
	}
	if match == nil || i.receipt != "" && i.receipt != match.ID {
		return ErrManual
	}
	i.RecycleItemID = match.ID
	i.receipt, i.previousID = "", ""
	i.RecoveryHint.DeletedAt = match.DeletedAt
	i.RecoveryHint.RevertEndpoint = "/api/v1/modules/fileops/plans/" + x.plan.ID + "/items/" + i.ID + "/revert"
	return nil
}

func (x *execution) verifyBinItem(ctx context.Context, i *Item) error {
	for offset := int64(0); ; {
		page, err := x.bin(ctx, offset, 100)
		if err != nil {
			return err
		}
		for _, e := range page.Entries {
			if e.ID == i.RecycleItemID {
				if !matchesEntry(i, e) || !e.DeletedAt.Equal(i.RecoveryHint.DeletedAt) {
					return ErrManual
				}
				return nil
			}
		}
		if !page.HasMore {
			return ErrNotFound
		}
		offset += int64(len(page.Entries))
	}
}

// RevertRecycledItem 仅接受本地记录标识，不能由调用方指定上游回收项。
func (s *Service) RevertRecycledItem(ctx context.Context, a ActorAuth, id, itemID string) (result *Item, resultErr error) {
	defer func() { s.auditRejection(ctx, "revert", resultErr) }()
	if !s.cfg.Enabled {
		return nil, ErrFileOpsDisabled
	}
	if !a.IsAdmin && !a.CanRecycle {
		return nil, ErrInsufficientScope
	}
	var account string
	if err := s.cfg.DB.QueryRowContext(ctx, "SELECT account_id FROM fileops_plans WHERE id=?", id).Scan(&account); err != nil {
		return nil, err
	}
	defer s.lock(account)()
	p, err := s.GetPlan(ctx, id)
	if err != nil {
		return nil, err
	}
	j := slices.IndexFunc(p.Items, func(i Item) bool { return i.ID == itemID })
	if j < 0 {
		return nil, ErrNotFound
	}
	i := &p.Items[j]
	if i.Status != "succeeded" || i.Action != "recycle" || i.RecoveryHint == nil || !validCID(i.RecycleItemID) ||
		i.RecycleItemID == "0" || i.ChannelUsed != p.ChannelPlanned || p.PlanDigest != p.digest() {
		return nil, ErrState
	}
	r, err := s.access(ctx, a, p)
	if err != nil {
		return nil, err
	}
	if err = r.allow("recycle"); err != nil {
		return nil, err
	}
	x := execution{remote: r, svc: s, plan: p}
	if err = x.wait(ctx); err != nil {
		return nil, err
	}
	if _, err = r.directory(ctx, i.BeforeParentCID); err != nil {
		return nil, err
	}
	if err = x.verifyBinItem(ctx, i); err != nil {
		return nil, err
	}
	if err = r.free(ctx, i.BeforeParentCID, i.BeforeName); err != nil {
		return nil, err
	}
	if err = x.refresh(ctx, "recycle"); err != nil {
		return nil, err
	}
	if err = x.save(i, "revert_requested"); err != nil {
		return nil, err
	}
	res, err := r.pin.RevertRecycleBin(ctx, i.RecycleItemID)
	if err != nil {
		return nil, err
	}
	// 上游已确认还原后，即使读回失败也不再发送还原请求。
	verifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	f, err := r.pin.GetFileInfo(verifyCtx, i.FileID)
	if err == nil && (res.RecycleItemID != i.RecycleItemID || f.IsDir || f.FileID != i.FileID || f.Name != i.BeforeName || f.ParentCID != i.BeforeParentCID ||
		f.Size != i.BeforeSize || i.ChecksumAvailable && !strings.EqualFold(f.SHA1, i.BeforeSHA1)) {
		err = ErrManual
	}
	if err == nil {
		err = r.scope(f)
	}
	if err != nil {
		i.Status, i.ReasonCode = "needs_manual", "revert_unconfirmed"
		return nil, errors.Join(err, x.save(i, "revert_unconfirmed"))
	}
	i.Status, i.RevertedAt, i.ActualParentCID, i.ActualName = "reverted", s.timestamp(), f.ParentCID, f.Name
	if err = x.save(i, "item_reverted"); err != nil {
		return nil, err
	}
	s.publish(p, "item_reverted")
	return i, nil
}
