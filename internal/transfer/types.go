package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	// 常用字节单位常量。
	KiB int64 = 1024
	MiB int64 = 1024 * KiB
	GiB int64 = 1024 * MiB
	TiB int64 = 1024 * GiB

	// PreHashSize 为 115 秒传协议要求的头部校验长度（128 KiB）。
	PreHashSize int64 = 128 * KiB

	// 阿里云 OSS 分片尺寸与上限常量。
	DefaultPartSize       int64 = 10 * MiB
	MinOSSPartSize        int64 = 100 * KiB
	MaxOSSPartSize        int64 = 5 * GiB
	MaxOSSParts           int64 = 10000
	AdaptivePartThreshold int64 = 80 * GiB
	AdaptiveTargetDivisor int64 = 8000

	defaultCheckpointTTL   = 24 * time.Hour
	defaultSTSRefreshAhead = 2 * time.Minute
	defaultMaxSTSRefreshes = 3
	defaultProgressWindow  = 200 * time.Millisecond
	defaultFallbackRegion  = "cn-shenzhen"
)

var (
	// ErrInvalidSignCheck 表示 sign_check 区间格式非法或越界。
	ErrInvalidSignCheck = errors.New("invalid sign_check range")
	// ErrInvalidFileSize 表示文件体积非法或超出 OSS 分片上限。
	ErrInvalidFileSize = errors.New("invalid file size")
	// ErrInvalidTarget 表示上传目标参数不完整或非法。
	ErrInvalidTarget = errors.New("invalid upload target")
	// ErrMissingCallback 表示缺少 115 必需的 x-oss-callback 参数。
	ErrMissingCallback = errors.New("missing x-oss-callback parameter")
	// ErrInvalidCallback 表示 x-oss-callback 或 x-oss-callback-var 格式非法。
	ErrInvalidCallback = errors.New("invalid x-oss-callback parameter")
	// ErrCallbackFailed 表示 115 OSS 回调业务失败（state != true 或 HTTP 203）。
	ErrCallbackFailed = errors.New("oss callback failed")
	// ErrInvalidCallbackResponse 表示 OSS 回调响应缺失、非 JSON 或缺少有效 file_id。
	ErrInvalidCallbackResponse = errors.New("invalid oss callback response")
	// ErrSTSExpired 表示阿里云 OSS STS 临时凭证过期且无法续签。
	ErrSTSExpired = errors.New("oss sts credentials expired")
	// ErrSTSRefreshFailed 表示调用 STSRefresher 续签失败。
	ErrSTSRefreshFailed = errors.New("oss sts credentials refresh failed")
)

// FileHashResult 表示单遍流式读取文件输出的摘要与字节长度。
type FileHashResult struct {
	PreSHA1  string `json:"pre_sha1"`
	FullSHA1 string `json:"full_sha1"`
	Size     int64  `json:"size"`
}

// STSCredentials 表示阿里云 OSS 临时访问凭证。
type STSCredentials struct {
	AccessKeyID     string
	AccessKeySecret string
	SecurityToken   string
	// Expiration 为凭证过期时间（UTC）；零值表示未声明过期时刻，仅在 OSS 返回过期错误时触发续签。
	Expiration time.Time
}

// Valid 判断凭证是否具备最基本的 AccessKeyID 与 AccessKeySecret。
func (c STSCredentials) Valid() bool {
	return c.AccessKeyID != "" && c.AccessKeySecret != ""
}

// STSRefresher 在 STS 临近过期或收到 OSS 凭证过期错误时被调用以获取新凭证。
type STSRefresher func(ctx context.Context) (STSCredentials, error)

// UploadTarget 描述单次上传至阿里云 OSS 的目标参数，与 internal/provider 解耦。
type UploadTarget struct {
	// FileIndexID 对应 local_file_index.id；非空且启用 CheckpointStore 时落盘分片断点。
	FileIndexID string
	// FullSHA1 为本地文件全量大写 SHA-1（可选，用于断点一致性核验）。
	FullSHA1 string
	// Bucket / ObjectKey / Endpoint / Region 为阿里云 OSS 上传目标。
	Bucket    string
	ObjectKey string
	Endpoint  string
	Region    string
	// Credentials 为本次上传的初始 STS 临时凭证。
	Credentials STSCredentials
	// Callback 与 CallbackVar 为 115 下发的回调配置（支持原始 JSON 或已 Base64 编码字符串，原样透传）。
	Callback    string
	CallbackVar string
	// UsePathStyle 可选强制路径风格（IP 端点会由 OSS SDK v2 自动切换为路径风格）。
	UsePathStyle bool
}

// UploadedPart 表示已成功上传至 OSS 的单个分片记录。
type UploadedPart struct {
	PartNumber int32  `json:"part_number"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size,omitempty"`
}

// UploadCheckpoint 表示持久化在 SQLite upload_checkpoints 表中的分片续传断点。
type UploadCheckpoint struct {
	ID            string
	FileIndexID   string
	UploadID      string
	Bucket        string
	ObjectKey     string
	Endpoint      string
	PartSize      int64
	FileSize      int64
	FullSHA1      string
	UploadedParts []UploadedPart
	ExpiresAt     time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CheckpointMatch 定义复用断点记录时必须满足的目标一致性条件。
type CheckpointMatch struct {
	Bucket    string
	ObjectKey string
	Endpoint  string
	FileSize  int64
	FullSHA1  string
}

// CallbackResponse 表示经过严格校验后的 115 OSS 回调响应。
type CallbackResponse struct {
	State    bool            `json:"state"`
	Code     int             `json:"code,omitempty"`
	Message  string          `json:"message,omitempty"`
	FileID   string          `json:"file_id"`
	PickCode string          `json:"pick_code,omitempty"`
	FileName string          `json:"file_name,omitempty"`
	FileSize int64           `json:"file_size,omitempty"`
	SHA1     string          `json:"sha1,omitempty"`
	RawBody  json.RawMessage `json:"raw_body,omitempty"`
}

// ProgressSnapshot 描述传输过程中的实时进度快照，供上层驱动 SSE 推送。
type ProgressSnapshot struct {
	FileIndexID      string    `json:"file_index_id,omitempty"`
	BytesTransferred int64     `json:"bytes_transferred"`
	TotalBytes       int64     `json:"total_bytes"`
	BytesPerSecond   float64   `json:"bytes_per_second"`
	CurrentPart      int32     `json:"current_part"`
	TotalParts       int32     `json:"total_parts"`
	CompletedParts   int32     `json:"completed_parts"`
	Resumed          bool      `json:"resumed"`
	Timestamp        time.Time `json:"timestamp"`
}

// ProgressFunc 为传输进度回调函数类型。
type ProgressFunc func(ProgressSnapshot)

// UploadRequest 封装一次本地文件到 OSS 的上传请求。
type UploadRequest struct {
	FilePath     string
	Target       UploadTarget
	STSRefresher STSRefresher
	// RateLimiter 为本次上传使用的上行限速器；为 nil 时回退到 Uploader 默认限速器（均为空则不限速）。
	RateLimiter *RateLimiter
	// OnProgress 为可选实时进度回调。
	OnProgress ProgressFunc
}

// UploadResult 封装一次完整通过 115 回调校验的上传结果。
type UploadResult struct {
	FileID        string
	PickCode      string
	ETag          string
	Size          int64
	BytesUploaded int64
	Multipart     bool
	PartSize      int64
	TotalParts    int32
	ResumedParts  int32
	Callback      CallbackResponse
}

// CalculatePartSize 按 115Deck 自适应策略计算 OSS 分片尺寸：
// - 默认分片 10 MiB；
// - 当文件体积超过 80 GiB 时按 ceil(fileSize / 8000) 计算并向上对齐至 MiB 整数倍；
// - 保证总分片数严格 <= 10000 且单片不超过 OSS 5 GiB 上限。
func CalculatePartSize(fileSize int64) (int64, error) {
	if fileSize < 0 {
		return 0, fmt.Errorf("%w: negative file size %d", ErrInvalidFileSize, fileSize)
	}
	if fileSize <= AdaptivePartThreshold {
		return DefaultPartSize, nil
	}

	// 使用无溢出整数上取整：ceil(fileSize / 8000)。
	raw := ceilDiv(fileSize, AdaptiveTargetDivisor)
	// 向上对齐至 MiB 整数倍。
	aligned := ceilDiv(raw, MiB) * MiB
	if aligned < DefaultPartSize {
		aligned = DefaultPartSize
	}
	if aligned > MaxOSSPartSize {
		aligned = MaxOSSPartSize
	}

	partCount := ceilDiv(fileSize, aligned)
	if partCount > MaxOSSParts {
		return 0, fmt.Errorf("%w: file size %d exceeds OSS max multipart capacity (%d parts x %d bytes)", ErrInvalidFileSize, fileSize, MaxOSSParts, MaxOSSPartSize)
	}
	return aligned, nil
}

// CalculatePartCount 根据文件大小与分片大小计算总分片数（0 字节文件计为 1 片）。
func CalculatePartCount(fileSize, partSize int64) (int32, error) {
	if fileSize < 0 {
		return 0, fmt.Errorf("%w: negative file size %d", ErrInvalidFileSize, fileSize)
	}
	if partSize <= 0 {
		return 0, fmt.Errorf("%w: invalid part size %d", ErrInvalidFileSize, partSize)
	}
	if fileSize == 0 {
		return 1, nil
	}
	count := ceilDiv(fileSize, partSize)
	if count > MaxOSSParts {
		return 0, fmt.Errorf("%w: part count %d exceeds OSS max %d", ErrInvalidFileSize, count, MaxOSSParts)
	}
	return int32(count), nil
}

func ceilDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 {
		q++
	}
	return q
}
