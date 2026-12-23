package provider

import (
	"fmt"
	"net/url"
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
	DownloadURL     bool        `json:"download_url"`
	OfflineTask     bool        `json:"offline_task"`
	FileInfo        bool        `json:"file_info"`
	Rename          bool        `json:"rename"`
	Move            bool        `json:"move"`
	Recycle         bool        `json:"recycle"`
	RecycleList     bool        `json:"recycle_list"`
	RecycleRevert   bool        `json:"recycle_revert"`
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

// DownloadURLResult 封装获取到的 115 文件临时下载直链与下载器所需请求头。
// Headers 包含与 CDN 签名强绑定的 User-Agent（及 Cookie 通道按需附带的 Cookie），
// 通过 json:"-" 确保其仅驻留进程内存，严禁序列化落盘或写入日志。
type DownloadURLResult struct {
	URL         string            `json:"url"`
	FileID      string            `json:"file_id,omitempty"`
	FileName    string            `json:"file_name,omitempty"`
	FileSize    int64             `json:"file_size,omitempty"`
	SHA1        string            `json:"sha1,omitempty"`
	PickCode    string            `json:"pick_code,omitempty"`
	Headers     map[string]string `json:"-"`
	ExpiresAt   time.Time         `json:"expires_at,omitempty"`
	ChannelUsed ChannelType       `json:"channel_used,omitempty"`
}

// ParseDownloadURLExpiry 尝试从 115 CDN 下载直链查询参数中提取 Unix 秒级过期时间。
// 若链接未包含有效过期时间戳则返回零值 time.Time{}。
func ParseDownloadURLExpiry(rawURL string) time.Time {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return time.Time{}
	}
	q := u.Query()
	for _, key := range []string{"t", "Expires", "expires", "expire"} {
		val := strings.TrimSpace(q.Get(key))
		if val == "" {
			continue
		}
		secs, err := strconv.ParseInt(val, 10, 64)
		if err != nil {
			continue
		}
		// 仅接受合理的 Unix 秒级时间戳（2001 年之后且非毫秒级）或将毫秒级折算为秒。
		if secs > 1_000_000_000_000 {
			secs /= 1000
		}
		if secs > 1_000_000_000 {
			return time.Unix(secs, 0).UTC()
		}
	}
	return time.Time{}
}

// OfflineTaskStatus 表示规范化后的远端离线下载任务状态枚举。
type OfflineTaskStatus string

const (
	OfflineStatusPending     OfflineTaskStatus = "pending"
	OfflineStatusDownloading OfflineTaskStatus = "downloading"
	OfflineStatusCompleted   OfflineTaskStatus = "completed"
	OfflineStatusFailed      OfflineTaskStatus = "failed"
	OfflineStatusUnknown     OfflineTaskStatus = "unknown"
)

// NormalizeOfflineStatus 将 115 远端离线任务整型状态码归一化为标准状态枚举。
// 115 约定：0=等待/分配中，1=下载中，2=已完成，-1=失败。
func NormalizeOfflineStatus(code int) OfflineTaskStatus {
	switch code {
	case 0:
		return OfflineStatusPending
	case 1:
		return OfflineStatusDownloading
	case 2:
		return OfflineStatusCompleted
	case -1:
		return OfflineStatusFailed
	default:
		return OfflineStatusUnknown
	}
}

// AddOfflineTasksRequest 为批量提交离线下载链接请求参数。
type AddOfflineTasksRequest struct {
	URLs      []string `json:"urls"`
	TargetCID string   `json:"target_cid,omitempty"`
}

// OfflineTaskSubmitItem 表示批量提交离线下载中单条链接的上游响应结果。
type OfflineTaskSubmitItem struct {
	URL      string `json:"url"`
	State    bool   `json:"state"`
	Code     int64  `json:"code,omitempty"`
	Message  string `json:"message,omitempty"`
	InfoHash string `json:"info_hash,omitempty"`
	Name     string `json:"name,omitempty"`
}

// AddOfflineTasksResult 封装批量提交离线任务的逐条结果与实际使用通道。
type AddOfflineTasksResult struct {
	Items       []OfflineTaskSubmitItem `json:"items"`
	ChannelUsed ChannelType             `json:"channel_used,omitempty"`
}

// OfflineTask 表示 115 远端离线任务列表中的单条任务只读快照。
type OfflineTask struct {
	InfoHash    string            `json:"info_hash"`
	Name        string            `json:"name"`
	Size        int64             `json:"size"`
	URL         string            `json:"url,omitempty"`
	TargetCID   string            `json:"target_cid,omitempty"`
	FileID      string            `json:"file_id,omitempty"`
	StatusCode  int               `json:"status_code"`
	Status      OfflineTaskStatus `json:"status"`
	PercentDone float64           `json:"percent_done"`
	AddedAt     time.Time         `json:"added_at,omitempty"`
	UpdatedAt   time.Time         `json:"updated_at,omitempty"`
}

// OfflineTaskList 表示分页只读查询得到的远端离线任务列表。
type OfflineTaskList struct {
	Page        int           `json:"page"`
	PageCount   int           `json:"page_count"`
	PageSize    int           `json:"page_size"`
	Total       int           `json:"total"`
	QuotaTotal  int           `json:"quota_total,omitempty"`
	QuotaRemain int           `json:"quota_remain,omitempty"`
	Tasks       []OfflineTask `json:"tasks"`
	ChannelUsed ChannelType   `json:"channel_used,omitempty"`
}

// OfflineQuotaInfo 表示 115 账号当前离线下载配额只读快照。
type OfflineQuotaInfo struct {
	Total       int         `json:"total"`
	Used        int         `json:"used"`
	Remain      int         `json:"remain"`
	ChannelUsed ChannelType `json:"channel_used,omitempty"`
}

// PathAncestor 表示从云端根目录到直接父目录的一层，不含当前对象。
type PathAncestor struct {
	CID  string `json:"cid"`
	Name string `json:"name"`
}

// FileInfo 是实时详情。祖先链缺失时仅供展示，禁止据此授权写入。
type FileInfo struct {
	FileID            string         `json:"file_id"`
	ParentCID         string         `json:"parent_cid"`
	Ancestors         []PathAncestor `json:"ancestors"`
	Name              string         `json:"name"`
	IsDir             bool           `json:"is_dir"`
	Size              int64          `json:"size"`
	SHA1              string         `json:"sha1"`
	ChecksumAvailable bool           `json:"checksum_available"`
	PickCode          string         `json:"pick_code"`
	UpdatedAt         time.Time      `json:"updated_at"`
	ChannelUsed       ChannelType    `json:"channel_used"`
}

type RenameResult struct {
	FileID      string      `json:"file_id"`
	Name        string      `json:"name"`
	ChannelUsed ChannelType `json:"channel_used"`
}

type MoveResult struct {
	FileID      string      `json:"file_id"`
	ParentCID   string      `json:"parent_cid"`
	ChannelUsed ChannelType `json:"channel_used"`
}

// RecycleResult 中的回收项 ID 可为空，须通过回收站列表核对，不可用源文件 ID 代替。
type RecycleResult struct {
	FileID        string      `json:"file_id"`
	ParentCID     string      `json:"parent_cid"`
	RecycleItemID string      `json:"recycle_item_id"`
	ChannelUsed   ChannelType `json:"channel_used"`
}

type RecycleBinEntry struct {
	ID           string    `json:"id"` // 回收项 ID，仅此字段可用于还原
	SourceFileID string    `json:"-"`  // 可选的原文件 ID，只用于核验
	CID          string    `json:"cid"`
	ParentName   string    `json:"parent_name"`
	Name         string    `json:"file_name"`
	Size         int64     `json:"file_size"`
	SHA1         string    `json:"sha1"`
	PickCode     string    `json:"pick_code"`
	DeletedAt    time.Time `json:"deleted_at"`
}

type RecycleBinListing struct {
	PasswordLocked bool              `json:"password_locked"`
	Entries        []RecycleBinEntry `json:"entries"`
	Total          int64             `json:"total"`
	Offset         int64             `json:"offset"`
	Limit          int64             `json:"limit"`
	HasMore        bool              `json:"has_more"`
	ChannelUsed    ChannelType       `json:"channel_used"`
}

type RevertRecycleResult struct {
	RecycleItemID string      `json:"recycle_item_id"`
	ChannelUsed   ChannelType `json:"channel_used"`
}
