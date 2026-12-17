package storage

import (
	"errors"
	"time"
)

const (
	// 7 大文件类别常量。
	CategoryVideo     = "video"
	CategoryAudio     = "audio"
	CategoryImage     = "image"
	CategoryArchive   = "archive"
	CategoryDocument  = "document"
	CategoryDiskImage = "disk_image"
	CategoryOther     = "other"

	// 6 档有序修改时间冷热桶常量。
	BucketHot30d        = "hot_30d"
	BucketWarm90d       = "warm_90d"
	BucketCool1y        = "cool_1y"
	BucketCold3y        = "cold_3y"
	BucketArchive3yPlus = "archive_3y_plus"
	BucketUnknown       = "unknown"
)

var (
	// ErrInvalidInput 表示空间洞察查询入参非法（如缺少 account_id）。
	ErrInvalidInput = errors.New("invalid storage insights input")
)

// OverviewQuery 为空间与查重总览查询入参。
type OverviewQuery struct {
	AccountID        string
	RootCID          string // 默认 "0"（全盘）
	MinDuplicateSize int64  // 默认 1（排除 0 字节空文件）
}

// Overview 为指定账号与子树范围的离线空间与 SHA-1 查重总览。
type Overview struct {
	AccountID          string     `json:"account_id"`
	RootCID            string     `json:"root_cid"`
	SnapshotID         string     `json:"snapshot_id,omitempty"`
	SnapshotFinishedAt *time.Time `json:"snapshot_finished_at,omitempty"`
	StrategyUsed       string     `json:"strategy_used,omitempty"`
	ChannelUsed        string     `json:"channel_used,omitempty"`
	TotalFiles         int64      `json:"total_files"`
	TotalDirs          int64      `json:"total_dirs"`
	TotalBytes         int64      `json:"total_bytes"`
	DuplicateGroups    int64      `json:"duplicate_groups"`
	DuplicateFiles     int64      `json:"duplicate_files"`
	ReclaimableBytes   int64      `json:"reclaimable_bytes"`
}

// DuplicatesQuery 为按 SHA-1 分组查重查询参数。
type DuplicatesQuery struct {
	AccountID string
	RootCID   string // 默认 "0"
	Search    string // 按任意副本文件名或相对路径不区分大小写匹配
	MinSize   int64  // 默认 1（排除 0 字节文件）
	Page      int    // 默认 1
	PageSize  int    // 默认 20，最大 200
}

// DuplicateCopy 表示同一 SHA-1 重复文件组中的单个云端副本（严格只读展示）。
type DuplicateCopy struct {
	FileID          string     `json:"file_id"`
	Name            string     `json:"name"`
	RelPath         string     `json:"rel_path"`
	ParentCID       string     `json:"parent_cid"`
	PickCode        string     `json:"pick_code,omitempty"`
	RemoteUpdatedAt *time.Time `json:"remote_updated_at,omitempty"`
}

// DuplicateGroup 表示按 SHA-1 聚合的一组重复文件（copy_count >= 2）。
type DuplicateGroup struct {
	SHA1             string          `json:"sha1"`
	FileSize         int64           `json:"file_size"`
	CopyCount        int             `json:"copy_count"`
	ReclaimableBytes int64           `json:"reclaimable_bytes"`
	Copies           []DuplicateCopy `json:"copies"`
}

// DuplicatesPage 为分页返回的 SHA-1 查重结果。
type DuplicatesPage struct {
	Groups                []DuplicateGroup `json:"groups"`
	TotalGroups           int64            `json:"total_groups"`
	TotalReclaimableBytes int64            `json:"total_reclaimable_bytes"`
	Page                  int              `json:"page"`
	PageSize              int              `json:"page_size"`
}

// TopDirsQuery 为目录容量 Top-N 层级聚合查询参数。
type TopDirsQuery struct {
	AccountID string
	RootCID   string // 默认 "0"（用于计算 share_ratio 分母与边界限定）
	ParentCID string // 默认等于 RootCID，支持逐层下钻
	MaxDepth  int    // 默认 2，范围 [1, 5]
	Limit     int    // 默认 20，范围 [1, 100]
}

// DirUsage 表示单个目录的自底向上递归容量统计。
type DirUsage struct {
	FileID      string  `json:"file_id"`
	ParentCID   string  `json:"parent_cid"`
	Name        string  `json:"name"`
	RelPath     string  `json:"rel_path"`
	Depth       int     `json:"depth"`
	TotalBytes  int64   `json:"total_bytes"`
	DirectBytes int64   `json:"direct_bytes"`
	FileCount   int64   `json:"file_count"`
	DirCount    int64   `json:"dir_count"`
	ShareRatio  float64 `json:"share_ratio"`
}

// TopDirsResult 为目录容量 Top-N 查询返回结构。
type TopDirsResult struct {
	AccountID        string     `json:"account_id"`
	RootCID          string     `json:"root_cid"`
	ParentCID        string     `json:"parent_cid"`
	ParentRelPath    string     `json:"parent_rel_path"`
	ParentTotalBytes int64      `json:"parent_total_bytes"`
	ScopeTotalBytes  int64      `json:"scope_total_bytes"`
	MaxDepth         int        `json:"max_depth"`
	Limit            int        `json:"limit"`
	Dirs             []DirUsage `json:"dirs"`
}

// TypeBreakdownQuery 为文件类别与扩展名容量占比查询参数。
type TypeBreakdownQuery struct {
	AccountID string
	RootCID   string // 默认 "0"
	ExtLimit  int    // Top-N 扩展名数量，默认 20，最大 100
}

// CategoryUsage 表示单个文件大类的文件数与容量占比。
type CategoryUsage struct {
	Category   string  `json:"category"`
	FileCount  int64   `json:"file_count"`
	TotalBytes int64   `json:"total_bytes"`
	ShareRatio float64 `json:"share_ratio"`
}

// ExtensionUsage 表示单个扩展名的文件数、归属大类与容量占比。
type ExtensionUsage struct {
	Ext        string  `json:"ext"`
	Category   string  `json:"category"`
	FileCount  int64   `json:"file_count"`
	TotalBytes int64   `json:"total_bytes"`
	ShareRatio float64 `json:"share_ratio"`
}

// TypeBreakdownResult 为文件类别与 Top-N 扩展名容量占比统计结果。
type TypeBreakdownResult struct {
	AccountID  string           `json:"account_id"`
	RootCID    string           `json:"root_cid"`
	TotalFiles int64            `json:"total_files"`
	TotalBytes int64            `json:"total_bytes"`
	Categories []CategoryUsage  `json:"categories"`
	Extensions []ExtensionUsage `json:"extensions"`
}

// TemperatureQuery 为修改时间冷热分布查询参数。
type TemperatureQuery struct {
	AccountID string
	RootCID   string    // 默认 "0"
	Now       time.Time // 可选参考时钟覆盖；零值时使用 Service 注入时钟
}

// TemperatureBucket 表示单个冷热时间桶的统计信息。
type TemperatureBucket struct {
	Bucket     string  `json:"bucket"`
	Label      string  `json:"label"`
	FileCount  int64   `json:"file_count"`
	TotalBytes int64   `json:"total_bytes"`
	ShareRatio float64 `json:"share_ratio"`
}

// TemperatureBreakdownResult 为 6 档有序修改时间冷热分布统计结果。
type TemperatureBreakdownResult struct {
	AccountID   string              `json:"account_id"`
	RootCID     string              `json:"root_cid"`
	ReferenceAt time.Time           `json:"reference_at"`
	TotalFiles  int64               `json:"total_files"`
	TotalBytes  int64               `json:"total_bytes"`
	Buckets     []TemperatureBucket `json:"buckets"`
}
