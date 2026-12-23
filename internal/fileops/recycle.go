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
	return validCID(e.ID) && e.ID != "0" && (e.SourceFileID == "" || e.SourceFileID == i.FileID) &&
		e.CID == i.BeforeParentCID && e.Name == i.BeforeName && e.Size == i.BeforeSize &&
		(!i.ChecksumAvailable || strings.EqualFold(i.BeforeSHA1, e.SHA1)) && !e.DeletedAt.IsZero()
}

// 回收站不保证按时间排序。完整分页取得 ID 集合，防止同秒的旧候选藏在后续页。
// 只保留当前文件的候选明细。翻页时列表漂移、出现重复 ID 或页码异常均不可用于绑定。
type binSnapshot struct {
	ids        map[string]bool
	candidates []provider.RecycleBinEntry
	firstID    string
}

func (b binSnapshot) idsDigest() string {
	ids := make([]string, 0, len(b.ids))
	for id := range b.ids {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return digest(ids)
}

func (r remote) snapshotBin(ctx context.Context, i *Item) (binSnapshot, error) {
	b := binSnapshot{ids: make(map[string]bool)}
	var total int64
	for {
		offset := int64(len(b.ids))
		page, err := r.bin(ctx, offset, provider.MaxListDirLimit)
		if err != nil {
			return binSnapshot{}, err
		}
		if offset == 0 {
			total = page.Total
		}
		end := offset + int64(len(page.Entries))
		if page.Total != total || end > total || page.HasMore != (end < total) {
			return binSnapshot{}, ErrManual
		}
		for _, e := range page.Entries {
			if !validCID(e.ID) || e.ID == "0" || b.ids[e.ID] {
				return binSnapshot{}, ErrManual
			}
			if b.firstID == "" {
				b.firstID = e.ID
			}
			b.ids[e.ID] = true
			if matchesEntry(i, e) {
				b.candidates = append(b.candidates, e)
			}
		}
		if !page.HasMore {
			return b, nil
		}
	}
}

// 仅在确定本次移入未执行时调用。随明细状态一起落盘，用户重试时重新走全部写前检查。
func (i *Item) resetRecycleRequest() {
	i.StepState, i.checkpoint, i.RecoveryHint = "pending", nil, nil
}

func (x *execution) recycle(ctx context.Context, i *Item) error {
	switch i.StepState {
	case "recycle_requested", "recycled_pending_verification":
		// 重启、响应丢失或入站核验中断后，只允许读回核验。
		return x.verifyReceipt(ctx, i)
	case "pending":
		if i.checkpoint != nil || i.RecoveryHint != nil || i.RecycleItemID != "" {
			return ErrReceiptCheckpoint
		}
	default:
		return ErrManual
	}
	if err := x.wait(ctx); err != nil {
		return err
	}
	before, err := x.snapshotBin(ctx, i)
	if errors.Is(err, ErrManual) {
		return ErrRecoverability
	}
	if err != nil {
		return err
	}
	// 长列表读完后再核实文件和原父目录，复用还原时的目录授权检查。
	if err = x.checkSource(ctx, i); err != nil {
		return err
	}
	if _, err = x.directory(ctx, i.BeforeParentCID); err != nil {
		return err
	}
	probe, err := x.bin(ctx, 0, 1)
	if err != nil {
		return err
	}
	if probe.Total != int64(len(before.ids)) || len(probe.Entries) != min(1, len(before.ids)) ||
		len(probe.Entries) > 0 && probe.Entries[0].ID != before.firstID {
		return ErrRecoverability
	}
	// 先提交断点再发请求。即使进程在收到响应之前退出，也不能根据源文件消失判断跳过。
	cp := &recycleCheckpoint{IDsDigest: before.idsDigest(), PreviousMatches: map[string]bool{}}
	for _, e := range before.candidates {
		cp.PreviousMatches[e.ID] = true
	}
	i.StepState, i.checkpoint = "recycle_requested", cp
	i.RecoveryHint = &RecoveryHint{ParentCID: i.BeforeParentCID, DeletedAt: x.svc.now(),
		Instructions: "保留期以 115 官方回收站为准，请在到期前通过官方客户端核对原目录、名称和时间后还原。"}
	if err = x.save(i, "recycle_requested"); err != nil {
		return err
	}
	// 提交断点期间也可能收到取消或策略变更，发请求前最后复查。
	if err = x.guard(ctx, "recycle"); err != nil {
		i.resetRecycleRequest()
		return err
	}
	res, err := x.pin.Recycle(ctx, i.FileID, i.BeforeParentCID)
	if err == nil && (res.FileID != i.FileID || res.ParentCID != i.BeforeParentCID) {
		err = provider.ErrInvalidFileResponse
	}
	if err != nil {
		// 只判断移入请求本身的拦截或明确拒绝。读回遇到相同错误仍须保留断点。
		if isRisk(err) || provider.IsAuthExpired(err) || errors.Is(err, provider.ErrChannelNotConfigured) || provider.IsUnsupportedCapability(err) {
			i.resetRecycleRequest()
			return err
		}
		// 警告或矛盾回执必须随断点落盘。即使执行器此时退出，也不能在重启后按丢包处理。
		var api *provider.APIError
		errors.As(err, &api)
		switch {
		case errors.Is(err, provider.ErrRecycleWarning):
			i.RecoveryHint.WriteReasonCode = "recycle_warning"
		case errors.Is(err, provider.ErrInvalidFileResponse), api != nil && api.HTTPStatus > 0 && api.HTTPStatus < 500:
			i.RecoveryHint.WriteReasonCode = ErrWriteInvalid
		case api != nil && api.HTTPStatus >= 500:
			i.RecoveryHint.WriteReasonCode = "recycle_write_server_error"
		default:
			i.RecoveryHint.WriteReasonCode = "recycle_write_transport"
		}
		if reason := i.RecoveryHint.WriteReasonCode; reason == ErrWriteInvalid || reason == "recycle_warning" {
			if err = x.save(i, "recycle_write_rejected"); err != nil {
				return err
			}
			return reason
		}
		if err = x.save(i, "recycle_write_uncertain"); err != nil {
			return err
		}
		return x.verifyReceipt(ctx, i)
	}
	i.StepState = "recycled_pending_verification"
	cp.Receipt = res.RecycleItemID
	if err = x.save(i, "recycle_submitted"); err != nil {
		return err
	}
	return x.verifyReceipt(ctx, i)
}

func (x *execution) verifyReceipt(ctx context.Context, i *Item) error {
	match, err := x.findReceipt(ctx, i)
	if err != nil {
		return err
	}
	x.bindReceipt(i, match)
	return nil
}

func (x *execution) bindReceipt(i *Item, match *provider.RecycleBinEntry) {
	i.RecycleItemID = match.ID
	i.checkpoint = nil
	i.RecoveryHint.DeletedAt = match.DeletedAt
	i.RecoveryHint.RevertEndpoint = "/api/v1/modules/fileops/plans/" + x.plan.ID + "/items/" + i.ID + "/revert"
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
	if err = x.refresh(ctx, "recycle", 1); err != nil {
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
