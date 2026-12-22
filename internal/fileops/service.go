package fileops

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"
)

type Service struct {
	cfg     ServiceConfig
	locks   sync.Map
	mu      sync.Mutex
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

func NewService(cfg ServiceConfig) *Service {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.PlanTTL <= 0 {
		cfg.PlanTTL = 30 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Service{cfg: cfg, ctx: ctx, stop: cancel}
}

func (s *Service) Enabled() bool { return s.cfg.Enabled }

// 单实例启动只恢复本地状态。等待用户主动重试，不自动重新发送上游请求。
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	var interrupted []Plan
	err := s.immediate(ctx, func(c *sql.Conn) error {
		var err error
		interrupted, err = collect(ctx, c, func(row scanner) (Plan, error) {
			var p Plan
			err := row.Scan(&p.ID, &p.AccountID, &p.Status, &p.TotalItems, &p.PlannedMkdirCount, &p.SucceededCount, &p.SkippedCount, &p.FailedCount, &p.NeedsManualCount, &p.RevertedCount)
			return p, err
		}, `UPDATE fileops_plans SET status='interrupted',updated_at=? WHERE status='running'
    RETURNING id,account_id,status,total_items,planned_mkdir_count,succeeded_count,skipped_count,failed_count,needs_manual_count,reverted_count`, s.timestamp())
		if err != nil {
			return err
		}
		for _, p := range interrupted {
			if err = s.audit(ctx, c, p.AccountID, p.ID, "plan_interrupted", ""); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.started = true
	for j := range interrupted {
		s.publish(&interrupted[j], "plan_updated")
		s.publish(&interrupted[j], "plan_failed")
	}
	return nil
}

func (s *Service) Stop(ctx context.Context) {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Service) lock(account string) func() {
	m, _ := s.locks.LoadOrStore(account, &sync.Mutex{})
	l := m.(*sync.Mutex)
	l.Lock()
	return l.Unlock
}

func (s *Service) access(ctx context.Context, a ActorAuth, p *Plan) (remote, error) {
	if !s.cfg.Enabled {
		return remote{}, ErrFileOpsDisabled
	}
	policy, err := s.GetPolicy(ctx, p.AccountID)
	if err != nil {
		return remote{}, err
	}
	router, err := s.cfg.Accounts.GetRouter(ctx, p.AccountID)
	if err != nil {
		return remote{}, err
	}
	pin, err := router.PinnedChannel(p.ChannelPlanned)
	if err != nil {
		return remote{}, err
	}
	return remote{pin, permission{a, policy, pin.Capabilities(), true}}, nil
}

func (s *Service) authorize(ctx context.Context, a ActorAuth, p *Plan) (remote, error) {
	if p.ActorKind != a.Kind || p.ActorID != a.ActorID {
		return remote{}, ErrInsufficientScope
	}
	r, err := s.access(ctx, a, p)
	if err != nil {
		return remote{}, err
	}
	if len(p.Items) > r.policy.MaxBatchItems {
		return remote{}, ErrorCode("batch_limit_exceeded")
	}
	for _, i := range p.Items {
		if err = r.allow(i.Action); err != nil {
			return remote{}, err
		}
	}
	if len(p.PlannedMkdirs) > 0 {
		err = r.allow("mkdir")
	}
	return r, err
}

func (s *Service) ExecutePlan(ctx context.Context, a ActorAuth, id string, req ExecuteRequest) (result *Plan, resultErr error) {
	defer func() { s.auditRejection(ctx, "execute", resultErr) }()
	return s.submit(ctx, a, id, req, false)
}

func (s *Service) RetryFailed(ctx context.Context, a ActorAuth, id string, req RetryRequest) (result *Plan, resultErr error) {
	defer func() { s.auditRejection(ctx, "retry", resultErr) }()
	return s.submit(ctx, a, id, ExecuteRequest{IdempotencyKey: req.IdempotencyKey}, true)
}

func checkConfirmation(p *Plan, req ExecuteRequest, retry bool) error {
	if p.HasRecycle != (p.RecycleCount > 0) || len(p.Items) != p.TotalItems || len(p.PlannedMkdirs) != p.PlannedMkdirCount || p.digest() != p.PlanDigest {
		return ErrDigest
	}
	if retry {
		if p.ConfirmedAt == "" {
			return ErrState
		}
		return nil
	}
	if p.Status == "previewed" {
		for _, i := range p.Items {
			if i.StepState != "pending" || i.Attempts != 0 || !slices.Contains([]string{"planned", "skipped", "needs_manual"}, i.Status) {
				return ErrDigest
			}
		}
	}
	if req.PlanDigest != p.PlanDigest {
		return ErrDigest
	}
	if p.HasRecycle && (!req.ConfirmRecycle || req.ExpectedRecycleCount != p.RecycleCount) {
		return ErrorCode("recycle_confirmation_required")
	}
	return nil
}

func (s *Service) submit(ctx context.Context, a ActorAuth, id string, req ExecuteRequest, retry bool) (*Plan, error) {
	if !s.cfg.Enabled {
		return nil, ErrFileOpsDisabled
	}
	if !validKey(req.IdempotencyKey) || !retry && req.IdempotencyKey == "" {
		return nil, ErrInvalid
	}
	p, err := s.GetPlan(ctx, id)
	if err != nil {
		return nil, err
	}
	if p.ActorKind != a.Kind || p.ActorID != a.ActorID {
		return nil, ErrInsufficientScope
	}
	if err = checkConfirmation(p, req, retry); err != nil {
		return nil, err
	}
	if _, err = s.authorize(ctx, a, p); err != nil {
		return nil, err
	}
	// 串行化生命周期与后台任务登记。网络操作一律在提交本地事务后执行。
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, ErrState
	}
	var claimed bool
	err = s.immediate(ctx, func(c *sql.Conn) error {
		current, err := loadPlan(ctx, c, id)
		if err != nil {
			return err
		}
		if current.PlanDigest != p.PlanDigest {
			return ErrDigest
		}
		p = current
		if err = checkConfirmation(p, req, retry); err != nil {
			return err
		}
		now := s.now()
		ts := now.Format(time.RFC3339Nano)
		key := keyHash(req.IdempotencyKey)
		event := "plan_confirmed"
		if retry {
			if p.Status == "running" {
				return nil
			}
			if !slices.Contains([]string{"failed", "completed_with_issues", "interrupted", "paused_risk", "completed"}, p.Status) {
				return ErrState
			}
			if p.Status != "interrupted" && p.Status != "paused_risk" && p.FailedCount == 0 {
				return nil
			}
			event = "plan_retried"
			if key != "" {
				// 固定审计 ID 使同一重试请求在重启后仍能去重，保留首次执行键。
				res, err := c.ExecContext(ctx, `INSERT INTO audit_events(id,account_id,run_id,category,event_type,summary,created_at)
     VALUES(?,?,?,'fileops','fileops.retry_requested','云端文件管理重试确认',?) ON CONFLICT(id) DO NOTHING`,
					digest([]string{"retry", id, key}), p.AccountID, id, ts)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n == 0 {
					return nil
				}
			}
			key = p.executeKey
		} else {
			var other string
			e := c.QueryRowContext(ctx, `SELECT id FROM fileops_plans WHERE account_id=? AND actor_kind=? AND actor_id=? AND execute_idempotency_key=?`, p.AccountID, a.Kind, a.ActorID, key).Scan(&other)
			if e == nil && other != id {
				return ErrConflict
			}
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
			if p.ConfirmedAt != "" {
				return nil
			}
			if p.Status == "expired" {
				return ErrExpired
			}
			if p.Status != "previewed" {
				return ErrState
			}
			until, err := time.Parse(time.RFC3339Nano, p.ExpiresAt)
			if err != nil || !now.Before(until) {
				p.Status = "expired"
				_, err = c.ExecContext(ctx, "UPDATE fileops_plans SET status='expired',updated_at=? WHERE id=?", ts, id)
				if err != nil {
					return err
				}
				return s.audit(ctx, c, p.AccountID, id, "plan_expired", "")
			}
		}
		res, err := c.ExecContext(ctx, `UPDATE fileops_plans SET status='running',channel_used=channel_planned,execute_idempotency_key=?,
   confirmed_at=COALESCE(confirmed_at,?),started_at=?,finished_at=NULL,error_message='',updated_at=? WHERE id=? AND status=? AND plan_digest=?`,
			key, ts, ts, ts, id, p.Status, p.PlanDigest)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrState
		}
		claimed = true
		if p.ConfirmedAt == "" {
			p.ConfirmedAt = ts
		}
		p.Status, p.ChannelUsed, p.StartedAt, p.UpdatedAt, p.FinishedAt, p.ErrorMessage = "running", p.ChannelPlanned, ts, ts, "", ""
		return s.audit(ctx, c, p.AccountID, id, event, "")
	})
	if err != nil {
		return nil, err
	}
	if p.Status == "expired" {
		return nil, ErrExpired
	}
	if claimed {
		s.publish(p, "plan_updated")
		account := p.AccountID
		a.BoundRootCIDs = slices.Clone(a.BoundRootCIDs)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.lock(account)()
			s.run(s.ctx, a, id)
		}()
	}
	return p, nil
}

// 取消只阻止后续步骤，已发出的请求仍要记下结果。
func (s *Service) CancelPlan(ctx context.Context, a ActorAuth, id string) (result *Plan, resultErr error) {
	defer func() { s.auditRejection(ctx, "cancel", resultErr) }()
	if !s.cfg.Enabled {
		return nil, ErrFileOpsDisabled
	}
	p, err := s.GetPlan(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err = s.authorize(ctx, a, p); err != nil {
		return nil, err
	}
	err = s.immediate(ctx, func(c *sql.Conn) error {
		ts := s.timestamp()
		res, e := c.ExecContext(ctx, `UPDATE fileops_plans SET status='cancelled',updated_at=?,finished_at=? WHERE id=? AND status IN ('previewed','running','paused_risk','interrupted')`, ts, ts, id)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrState
		}
		return s.audit(ctx, c, p.AccountID, id, "plan_cancelled", "")
	})
	if err != nil {
		return nil, err
	}
	p, err = s.GetPlan(ctx, id)
	if err == nil {
		s.publish(p, "plan_updated")
	}
	return p, err
}
