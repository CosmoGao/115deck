// Package fileops 只执行用户明确选中并确认的云端文件操作。
package fileops

import (
	"context"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/risk"
)

type AccountRuntime interface {
	GetRouter(context.Context, string) (*provider.Router, error)
	InspectRemoteFile(context.Context, string, string) (*provider.FileInfo, error)
	RiskGuard() *risk.Guard
}

type ServiceConfig struct {
	DB       *db.DB
	Accounts AccountRuntime
	EventBus events.Bus
	Enabled  bool
	Clock    func() time.Time
	PlanTTL  time.Duration
}

// ActorAuth 只能由受信任的鉴权层构造，不从请求体读取。
type ActorAuth struct {
	Kind, ActorID                    string
	IsAdmin, CanOrganize, CanRecycle bool
	BoundAccountID                   string
	BoundRootCIDs                    []string
}

type Policy struct {
	AccountID       string   `json:"account_id"`
	Enabled         bool     `json:"enabled"`
	AllowedRootCIDs []string `json:"allowed_root_cids"`
	AllowedActions  []string `json:"allowed_actions"`
	AllowRecycle    bool     `json:"allow_recycle"`
	MaxBatchItems   int      `json:"max_batch_items"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

type UpdatePolicyRequest struct {
	Policy
	ConfirmRootCIDZero bool `json:"confirm_root_cid_zero"`
}

type Inspection struct {
	provider.FileInfo
	AllowedOperations  []string          `json:"allowed_operations"`
	UnavailableReasons map[string]string `json:"unavailable_reasons"`
}

type ItemInput struct {
	Action          string `json:"action"`
	FileID          string `json:"file_id"`
	TargetRootCID   string `json:"target_root_cid"`
	TargetRelPath   string `json:"target_rel_path"`
	TargetParentCID string `json:"target_parent_cid"`
	TargetName      string `json:"target_name"`
}

type CreatePlanRequest struct {
	AccountID             string      `json:"account_id"`
	Items                 []ItemInput `json:"items"`
	CompareRunID          string      `json:"compare_run_id"`
	CompareItemIDs        []int64     `json:"compare_item_ids"`
	TargetRootCID         string      `json:"target_root_cid"`
	Action                string      `json:"action"`
	PreviewIdempotencyKey string      `json:"preview_idempotency_key"`
}

type ExecuteRequest struct {
	PlanDigest           string `json:"plan_digest"`
	IdempotencyKey       string `json:"idempotency_key"`
	ConfirmRecycle       bool   `json:"confirm_recycle"`
	ExpectedRecycleCount int    `json:"expected_recycle_count"`
}

type RetryRequest struct {
	IdempotencyKey string `json:"idempotency_key"`
}

type PreservedSiblings struct {
	ParentCID string   `json:"parent_cid"`
	Count     int      `json:"count"`
	Names     []string `json:"names"`
}

type PlanDir struct {
	ID         string `json:"id"`
	Seq        int    `json:"seq"`
	RootCID    string `json:"root_cid"`
	RelDir     string `json:"rel_dir"`
	ParentCID  string `json:"parent_cid"`
	DirName    string `json:"dir_name"`
	CreatedCID string `json:"created_cid"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code"`
}

// ItemSpec 是确认所绑定的前像和目标。实际位置单独保存，重试不改写原计划。
type ItemSpec struct {
	ItemInput
	ID                string `json:"item_id"`
	Seq               int    `json:"seq"`
	CompareItemID     int64  `json:"compare_item_id,omitempty"`
	IsDir             bool   `json:"is_dir"`
	BeforeParentCID   string `json:"before_parent_cid"`
	BeforePathDisplay string `json:"before_path_display"`
	BeforeName        string `json:"before_name"`
	BeforeSize        int64  `json:"before_size"`
	BeforeSHA1        string `json:"before_sha1"`
	ChecksumAvailable bool   `json:"checksum_available"`
	StepOrder         string `json:"step_order"`
}

type RecoveryHint struct {
	ParentCID       string    `json:"parent_cid"`
	DeletedAt       time.Time `json:"deleted_at"`
	Instructions    string    `json:"instructions"`
	RevertEndpoint  string    `json:"revert_endpoint,omitempty"`
	WriteReasonCode ErrorCode `json:"write_reason_code,omitempty"`
}

// 只持久化核对所需的标识与摘要，不在计划响应中暴露回收站历史。
type recycleCheckpoint struct {
	IDsDigest       string          `json:"ids_digest"`
	PreviousMatches map[string]bool `json:"previous_matches,omitempty"`
	Receipt         string          `json:"receipt,omitempty"`
}

type recoveryRecord struct {
	RecoveryHint
	Checkpoint *recycleCheckpoint `json:"checkpoint,omitempty"`
}

type Item struct {
	ItemSpec
	checkpoint      *recycleCheckpoint
	StepState       string               `json:"step_state"`
	ActualParentCID string               `json:"actual_parent_cid"`
	ActualName      string               `json:"actual_name"`
	RecycleItemID   string               `json:"recycle_item_id,omitempty"`
	RecoveryHint    *RecoveryHint        `json:"recovery_hint,omitempty"`
	RevertedAt      string               `json:"reverted_at,omitempty"`
	Status          string               `json:"status"`
	ReasonCode      string               `json:"reason_code"`
	ErrorMessage    string               `json:"error_message"`
	Attempts        int                  `json:"attempts"`
	ChannelUsed     provider.ChannelType `json:"channel_used"`
	ExecutedAt      string               `json:"executed_at,omitempty"`
}

type Counts struct {
	TotalItems        int `json:"total_items"`
	PlannedMkdirCount int `json:"planned_mkdir_count"`
	SucceededCount    int `json:"succeeded_count"`
	SkippedCount      int `json:"skipped_count"`
	FailedCount       int `json:"failed_count"`
	NeedsManualCount  int `json:"needs_manual_count"`
	RevertedCount     int `json:"reverted_count"`
}

type Plan struct {
	ID                  string                `json:"plan_id"`
	AccountID           string                `json:"account_id"`
	CompareRunID        string                `json:"compare_run_id,omitempty"`
	ActorKind           string                `json:"-"`
	ActorID             string                `json:"-"`
	PlanDigest          string                `json:"plan_digest"`
	ChannelPlanned      provider.ChannelType  `json:"channel_planned"`
	ChannelUsed         provider.ChannelType  `json:"channel_used"`
	ChannelCapabilities provider.Capabilities `json:"channel_capabilities"`
	HasRecycle          bool                  `json:"has_recycle"`
	RecycleCount        int                   `json:"recycle_count"`
	Status              string                `json:"status"`
	Counts
	PreservedSiblings                 []PreservedSiblings `json:"preserved_siblings"`
	PlannedMkdirs                     []PlanDir           `json:"planned_mkdirs"`
	Items                             []Item              `json:"items,omitempty"`
	ErrorMessage                      string              `json:"error_message"`
	ExpiresAt                         string              `json:"expires_at"`
	ConfirmedAt                       string              `json:"confirmed_at,omitempty"`
	StartedAt                         string              `json:"started_at,omitempty"`
	FinishedAt                        string              `json:"finished_at,omitempty"`
	CreatedAt                         string              `json:"created_at"`
	UpdatedAt                         string              `json:"updated_at"`
	inputHash, previewKey, executeKey string
}

type ListFilter struct {
	AccountID, Status string
	Page, PageSize    int
}

type Page[T any] struct {
	Items    []T `json:"items"`
	Total    int `json:"total"`
	Page     int `json:"page"`
	PageSize int `json:"page_size"`
}
