// Package fileopsapi 统一 REST 与 MCP 的身份映射和只读云端查询。
package fileopsapi

import (
	"context"
	"errors"
	"strconv"

	"github.com/CosmoGao/115deck/internal/accounts"
	"github.com/CosmoGao/115deck/internal/authweb"
	"github.com/CosmoGao/115deck/internal/fileops"
	"github.com/CosmoGao/115deck/internal/provider"
)

func ActorFromContext(ctx context.Context) fileops.ActorAuth {
	p, _ := authweb.PrincipalFromContext(ctx)
	return Actor(p)
}

func Actor(p authweb.Principal) fileops.ActorAuth {
	if !p.HasScope(authweb.ScopeRead) {
		return fileops.ActorAuth{}
	}
	a := fileops.ActorAuth{
		Kind: string(p.Kind), ActorID: p.APIKeyID, IsAdmin: p.IsAdminSession(),
		CanOrganize: p.HasScope(authweb.ScopeCloudOrganize), CanRecycle: p.HasScope(authweb.ScopeCloudRecycle),
	}
	if a.IsAdmin {
		a.ActorID = p.User.ID
	} else if g := p.FileOpsGrant; g != nil {
		a.BoundAccountID = g.AccountID
		a.BoundRootCIDs = g.AllowedRootCIDs
	}
	return a
}

func Inspect(ctx context.Context, svc *fileops.Service, mgr *accounts.Manager, actor fileops.ActorAuth, account, id string) (*fileops.Inspection, error) {
	if svc != nil {
		return svc.InspectFile(ctx, actor, account, id)
	}
	if mgr == nil {
		return nil, fileops.ErrorCode("service_unavailable")
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != id {
		return nil, fileops.ErrInvalid
	}
	f, err := mgr.InspectRemoteFile(ctx, account, id)
	if err != nil {
		return nil, err
	}
	if f == nil || f.FileID != id {
		return nil, provider.ErrInvalidFileResponse
	}
	out := &fileops.Inspection{FileInfo: *f, AllowedOperations: []string{}, UnavailableReasons: map[string]string{}}
	for _, op := range []string{"mkdir", "rename", "move", "move_and_rename", "recycle"} {
		out.UnavailableReasons[op] = string(fileops.ErrFileOpsDisabled)
	}
	return out, nil
}

func Code(err error) fileops.ErrorCode {
	if errors.Is(err, accounts.ErrAccountNotFound) {
		return fileops.ErrNotFound
	}
	if errors.Is(err, provider.ErrFallbackDisabled) {
		return "fallback_disabled"
	}
	return fileops.Code(err)
}

type Directory struct {
	*provider.DirListing
	Capabilities provider.Capabilities `json:"capabilities"`
}

func ListDirs(ctx context.Context, mgr *accounts.Manager, account, cid string, offset, limit int64, onlyDirs bool) (*Directory, error) {
	page, err := mgr.ListRemoteDirs(ctx, account, cid, offset, limit, onlyDirs)
	if err != nil {
		return nil, err
	}
	if page == nil {
		return nil, provider.ErrInvalidFileResponse
	}
	out := &Directory{DirListing: page}
	// 列目录可能走了只读回退通道，不能拿聚合能力冒充当前通道。
	if r, e := mgr.GetRouter(ctx, account); e == nil {
		if pin, e := r.PinnedChannel(page.ChannelUsed); e == nil {
			out.Capabilities = pin.Capabilities()
		}
	}
	return out, nil
}
