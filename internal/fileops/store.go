package fileops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
	"github.com/google/uuid"
)

func (s *Service) now() time.Time { return s.cfg.Clock().UTC() }

func (s *Service) timestamp() string { return s.now().Format(time.RFC3339Nano) }

// 仅编码本包的固定值类型，不接收用户提供的序列化器。
func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func digest(v any) string {
	sum := sha256.Sum256([]byte(encode(v)))
	return hex.EncodeToString(sum[:])
}

func keyHash(key string) string {
	if key == "" {
		return ""
	}
	return digest(key)
}

// 将输入指纹与能力快照一起保存，原始幂等键不落库。比对批次被清理后仍能核验。
type snapshot struct {
	provider.Capabilities
	InputHash string `json:"input_hash"`
}

func (p *Plan) digest() string {
	// 预览中已跳过或需人工处理的条目永远没有执行次数，不能在确认前变成可执行项。
	type confirmedItem struct {
		ItemSpec
		Excluded string
	}
	specs := make([]confirmedItem, len(p.Items))
	for i := range p.Items {
		item := p.Items[i]
		specs[i].ItemSpec = item.ItemSpec
		if item.Attempts == 0 && (item.Status == "skipped" || item.Status == "needs_manual") {
			specs[i].Excluded = item.Status + "/" + item.ReasonCode
		}
	}
	dirs := make([][4]string, len(p.PlannedMkdirs))
	for i, d := range p.PlannedMkdirs {
		dirs[i] = [4]string{d.RootCID, d.RelDir, d.ParentCID, d.DirName}
	}
	return digest(struct {
		ID, Account, Kind, Actor, Expires, Input string
		Channel                                  provider.ChannelType
		Capabilities                             provider.Capabilities
		HasRecycle                               bool
		RecycleCount                             int
		Items                                    []confirmedItem
		Dirs                                     [][4]string
		Preserved                                []PreservedSiblings
	}{p.ID, p.AccountID, p.ActorKind, p.ActorID, p.ExpiresAt, p.inputHash, p.ChannelPlanned, p.ChannelCapabilities, p.HasRecycle, p.RecycleCount, specs, dirs, p.PreservedSiblings})
}

func (s *Service) immediate(ctx context.Context, fn func(*sql.Conn) error) error {
	c, err := s.cfg.DB.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err = c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = c.ExecContext(context.Background(), "ROLLBACK")
		}
	}()
	if err = fn(c); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "COMMIT")
	committed = err == nil
	return err
}

func (s *Service) audit(ctx context.Context, c *sql.Conn, account, plan, event, summary string) error {
	_, err := c.ExecContext(ctx, `INSERT INTO audit_events(id,account_id,run_id,category,event_type,summary,created_at)
 VALUES(?,?,NULLIF(?,''),'fileops',?,?,?)`, uuid.NewString(), account, plan, "fileops."+event, redact.Text("云端文件管理 "+event+" "+summary), s.timestamp())
	return err
}

// 被拒请求只记录操作和固定原因码。未经核实的请求字段不能进入审计，
// 审计不可用也不能改变原拒绝结果。
func (s *Service) auditRejection(ctx context.Context, event string, err error) {
	if err == nil || s.cfg.DB == nil {
		return
	}
	_, _ = s.cfg.DB.ExecContext(ctx, `INSERT INTO audit_events(id,category,severity,event_type,summary,created_at)
 VALUES(?,'fileops','warning',?,?,?)`, uuid.NewString(), "fileops."+event+"_rejected", redact.Text("云端文件管理拒绝请求 "+string(Code(err))), s.timestamp())
}

func (s *Service) publish(p *Plan, event string) {
	if s.cfg.EventBus == nil {
		return
	}
	payload := map[string]any{"total_items": p.TotalItems, "planned_mkdir_count": p.PlannedMkdirCount, "succeeded_count": p.SucceededCount,
		"skipped_count": p.SkippedCount, "failed_count": p.FailedCount, "needs_manual_count": p.NeedsManualCount, "reverted_count": p.RevertedCount}
	if event == "plan_updated" {
		payload["plan_id"] = p.ID
		payload["status"] = p.Status
	}
	s.cfg.EventBus.Publish(events.Event{Type: "fileops." + event, Payload: payload})
}

func (s *Service) insertPlan(ctx context.Context, p *Plan) error {
	return s.immediate(ctx, func(c *sql.Conn) error {
		_, err := c.ExecContext(ctx, `INSERT INTO fileops_plans
 (id,account_id,compare_run_id,actor_kind,actor_id,plan_digest,preview_idempotency_key,channel_planned,has_recycle,
 total_items,planned_mkdir_count,skipped_count,needs_manual_count,preserved_siblings_json,channel_capabilities_json,expires_at,created_at,updated_at)
 VALUES(?,?,NULLIF(?,''),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			p.ID, p.AccountID, p.CompareRunID, p.ActorKind, p.ActorID, p.PlanDigest, p.previewKey, p.ChannelPlanned, p.HasRecycle, p.TotalItems, p.PlannedMkdirCount,
			p.SkippedCount, p.NeedsManualCount, encode(p.PreservedSiblings), encode(snapshot{p.ChannelCapabilities, p.inputHash}), p.ExpiresAt, p.CreatedAt, p.UpdatedAt)
		if err != nil {
			return err
		}
		for _, d := range p.PlannedMkdirs {
			_, err = c.ExecContext(ctx, `INSERT INTO fileops_plan_dirs(id,plan_id,seq,root_cid,rel_dir,parent_cid,dir_name,updated_at)
    VALUES(?,?,?,?,?,?,?,?)`, d.ID, p.ID, d.Seq, d.RootCID, d.RelDir, d.ParentCID, d.DirName, p.CreatedAt)
			if err != nil {
				return err
			}
		}
		for _, i := range p.Items {
			_, err = c.ExecContext(ctx, `INSERT INTO fileops_plan_items
 (id,plan_id,seq,compare_item_id,action,file_id,is_dir,before_parent_cid,before_path_display,before_name,before_size,before_sha1,
 checksum_available,target_root_cid,target_rel_path,target_parent_cid,target_name,step_order,status,reason_code,updated_at)
 VALUES(?,?,?,NULLIF(?,0),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				i.ID, p.ID, i.Seq, i.CompareItemID, i.Action, i.FileID, i.IsDir, i.BeforeParentCID, i.BeforePathDisplay, i.BeforeName, i.BeforeSize, i.BeforeSHA1,
				i.ChecksumAvailable, i.TargetRootCID, i.TargetRelPath, i.TargetParentCID, i.TargetName, i.StepOrder, i.Status, i.ReasonCode, p.CreatedAt)
			if err != nil {
				return err
			}
		}
		return s.audit(ctx, c, p.AccountID, p.ID, "plan_previewed", "")
	})
}

type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type scanner interface{ Scan(...any) error }

const planColumns = `id,account_id,COALESCE(compare_run_id,''),actor_kind,actor_id,plan_digest,preview_idempotency_key,execute_idempotency_key,
 channel_planned,channel_used,has_recycle,status,total_items,planned_mkdir_count,succeeded_count,skipped_count,failed_count,needs_manual_count,reverted_count,
 preserved_siblings_json,channel_capabilities_json,error_message,expires_at,COALESCE(confirmed_at,''),COALESCE(started_at,''),COALESCE(finished_at,''),created_at,updated_at,
 (SELECT COUNT(*) FROM fileops_plan_items WHERE plan_id=fileops_plans.id AND action='recycle')`

func scanPlan(row scanner) (Plan, error) {
	var p Plan
	var siblings, caps string
	err := row.Scan(&p.ID, &p.AccountID, &p.CompareRunID, &p.ActorKind, &p.ActorID, &p.PlanDigest, &p.previewKey, &p.executeKey, &p.ChannelPlanned, &p.ChannelUsed,
		&p.HasRecycle, &p.Status, &p.TotalItems, &p.PlannedMkdirCount, &p.SucceededCount, &p.SkippedCount, &p.FailedCount, &p.NeedsManualCount, &p.RevertedCount,
		&siblings, &caps, &p.ErrorMessage, &p.ExpiresAt, &p.ConfirmedAt, &p.StartedAt, &p.FinishedAt, &p.CreatedAt, &p.UpdatedAt, &p.RecycleCount)
	if err != nil {
		return Plan{}, err
	}
	var snap snapshot
	if json.Unmarshal([]byte(caps), &snap) != nil || json.Unmarshal([]byte(siblings), &p.PreservedSiblings) != nil {
		return Plan{}, ErrDigest
	}
	p.ChannelCapabilities, p.inputHash = snap.Capabilities, snap.InputHash
	return p, nil
}

const itemColumns = `id,seq,COALESCE(compare_item_id,0),action,file_id,is_dir,before_parent_cid,before_path_display,before_name,before_size,
 before_sha1,checksum_available,target_root_cid,target_rel_path,target_parent_cid,target_name,step_order,step_state,actual_parent_cid,actual_name,
 recycle_item_id,recovery_hint,COALESCE(reverted_at,''),status,reason_code,error_message,attempts,channel_used,COALESCE(executed_at,'')`

func scanItem(row scanner) (Item, error) {
	var i Item
	var hint string
	err := row.Scan(&i.ID, &i.Seq, &i.CompareItemID, &i.Action, &i.FileID, &i.IsDir, &i.BeforeParentCID, &i.BeforePathDisplay, &i.BeforeName,
		&i.BeforeSize, &i.BeforeSHA1, &i.ChecksumAvailable, &i.TargetRootCID, &i.TargetRelPath, &i.TargetParentCID, &i.TargetName, &i.StepOrder, &i.StepState,
		&i.ActualParentCID, &i.ActualName, &i.RecycleItemID, &hint, &i.RevertedAt, &i.Status, &i.ReasonCode, &i.ErrorMessage, &i.Attempts, &i.ChannelUsed, &i.ExecutedAt)
	if err == nil && hint != "" {
		var rec recoveryRecord
		if json.Unmarshal([]byte(hint), &rec) != nil {
			return Item{}, ErrReceiptCheckpoint
		}
		i.RecoveryHint, i.checkpoint = &rec.RecoveryHint, rec.Checkpoint
	}
	return i, err
}

func collect[T any](ctx context.Context, q reader, scan func(scanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func loadPlan(ctx context.Context, q reader, id string) (*Plan, error) {
	p, err := scanPlan(q.QueryRowContext(ctx, "SELECT "+planColumns+" FROM fileops_plans WHERE id=?", id))
	if err != nil {
		return nil, err
	}
	p.PlannedMkdirs, err = collect(ctx, q, func(row scanner) (PlanDir, error) {
		var d PlanDir
		err := row.Scan(&d.ID, &d.Seq, &d.RootCID, &d.RelDir, &d.ParentCID, &d.DirName, &d.CreatedCID, &d.Status, &d.ReasonCode)
		return d, err
	}, `SELECT id,seq,root_cid,rel_dir,parent_cid,dir_name,created_cid,status,reason_code FROM fileops_plan_dirs WHERE plan_id=? ORDER BY seq`, id)
	if err != nil {
		return nil, err
	}
	p.Items, err = collect(ctx, q, scanItem, "SELECT "+itemColumns+" FROM fileops_plan_items WHERE plan_id=? ORDER BY seq", id)
	return &p, err
}

func (s *Service) GetPlan(ctx context.Context, id string) (*Plan, error) {
	tx, err := s.cfg.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	return loadPlan(ctx, tx, id)
}

func page[T any](f ListFilter) Page[T] {
	if f.PageSize <= 0 {
		f.PageSize = 50
	}
	return Page[T]{Page: max(1, f.Page), PageSize: min(200, f.PageSize)}
}

func (s *Service) ListPlans(ctx context.Context, f ListFilter) (Page[Plan], error) {
	out := page[Plan](f)
	const where = ` FROM fileops_plans WHERE (?='' OR account_id=?) AND (?='' OR status=?)`
	err := s.cfg.DB.QueryRowContext(ctx, "SELECT COUNT(*)"+where, f.AccountID, f.AccountID, f.Status, f.Status).Scan(&out.Total)
	if err != nil {
		return out, err
	}
	out.Items, err = collect(ctx, s.cfg.DB, scanPlan, "SELECT "+planColumns+where+" ORDER BY created_at DESC,id LIMIT ? OFFSET ?", f.AccountID, f.AccountID, f.Status, f.Status, out.PageSize, (out.Page-1)*out.PageSize)
	return out, err
}

func (s *Service) ListItems(ctx context.Context, id string, f ListFilter) (Page[Item], error) {
	out := page[Item](f)
	const where = ` FROM fileops_plan_items WHERE plan_id=? AND (?='' OR status=?)`
	err := s.cfg.DB.QueryRowContext(ctx, "SELECT (SELECT COUNT(*)"+where+") FROM fileops_plans WHERE id=?", id, f.Status, f.Status, id).Scan(&out.Total)
	if err != nil {
		return out, err
	}
	out.Items, err = collect(ctx, s.cfg.DB, scanItem, "SELECT "+itemColumns+where+" ORDER BY seq LIMIT ? OFFSET ?", id, f.Status, f.Status, out.PageSize, (out.Page-1)*out.PageSize)
	return out, err
}

func (s *Service) previousPreview(ctx context.Context, p *Plan) (*Plan, error) {
	if p.previewKey == "" {
		return nil, nil
	}
	var id string
	err := s.cfg.DB.QueryRowContext(ctx, `SELECT id FROM fileops_plans WHERE account_id=? AND actor_kind=? AND actor_id=? AND preview_idempotency_key=?`,
		p.AccountID, p.ActorKind, p.ActorID, p.previewKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	old, err := s.GetPlan(ctx, id)
	if err != nil {
		return nil, err
	}
	if old.inputHash != p.inputHash {
		return nil, ErrConflict
	}
	return old, nil
}
