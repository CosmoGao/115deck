package provider

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ChannelType 表示 115 协议通道类型。
type ChannelType string

const (
	ChannelOpenAPI ChannelType = "openapi"
	ChannelCookie  ChannelType = "cookie"

	// MaxListDirLimit 为 115 OpenAPI 与 Cookie 通道单页列目录允许的最大条数上限。
	MaxListDirLimit int64 = 1150
)

// RoutingMode 表示双模通道路由策略（与数据库 accounts.routing_mode 约束一致）。
type RoutingMode string

const (
	RoutingOpenAPIOnly      RoutingMode = "openapi_only"
	RoutingCookieOnly       RoutingMode = "cookie_only"
	RoutingOpenAPIPreferred RoutingMode = "openapi_preferred"
)

// Valid 校验路由模式是否为合法枚举值。
func (m RoutingMode) Valid() bool {
	switch m {
	case RoutingOpenAPIOnly, RoutingCookieOnly, RoutingOpenAPIPreferred:
		return true
	default:
		return false
	}
}

// AccountStatus 表示账号连接状态机枚举（与数据库 accounts.status 约束一致）。
type AccountStatus string

const (
	StatusUnconfigured   AccountStatus = "unconfigured"
	StatusActiveOpenAPI  AccountStatus = "active_openapi"
	StatusActiveCookie   AccountStatus = "active_cookie"
	StatusDegradedCookie AccountStatus = "degraded_cookie"
	StatusAuthExpired    AccountStatus = "auth_expired"
	StatusRiskPaused     AccountStatus = "risk_paused"
)

// Capabilities 声明单个协议通道或当前活跃路由的原子能力集。
type Capabilities struct {
	Channel         ChannelType `json:"channel"`
	UserInfo        bool        `json:"user_info"`
	ListDir         bool        `json:"list_dir"`
	Mkdir           bool        `json:"mkdir"`
	UploadInit      bool        `json:"upload_init"`
	UploadSignCheck bool        `json:"upload_sign_check"`
	UploadOSS       bool        `json:"upload_oss"`
	UploadResume    bool        `json:"upload_resume"`
	ExportDir       bool        `json:"export_dir"`
}

// UserInfo 表示 115 账号基础信息与空间配额。
type UserInfo struct {
	UserID      string      `json:"user_id"`
	UserName    string      `json:"user_name"`
	SpaceTotal  int64       `json:"space_total"`
	SpaceUsed   int64       `json:"space_used"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// DirEntry 表示远端目录中的单个文件或子目录项。
type DirEntry struct {
	FileID    string    `json:"file_id"`
	ParentCID string    `json:"parent_cid"`
	Name      string    `json:"name"`
	IsDir     bool      `json:"is_dir"`
	Size      int64     `json:"size"`
	SHA1      string    `json:"sha1"`
	PickCode  string    `json:"pick_code"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DirListing 表示单页目录列举结果。
type DirListing struct {
	CID         string      `json:"cid"`
	Entries     []DirEntry  `json:"entries"`
	Total       int64       `json:"total"`
	Offset      int64       `json:"offset"`
	Limit       int64       `json:"limit"`
	HasMore     bool        `json:"has_more"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// MkdirResult 表示创建目录的返回结果。
type MkdirResult struct {
	CID         string      `json:"cid"`
	Name        string      `json:"name"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// UploadInitStatus 表示 UploadInit 的三态返回结果。
type UploadInitStatus string

const (
	// StatusRapidHit 秒传命中，零字节上传即可入库。
	StatusRapidHit UploadInitStatus = "rapid_hit"
	// StatusNeedSignCheck 服务端要求计算指定闭区间 SHA-1 并携带 sign_key/sign_val 二次确认。
	StatusNeedSignCheck UploadInitStatus = "need_sign_check"
	// StatusNeedOSSUpload 秒传未命中，需要上传至阿里云 OSS 并完成回调入库。
	StatusNeedOSSUpload UploadInitStatus = "need_oss_upload"
)

// ByteRange 表示 115 sign_check 要求的字节闭区间 [Start, End]。
type ByteRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// ParseSignCheckRange 解析 115 返回的 "start-end" 字节闭区间。
func ParseSignCheckRange(raw string) (ByteRange, error) {
	trimmed := strings.TrimSpace(raw)
	parts := strings.Split(trimmed, "-")
	if len(parts) != 2 {
		return ByteRange{}, fmt.Errorf("invalid sign_check range %q: expected start-end", raw)
	}
	start, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil {
		return ByteRange{}, fmt.Errorf("invalid sign_check start in %q: %w", raw, err)
	}
	end, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return ByteRange{}, fmt.Errorf("invalid sign_check end in %q: %w", raw, err)
	}
	if start < 0 || end < start {
		return ByteRange{}, fmt.Errorf("invalid sign_check bounds %d-%d", start, end)
	}
	return ByteRange{Start: start, End: end}, nil
}

// UploadInitRequest 为秒传初始化及二次区间确认请求参数。
type UploadInitRequest struct {
	ParentCID string `json:"parent_cid"`
	FileName  string `json:"file_name"`
	FileSize  int64  `json:"file_size"`
	FullSHA1  string `json:"full_sha1"`
	PreSHA1   string `json:"pre_sha1"`
	PickCode  string `json:"pick_code,omitempty"`
	TopUpload string `json:"top_upload,omitempty"`
	SignKey   string `json:"sign_key,omitempty"`
	SignVal   string `json:"sign_val,omitempty"`
}

// OSSUploadParams 携带阿里云 OSS 上传所需的全部目标、STS 临时凭证与 115 回调载荷。
type OSSUploadParams struct {
	Bucket             string    `json:"bucket"`
	ObjectKey          string    `json:"object_key"`
	Endpoint           string    `json:"endpoint"`
	STSAccessKeyID     string    `json:"sts_access_key_id"`
	STSAccessKeySecret string    `json:"sts_access_key_secret"`
	STSSecurityToken   string    `json:"sts_security_token"`
	STSExpiration      time.Time `json:"sts_expiration"`
	Callback           string    `json:"callback"`
	CallbackVar        string    `json:"callback_var"`
	PickCode           string    `json:"pick_code"`
}

// UploadInitResult 表达 UploadInit 的明确三态结构。
type UploadInitResult struct {
	Status      UploadInitStatus `json:"status"`
	FileID      string           `json:"file_id,omitempty"`
	PickCode    string           `json:"pick_code,omitempty"`
	SignKey     string           `json:"sign_key,omitempty"`
	SignCheck   string           `json:"sign_check,omitempty"`
	SignRange   *ByteRange       `json:"sign_range,omitempty"`
	OSS         *OSSUploadParams `json:"oss,omitempty"`
	ChannelUsed ChannelType      `json:"channel_used,omitempty"`
}

// ResumeTokenRequest 为分片长传中 STS 过期时的续签请求。
type ResumeTokenRequest struct {
	ParentCID   string `json:"parent_cid"`
	FileSize    int64  `json:"file_size"`
	FullSHA1    string `json:"full_sha1"`
	PickCode    string `json:"pick_code"`
	Bucket      string `json:"bucket,omitempty"`
	ObjectKey   string `json:"object_key,omitempty"`
	Callback    string `json:"callback,omitempty"`
	CallbackVar string `json:"callback_var,omitempty"`
}

// ResumeTokenResult 返回续签后的 OSS STS 凭证与目标参数。
type ResumeTokenResult struct {
	OSS         OSSUploadParams `json:"oss"`
	ChannelUsed ChannelType     `json:"channel_used,omitempty"`
}

// ExportDirRequest 为 115 异步目录树导出（export_dir）请求参数。
type ExportDirRequest struct {
	RootCID    string `json:"root_cid"`
	TargetCID  string `json:"target_cid,omitempty"`
	LayerLimit int    `json:"layer_limit,omitempty"`
}

// ExportDirTask 表示已提交的目录树异步导出任务句柄。
type ExportDirTask struct {
	ExportID    string      `json:"export_id"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// ExportDirStatus 表示目录树异步导出任务的轮询状态与导出文件元信息。
// Entries 为可选的结构化返回字段，便于扩展实现或确定性单测直接返回带完整元数据的节点列表。
type ExportDirStatus struct {
	ExportID    string      `json:"export_id"`
	Completed   bool        `json:"completed"`
	FileID      string      `json:"file_id,omitempty"`
	FileName    string      `json:"file_name,omitempty"`
	PickCode    string      `json:"pick_code,omitempty"`
	Entries     []DirEntry  `json:"entries,omitempty"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// ExportedTreeNode 表示从 115 目录树导出文本解析出的单个层级节点。
type ExportedTreeNode struct {
	Name          string `json:"name"`
	RelPath       string `json:"rel_path"`
	ParentRelPath string `json:"parent_rel_path"`
	Depth         int    `json:"depth"`
	IsDir         bool   `json:"is_dir"`
}
