package provider

import (
	"context"
	"strings"

	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
)

// 可选能力必须同时有声明和实现，避免聚合能力误导计划或类型断言失败。
func channelCapabilities(p CloudProvider) Capabilities {
	c := p.Capabilities()
	if _, ok := p.(FileInfoProvider); !ok {
		c.FileInfo = false
	}
	if _, ok := p.(CloudFileMutator); !ok {
		c.Rename, c.Move = false, false
	}
	if _, ok := p.(CloudRecycleProvider); !ok {
		c.Recycle, c.RecycleList, c.RecycleRevert = false, false, false
	}
	return c
}

// GetFileInfo 仅供未绑定计划的只读查询，沿用账号的双通道路由与熔断策略。
func (r *Router) GetFileInfo(ctx context.Context, id string) (*FileInfo, error) {
	var info *FileInfo
	ch, err := r.executeCapability(ctx, "getFileInfo", func(p CloudProvider) bool {
		return channelCapabilities(p).FileInfo
	}, func(p CloudProvider) error {
		var err error
		info, err = p.(FileInfoProvider).GetFileInfo(fileopshttp.WithGuard(ctx, r.waitRiskQuota, r.checkFileOpsCircuit), id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if info == nil {
		return nil, ErrInvalidFileResponse
	}
	info.ChannelUsed = ch
	return info, nil
}

// PinnedChannel 绑定单一协议，不对外暴露原始客户端。
type PinnedChannel struct {
	router *Router
	ch     ChannelType
}

func (r *Router) PinnedChannel(ch ChannelType) (*PinnedChannel, error) {
	p := &PinnedChannel{router: r, ch: ch}
	if p.client() == nil {
		return nil, ErrChannelNotConfigured
	}
	return p, nil
}

// InvalidatePinnedChannels 在账号路由被替换或移除时使旧实例上的文件管理计划失效。
func (r *Router) InvalidatePinnedChannels() {
	r.mu.Lock()
	r.pinsInvalidated = true
	r.mu.Unlock()
}

func (p *PinnedChannel) client() CloudProvider {
	r := p.router
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pinsInvalidated {
		return nil
	}
	switch p.ch {
	case ChannelOpenAPI:
		if r.mode != RoutingCookieOnly {
			return r.openAPI
		}
	case ChannelCookie:
		if r.mode == RoutingCookieOnly || (r.mode == RoutingOpenAPIPreferred && r.allowFallback) {
			return r.cookie
		}
	}
	return nil
}

func (p *PinnedChannel) Capabilities() Capabilities {
	if c := p.client(); c != nil {
		return channelCapabilities(c)
	}
	return Capabilities{}
}

func (r *Router) checkFileOpsCircuit() error {
	if r.riskGuard != nil {
		return r.riskGuard.CheckCircuit(r.accountID)
	}
	return nil
}

// 每次取得配额和凭据后均复查原通道和能力。
func (p *PinnedChannel) checkedClient(op string, supported func(Capabilities) bool) (CloudProvider, error) {
	client := p.client()
	if client == nil {
		return nil, ErrChannelNotConfigured
	}
	if !supported(channelCapabilities(client)) {
		return nil, &APIError{Channel: p.ch, Operation: op, Sentinel: ErrUnsupportedCapability}
	}
	return client, nil
}

// 绕开常规降级与恢复探测，内部补查和重试仍绑定原通道。
func pinnedCall[T any](ctx context.Context, p *PinnedChannel, op string, supported func(Capabilities) bool, call func(context.Context, CloudProvider) (*T, error)) (*T, error) {
	r := p.router
	if err := r.waitRiskQuota(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client, err := p.checkedClient(op, supported)
	if err != nil {
		return nil, err
	}
	ctx = fileopshttp.WithGuard(ctx, r.waitRiskQuota, func() error {
		if _, err := p.checkedClient(op, supported); err != nil {
			return err
		}
		return r.checkFileOpsCircuit()
	})
	result, err := call(ctx, client)
	if err != nil {
		// 包括复用的 Mkdir 和 ListDir，风控事件和状态迁移均不得持有上游原文。
		err = SafeFileOpError(err, p.ch, op)
		if !r.handleRiskIfNeeded(err) && IsAuthExpired(err) && p.ch == r.ActiveChannel() {
			r.transitionTo(StatusAuthExpired, p.ch, "pinned channel auth expired")
		}
		return nil, err
	}
	if result == nil {
		return nil, ErrInvalidFileResponse
	}
	r.recordTargetedSuccess(p.ch)
	return result, nil
}

func (p *PinnedChannel) ListDir(ctx context.Context, cid string, offset, limit int64) (*DirListing, error) {
	res, err := pinnedCall(ctx, p, "listDir", func(c Capabilities) bool { return c.ListDir }, func(ctx context.Context, c CloudProvider) (*DirListing, error) {
		return c.ListDir(ctx, cid, offset, limit)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) Mkdir(ctx context.Context, parentCID, name string) (*MkdirResult, error) {
	// 普通 Mkdir 对空父目录默认使用根目录。计划必须明确指定，禁止隐式扩大范围。
	if strings.TrimSpace(parentCID) == "" {
		return nil, ErrInvalidFileID
	}
	res, err := pinnedCall(ctx, p, "mkdir", func(c Capabilities) bool { return c.Mkdir }, func(ctx context.Context, c CloudProvider) (*MkdirResult, error) {
		dir, err := c.Mkdir(ctx, parentCID, name)
		if err == nil && (dir == nil || dir.CID == "" || dir.CID == "0") {
			return nil, ErrInvalidFileResponse
		}
		return dir, err
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) GetFileInfo(ctx context.Context, fileID string) (*FileInfo, error) {
	res, err := pinnedCall(ctx, p, "getFileInfo", func(c Capabilities) bool { return c.FileInfo }, func(ctx context.Context, c CloudProvider) (*FileInfo, error) {
		return c.(FileInfoProvider).GetFileInfo(ctx, fileID)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) Rename(ctx context.Context, fileID, newName string) (*RenameResult, error) {
	res, err := pinnedCall(ctx, p, "rename", func(c Capabilities) bool { return c.Rename }, func(ctx context.Context, c CloudProvider) (*RenameResult, error) {
		return c.(CloudFileMutator).Rename(ctx, fileID, newName)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) Move(ctx context.Context, fileID, targetCID string) (*MoveResult, error) {
	res, err := pinnedCall(ctx, p, "move", func(c Capabilities) bool { return c.Move }, func(ctx context.Context, c CloudProvider) (*MoveResult, error) {
		return c.(CloudFileMutator).Move(ctx, fileID, targetCID)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) Recycle(ctx context.Context, fileID, parentCID string) (*RecycleResult, error) {
	res, err := pinnedCall(ctx, p, "recycle", func(c Capabilities) bool { return c.Recycle }, func(ctx context.Context, c CloudProvider) (*RecycleResult, error) {
		return c.(CloudRecycleProvider).Recycle(ctx, fileID, parentCID)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) ListRecycleBin(ctx context.Context, offset, limit int64) (*RecycleBinListing, error) {
	res, err := pinnedCall(ctx, p, "listRecycleBin", func(c Capabilities) bool { return c.RecycleList }, func(ctx context.Context, c CloudProvider) (*RecycleBinListing, error) {
		return c.(CloudRecycleProvider).ListRecycleBin(ctx, offset, limit)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}

func (p *PinnedChannel) RevertRecycleBin(ctx context.Context, recycleItemID string) (*RevertRecycleResult, error) {
	res, err := pinnedCall(ctx, p, "revertRecycle", func(c Capabilities) bool { return c.RecycleRevert }, func(ctx context.Context, c CloudProvider) (*RevertRecycleResult, error) {
		return c.(CloudRecycleProvider).RevertRecycleBin(ctx, recycleItemID)
	})
	if err == nil {
		res.ChannelUsed = p.ch
	}
	return res, err
}
