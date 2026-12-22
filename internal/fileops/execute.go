package fileops

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/CosmoGao/115deck/internal/provider"
)

// 间隔放在复核之前，避免用等待前的旧详情发起写入。
func (x *execution) wait(ctx context.Context) error {
	guard := x.svc.cfg.Accounts.RiskGuard()
	if guard == nil {
		return ErrState
	}
	return guard.WaitFileInterval(ctx, x.plan.AccountID, -1, -1)
}

// 每次临近写入复查取消与策略变化。策略变化后本轮不再使用旧授权。
func (x *execution) guard(ctx context.Context, action string) error {
	p := x.plan
	var status string
	if err := x.svc.cfg.DB.QueryRowContext(ctx, "SELECT status FROM fileops_plans WHERE id=?", p.ID).Scan(&status); err != nil {
		return err
	}
	if status != "running" {
		return ErrState
	}
	return x.refresh(ctx, action, p.TotalItems)
}

func (x *execution) refresh(ctx context.Context, action string, batchSize int) error {
	p, err := x.svc.GetPolicy(ctx, x.plan.AccountID)
	if err != nil {
		return err
	}
	g := permission{x.actor, p, x.pin.Capabilities(), x.svc.cfg.Enabled}
	if err = g.allow(action); err != nil {
		return err
	}
	if !slices.Equal(p.AllowedRootCIDs, x.policy.AllowedRootCIDs) || p.MaxBatchItems < batchSize {
		return ErrOutOfScope
	}
	return nil
}

func (x *execution) checkSource(ctx context.Context, i *Item) error {
	f, err := x.pin.GetFileInfo(ctx, i.FileID)
	if errors.Is(err, provider.ErrNotFound) {
		i.ErrorMessage = "file_id"
		return ErrSourceChanged
	}
	if err != nil {
		return err
	}
	return x.compareSource(f, i)
}

func (x *execution) compareSource(f *provider.FileInfo, i *Item) error {
	parent, name := i.BeforeParentCID, i.BeforeName
	if i.StepState != "pending" {
		parent, name = i.ActualParentCID, i.ActualName
	}
	var fields []string
	if f.FileID != i.FileID {
		fields = append(fields, "file_id")
	}
	if f.IsDir != i.IsDir {
		fields = append(fields, "is_dir")
	}
	if f.ParentCID != parent {
		fields = append(fields, "parent_cid")
	}
	if f.Name != name {
		fields = append(fields, "name")
	}
	if f.Size != i.BeforeSize {
		fields = append(fields, "size")
	}
	if i.ChecksumAvailable && (!f.ChecksumAvailable || !strings.EqualFold(f.SHA1, i.BeforeSHA1)) {
		fields = append(fields, "sha1")
	}
	if len(fields) > 0 {
		i.ErrorMessage = strings.Join(fields, ",")
		return ErrSourceChanged
	}
	return x.scope(f)
}

func (x *execution) resolve(ctx context.Context, i *Item) (string, error) {
	parent := i.TargetRootCID
	parts := strings.Split(i.TargetRelPath, "/")
	depth := len(parts) - 1
	if i.IsDir {
		depth++
	}
	for j, name := range parts[:depth] {
		key := i.TargetRootCID + "/" + strings.Join(parts[:j+1], "/")
		d := x.dirs[key]
		if d != nil && d.ParentCID != "" && d.ParentCID != parent {
			return "", ErrTargetChanged
		}
		cid, err := x.child(ctx, i, parent, name, d)
		if d != nil {
			if e := x.saveDir(d, err); e != nil {
				return "", e
			}
		}
		if err != nil {
			return "", err
		}
		if i.IsDir && j == depth-1 {
			i.ActualParentCID, i.ActualName = parent, name
		}
		parent = cid
	}
	if !i.IsDir && i.TargetParentCID != "" && i.TargetParentCID != parent {
		return "", ErrTargetChanged
	}
	return parent, nil
}

// 仅允许创建预览列出的目录。已存在或已创建的目录消失时不擅自重建。
func (x *execution) child(ctx context.Context, i *Item, parent, name string, d *PlanDir) (string, error) {
	if _, err := x.directory(ctx, parent); err != nil {
		return "", err
	}
	entries, err := x.list(ctx, parent)
	if err != nil {
		return "", err
	}
	e, err := named(entries, name)
	if err != nil {
		return "", err
	}
	var id string
	if e != nil {
		if !e.IsDir {
			return "", ErrTargetExists
		}
		id = e.FileID
		if d != nil && d.CreatedCID != "" && d.CreatedCID != id {
			return "", ErrTargetChanged
		}
	} else {
		if d == nil || d.CreatedCID != "" {
			return "", ErrTargetChanged
		}
		if err = x.wait(ctx); err != nil {
			return "", err
		}
		if !i.IsDir {
			if err = x.checkSource(ctx, i); err != nil {
				return "", err
			}
		}
		if _, err = x.directory(ctx, parent); err != nil {
			return "", err
		}
		// 等待间隔期间其他客户端可能刚好创建同名对象。
		entries, err = x.list(ctx, parent)
		if err != nil {
			return "", err
		}
		e, err = named(entries, name)
		if err != nil {
			return "", err
		}
		if e != nil {
			if !e.IsDir {
				return "", ErrTargetExists
			}
			id = e.FileID
		} else {
			if err = x.guard(ctx, i.Action); err != nil {
				return "", err
			}
			if err = x.refresh(ctx, "mkdir", x.plan.TotalItems); err != nil {
				return "", err
			}
			res, err := x.pin.Mkdir(ctx, parent, name)
			if err != nil {
				return "", err
			}
			if !validCID(res.CID) || res.CID == "0" {
				return "", ErrManual
			}
			id = res.CID
			d.CreatedCID, d.Status = id, "created"
		}
	}
	f, err := x.directory(ctx, id)
	if err != nil {
		return "", err
	}
	if f.Name != name || f.ParentCID != parent {
		return "", ErrTargetChanged
	}
	if d != nil {
		if d.Status != "created" {
			d.Status = "reused_existing"
		}
		d.CreatedCID, d.ReasonCode = id, ""
	}
	return id, nil
}

func (r remote) free(ctx context.Context, cid string, names ...string) error {
	if _, err := r.directory(ctx, cid); err != nil {
		return err
	}
	entries, err := r.list(ctx, cid)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if slices.Contains(names, e.Name) {
			return ErrTargetExists
		}
	}
	return nil
}

func (x *execution) execute(ctx context.Context, i *Item) error {
	if i.IsDir {
		_, err := x.resolve(ctx, i)
		return err
	}
	if i.Action == "recycle" {
		return x.recycle(ctx, i)
	}
	// 每个断点只能走向指定的下一步，已收到最终回执时只读回复核。
	for {
		if i.StepState == "verifying" {
			if err := x.checkSource(ctx, i); err != nil {
				if errors.Is(err, ErrSourceChanged) {
					return ErrManual
				}
				return err
			}
			return nil
		}
		if err := x.wait(ctx); err != nil {
			return err
		}
		if err := x.checkSource(ctx, i); err != nil {
			return err
		}
		dst, err := x.resolve(ctx, i)
		if err != nil {
			return err
		}
		var op string
		next := "verifying"
		switch i.StepState {
		case "pending":
			switch i.StepOrder {
			case "move", "rename":
				op = i.StepOrder
			case "move_then_rename":
				op, next = "move", "moved_pending_rename"
			case "rename_then_move":
				op, next = "rename", "renamed_pending_move"
			default:
				return ErrManual
			}
		case "moved_pending_rename":
			if i.ActualParentCID != dst || i.ActualName != i.BeforeName {
				return ErrTargetChanged
			}
			op = "rename"
		case "renamed_pending_move":
			if i.ActualParentCID != i.BeforeParentCID || i.ActualName != i.TargetName {
				return ErrManual
			}
			op = "move"
		default:
			return ErrManual
		}
		names := []string{i.TargetName}
		if next == "moved_pending_rename" {
			names = append(names, i.BeforeName)
		}
		if err = x.free(ctx, dst, names...); err != nil {
			return err
		}
		if next == "renamed_pending_move" {
			if err = x.free(ctx, i.BeforeParentCID, i.TargetName); err != nil {
				return err
			}
		}
		if err = x.checkSource(ctx, i); err != nil {
			return err
		}
		if err = x.guard(ctx, i.Action); err != nil {
			return err
		}
		parent, name := dst, i.TargetName
		if op == "move" {
			if next == "moved_pending_rename" {
				name = i.BeforeName
			}
			_, err = x.pin.Move(ctx, i.FileID, dst)
		} else {
			if next == "renamed_pending_move" {
				parent = i.BeforeParentCID
			}
			_, err = x.pin.Rename(ctx, i.FileID, i.TargetName)
		}
		if err != nil {
			after := *i
			after.StepState, after.ActualParentCID, after.ActualName = next, parent, name
			if err = x.reconcile(ctx, err, *i, after); err != nil {
				return err
			}
		}
		i.StepState, i.ActualParentCID, i.ActualName = next, parent, name
		if err = x.save(i, "step_completed"); err != nil {
			return err
		}
		if x.plan.Status != "running" && next != "verifying" {
			return ErrManual
		}
	}
}

// 回执丢失时只读回同一个文件。只在目标状态唯一吻合时推进断点。
// 风控、认证或明确的业务拒绝不能触发补查。
func (x *execution) reconcile(ctx context.Context, cause error, before, after Item) error {
	if isRisk(cause) || provider.IsAuthExpired(cause) || errors.Is(cause, provider.ErrNameConflict) || errors.Is(cause, provider.ErrInvalidName) || ctx.Err() != nil {
		return cause
	}
	f, err := x.pin.GetFileInfo(ctx, before.FileID)
	if err != nil {
		if isRisk(err) || provider.IsAuthExpired(err) {
			return err
		}
		return ErrManual
	}
	if x.compareSource(f, &before) == nil {
		return cause
	}
	if x.compareSource(f, &after) == nil {
		return nil
	}
	return ErrManual
}
