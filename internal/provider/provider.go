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
// 严禁在此接口或底层适配器扩展任何云端删除、移动、覆盖或重命名方法。
type DirTreeExporter interface {
	// StartExportDir 提交指定根目录的异步目录树导出请求，返回导出任务 ID。
	StartExportDir(ctx context.Context, req ExportDirRequest) (*ExportDirTask, error)

	// PollExportDir 轮询指定 exportID 的目录树导出状态与结果元信息。
	PollExportDir(ctx context.Context, exportID string) (*ExportDirStatus, error)
}
