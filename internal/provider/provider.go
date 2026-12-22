package provider

import "context"

// CloudProvider 定义 115Deck 业务层与底层协议通道解耦的统一协议接口。
// OpenAPI 适配器、独立端 Cookie 适配器及双模通道路由器均实现此接口。
type CloudProvider interface {
	// UserInfo 查询当前账号用户 ID、昵称及空间总容量/已用容量。
	UserInfo(ctx context.Context) (*UserInfo, error)

	// ListDir 分页列举指定目录（cid）下的子目录与文件。
	ListDir(ctx context.Context, cid string, offset, limit int64) (*DirListing, error)

	// Mkdir 在指定父目录下创建新子目录。
	Mkdir(ctx context.Context, parentCID, name string) (*MkdirResult, error)

	// UploadInit 发起原生秒传初始化或携带 sign_key/sign_val 的二次范围确认。
	UploadInit(ctx context.Context, req UploadInitRequest) (*UploadInitResult, error)

	// UploadResumeToken 在分片长传过程中为过期的 OSS STS 凭证换签。
	UploadResumeToken(ctx context.Context, req ResumeTokenRequest) (*ResumeTokenResult, error)

	// Capabilities 声明当前通道或路由所支持的能力集合。
	Capabilities() Capabilities
}

// DirTreeExporter 定义可选的云端目录树异步导出协议扩展接口（仅用于 v0.2 只读盘库能力探测）。
// 本接口保持只读，不得通过它提供文件管理写操作。
type DirTreeExporter interface {
	// StartExportDir 提交指定根目录的异步目录树导出请求，返回导出任务 ID。
	StartExportDir(ctx context.Context, req ExportDirRequest) (*ExportDirTask, error)

	// PollExportDir 轮询指定 exportID 的目录树导出状态与结果元信息。
	PollExportDir(ctx context.Context, exportID string) (*ExportDirStatus, error)
}

// DownloadURLProvider 定义可选的 115 文件临时下载直链获取协议扩展接口（v0.3）。
// 本接口保持只读，不得通过它提供文件管理写操作。
type DownloadURLProvider interface {
	// GetDownloadURL 根据文件 PickCode 获取绑定 User-Agent 的临时下载直链。
	GetDownloadURL(ctx context.Context, pickCode string) (*DownloadURLResult, error)
}

// OfflineTaskProvider 定义可选的 115 离线下载任务新增与只读查询协议扩展接口（v0.3）。
// 恪守云端零删改红线：仅允许新增任务、查询列表与查询配额，严禁声明任何删除/清空云端任务或文件的方法。
type OfflineTaskProvider interface {
	// AddOfflineTasks 向指定云端目标目录提交一条或多条离线下载链接。
	AddOfflineTasks(ctx context.Context, req AddOfflineTasksRequest) (*AddOfflineTasksResult, error)

	// ListOfflineTasks 分页只读查询远端离线任务列表与进度。
	ListOfflineTasks(ctx context.Context, page int) (*OfflineTaskList, error)

	// OfflineQuota 只读查询当前账号的离线下载配额信息。
	OfflineQuota(ctx context.Context) (*OfflineQuotaInfo, error)
}

// FileInfoProvider 提供单项实时只读核验。权限判断必须使用真实祖先链。
type FileInfoProvider interface {
	GetFileInfo(ctx context.Context, fileID string) (*FileInfo, error)
}

// CloudFileMutator 每次只操作一个文件。业务层须通过锁定通道执行。
type CloudFileMutator interface {
	Rename(ctx context.Context, fileID, newName string) (*RenameResult, error)
	Move(ctx context.Context, fileID, targetCID string) (*MoveResult, error)
}

// CloudRecycleProvider 仅支持移入、分页探测和单项还原。
type CloudRecycleProvider interface {
	Recycle(ctx context.Context, fileID, parentCID string) (*RecycleResult, error)
	ListRecycleBin(ctx context.Context, offset, limit int64) (*RecycleBinListing, error)
	RevertRecycleBin(ctx context.Context, recycleItemID string) (*RevertRecycleResult, error)
}
