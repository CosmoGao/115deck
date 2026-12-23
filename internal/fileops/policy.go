package fileops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

// 对外仅暴露固定错误码，不转发上游错误原文。
type ErrorCode string

func (c ErrorCode) Error() string { return string(c) }

const (
	ErrFileOpsDisabled   ErrorCode = "fileops_disabled"
	ErrPolicyDisabled    ErrorCode = "policy_disabled"
	ErrInsufficientScope ErrorCode = "insufficient_scope"
	ErrAdminRequired     ErrorCode = "admin_session_required"
	ErrOutOfScope        ErrorCode = "out_of_authorized_scope"
	ErrAncestors         ErrorCode = "ancestor_verification_unavailable"
	ErrUnsupported       ErrorCode = "channel_capability_unsupported"
	ErrRecycleDenied     ErrorCode = "recycle_not_authorized"
	ErrRecoverability    ErrorCode = "recycle_recoverability_unconfirmed"
	ErrPasswordLocked    ErrorCode = "recycle_bin_password_locked"
	ErrInvalid           ErrorCode = "invalid_input"
	ErrNotFound          ErrorCode = "not_found"
	ErrConflict          ErrorCode = "idempotency_conflict"
	ErrDigest            ErrorCode = "plan_digest_mismatch"
	ErrExpired           ErrorCode = "plan_expired"
	ErrState             ErrorCode = "invalid_plan_state"
	ErrTargetExists      ErrorCode = "target_name_exists"
	ErrSourceChanged     ErrorCode = "source_changed"
	ErrTargetChanged     ErrorCode = "target_changed"
	ErrManual            ErrorCode = "result_unconfirmed"
)

func isRisk(err error) bool {
	return provider.IsRiskTrigger(err) || errors.Is(err, risk.ErrCircuitOpen)
}

func Code(err error) ErrorCode {
	var c ErrorCode
	switch {
	case errors.As(err, &c):
		return c
	case isRisk(err):
		return "risk_circuit_open"
	case provider.IsAuthExpired(err):
		return "upstream_auth_expired"
	case errors.Is(err, provider.ErrUnsupportedCapability):
		return ErrUnsupported
	case errors.Is(err, provider.ErrChannelNotConfigured):
		return "channel_not_configured"
	case errors.Is(err, provider.ErrNameConflict):
		return ErrTargetExists
	case errors.Is(err, provider.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case errors.Is(err, provider.ErrInvalidName):
		return "invalid_name"
	case errors.Is(err, provider.ErrRecycleWarning):
		return "recycle_warning"
	case errors.Is(err, provider.ErrInvalidFileResponse):
		return "invalid_file_response"
	default:
		return "operation_failed"
	}
}

var operations = []string{"mkdir", "rename", "move", "move_and_rename", "recycle"}

func validCID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && strconv.FormatUint(n, 10) == id
}

func validRoots(ids []string) bool {
	for _, id := range ids {
		if !validCID(id) {
			return false
		}
	}
	return len(ids) > 0
}

func validPolicy(p Policy) bool {
	if p.AccountID == "" || p.MaxBatchItems < 1 || p.MaxBatchItems > 2000 || (p.Enabled || len(p.AllowedRootCIDs) > 0) && !validRoots(p.AllowedRootCIDs) {
		return false
	}
	for _, a := range p.AllowedActions {
		if a == "recycle" || !slices.Contains(operations, a) {
			return false
		}
	}
	return true
}

func (s *Service) GetPolicy(ctx context.Context, account string) (Policy, error) {
	return loadPolicy(ctx, s.cfg.DB, account)
}

func loadPolicy(ctx context.Context, q reader, account string) (Policy, error) {
	p := Policy{AccountID: account, AllowedActions: []string{}, AllowedRootCIDs: []string{}, MaxBatchItems: 200}
	var roots, actions string
	err := q.QueryRowContext(ctx, `SELECT COALESCE(p.enabled,0),COALESCE(p.allowed_root_cids_json,'[]'),COALESCE(p.allowed_actions_json,'[]'),
 COALESCE(p.allow_recycle,0),COALESCE(p.max_batch_items,200),COALESCE(p.updated_at,'')
 FROM accounts a LEFT JOIN cloud_fileops_policies p ON a.id=p.account_id WHERE a.id=?`, account).
		Scan(&p.Enabled, &roots, &actions, &p.AllowRecycle, &p.MaxBatchItems, &p.UpdatedAt)
	if err != nil {
		return Policy{}, err
	}
	if json.Unmarshal([]byte(roots), &p.AllowedRootCIDs) != nil || json.Unmarshal([]byte(actions), &p.AllowedActions) != nil || !validPolicy(p) || p.AllowedActions == nil || p.AllowedRootCIDs == nil {
		return Policy{}, ErrPolicyDisabled
	}
	return p, nil
}

func (s *Service) UpdatePolicy(ctx context.Context, actor ActorAuth, account string, req UpdatePolicyRequest) (result Policy, resultErr error) {
	defer func() { s.auditRejection(ctx, "policy", resultErr) }()
	if !actor.IsAdmin {
		return Policy{}, ErrAdminRequired
	}
	p := req.Policy
	if p.AccountID != "" && p.AccountID != account {
		return Policy{}, ErrInvalid
	}
	p.AccountID = account
	if p.MaxBatchItems == 0 {
		p.MaxBatchItems = 200
	}
	if p.AllowedActions == nil {
		p.AllowedActions = []string{}
	}
	if p.AllowedRootCIDs == nil {
		p.AllowedRootCIDs = []string{}
	}
	if !validPolicy(p) {
		return Policy{}, ErrInvalid
	}
	if slices.Contains(p.AllowedRootCIDs, "0") && !req.ConfirmRootCIDZero {
		return Policy{}, ErrorCode("root_confirmation_required")
	}
	p.UpdatedAt = s.timestamp()
	err := s.immediate(ctx, func(c *sql.Conn) error {
		var exists int
		if err := c.QueryRowContext(ctx, "SELECT 1 FROM accounts WHERE id=?", account).Scan(&exists); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO cloud_fileops_policies(account_id,enabled,allowed_root_cids_json,allowed_actions_json,allow_recycle,max_batch_items,updated_at)
  VALUES(?,?,?,?,?,?,?) ON CONFLICT(account_id) DO UPDATE SET enabled=excluded.enabled,allowed_root_cids_json=excluded.allowed_root_cids_json,
  allowed_actions_json=excluded.allowed_actions_json,allow_recycle=excluded.allow_recycle,max_batch_items=excluded.max_batch_items,updated_at=excluded.updated_at`,
			account, p.Enabled, encode(p.AllowedRootCIDs), encode(p.AllowedActions), p.AllowRecycle, p.MaxBatchItems, p.UpdatedAt); err != nil {
			return err
		}
		return s.audit(ctx, c, account, "", "policy_updated", "")
	})
	return p, err
}

type permission struct {
	actor   ActorAuth
	policy  Policy
	caps    provider.Capabilities
	enabled bool
}

func (g permission) allow(action string) error {
	a, p, c := g.actor, g.policy, g.caps
	if !g.enabled {
		return ErrFileOpsDisabled
	}
	if !a.IsAdmin {
		if strings.TrimSpace(a.ActorID) == "" || a.Kind == "" || !validRoots(a.BoundRootCIDs) || (action == "recycle" && !a.CanRecycle) || (action != "recycle" && !a.CanOrganize) {
			return ErrInsufficientScope
		}
		if a.BoundAccountID != p.AccountID {
			return ErrOutOfScope
		}
	}
	if !p.Enabled {
		return ErrPolicyDisabled
	}
	if action == "recycle" {
		if !p.AllowRecycle {
			return ErrRecycleDenied
		}
	} else if !slices.Contains(p.AllowedActions, action) {
		return ErrorCode("action_not_allowed")
	}
	if !c.FileInfo || !c.ListDir {
		return ErrUnsupported
	}
	switch action {
	case "mkdir":
		if !c.Mkdir {
			return ErrUnsupported
		}
	case "rename":
		if !c.Rename {
			return ErrUnsupported
		}
	case "move":
		if !c.Move {
			return ErrUnsupported
		}
	case "move_and_rename":
		if !c.Move || !c.Rename {
			return ErrUnsupported
		}
	case "recycle":
		if !c.Recycle || !c.RecycleList || !c.RecycleRevert {
			return ErrUnsupported
		}
	default:
		return ErrInvalid
	}
	return nil
}

// 分别命中两组授权根，允许策略根与密钥根嵌套。文件本身不能充当授权目录。
func (g permission) scope(f *provider.FileInfo) error {
	chain := f.Ancestors
	if len(chain) == 0 || chain[0].CID != "0" || chain[len(chain)-1].CID != f.ParentCID {
		return ErrAncestors
	}
	seen := map[string]bool{}
	for _, node := range chain {
		if !validCID(node.CID) || seen[node.CID] || node.CID == f.FileID {
			return ErrAncestors
		}
		seen[node.CID] = true
	}
	if f.IsDir {
		seen[f.FileID] = true
	}
	matches := func(roots []string) bool {
		return slices.ContainsFunc(roots, func(id string) bool { return seen[id] })
	}
	if !matches(g.policy.AllowedRootCIDs) || !g.actor.IsAdmin && !matches(g.actor.BoundRootCIDs) {
		return ErrOutOfScope
	}
	return nil
}

func (s *Service) InspectFile(ctx context.Context, a ActorAuth, account, id string) (*Inspection, error) {
	if !validCID(id) {
		return nil, ErrInvalid
	}
	p, err := s.GetPolicy(ctx, account)
	if err != nil {
		return nil, err
	}
	f, err := s.cfg.Accounts.InspectRemoteFile(ctx, account, id)
	if err != nil {
		return nil, err
	}
	if f == nil || f.FileID != id {
		return nil, provider.ErrInvalidFileResponse
	}
	r, err := s.cfg.Accounts.GetRouter(ctx, account)
	if err != nil {
		return nil, err
	}
	g := permission{actor: a, policy: p, enabled: s.cfg.Enabled}
	if pin, e := r.PinnedChannel(f.ChannelUsed); e == nil {
		g.caps = pin.Capabilities()
	}
	out := &Inspection{FileInfo: *f, AllowedOperations: []string{}, UnavailableReasons: map[string]string{}}
	for _, op := range operations {
		err := g.allow(op)
		if err == nil {
			err = g.scope(f)
		}
		// 根自身没有可复核的祖先链，无法保证根下文件移入后的受控还原。
		if err == nil && op == "recycle" && f.ParentCID == "0" && !f.IsDir {
			err = ErrAncestors
		}
		if err == nil && f.IsDir != (op == "mkdir") {
			err = ErrorCode("incompatible_file_type")
		}
		if err != nil {
			out.UnavailableReasons[op] = string(Code(err))
		} else {
			out.AllowedOperations = append(out.AllowedOperations, op)
		}
	}
	return out, nil
}
