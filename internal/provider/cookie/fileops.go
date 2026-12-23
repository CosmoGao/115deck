package cookie

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopswire"
)

var (
	_ provider.FileInfoProvider     = (*Client)(nil)
	_ provider.CloudFileMutator     = (*Client)(nil)
	_ provider.CloudRecycleProvider = (*Client)(nil)

	errDirectoryOrder = errors.New("directory ordering unavailable")
)

func (c *Client) fileRequest(ctx context.Context, op, method, path string, query, form url.Values) (fileopswire.Object, error) {
	ctx = fileopshttp.ForRequest(ctx)
	var raw fileopswire.Object
	header, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}
	err = c.doCookieJSON(ctx, op, method, c.webapiBaseURL+path, query, form, header, false, &raw)
	if err != nil {
		return nil, provider.SafeFileOpError(err, provider.ChannelCookie, op)
	}
	return raw, nil
}

func (c *Client) GetFileInfo(ctx context.Context, fileID string) (*provider.FileInfo, error) {
	if !fileopswire.ValidID(fileID, true) {
		return nil, provider.ErrInvalidFileID
	}
	info, fromCategory, err := c.fetchFileDetail(ctx, fileID)
	if err != nil || fileID == "0" || len(info.Ancestors) != 0 {
		return info, err
	}
	chain, err := c.lookupAncestors(ctx, info, fromCategory)
	if errors.Is(err, provider.ErrNotFound) {
		// 祖先不存在不代表文件已删除，保留空链交给上层拒绝授权。
		return info, nil
	}
	if err != nil {
		return nil, err
	}
	info.Ancestors = chain
	return info, nil
}

// fetchFileDetail 只取单项详情，不递归触发祖先补查。布尔值标记是否已使用目录接口。
func (c *Client) fetchFileDetail(ctx context.Context, fileID string) (*provider.FileInfo, bool, error) {
	raw, err := c.fileRequest(ctx, "getFileInfo", http.MethodGet, "/files/get_info", url.Values{"file_id": {fileID}}, nil)
	if err == nil {
		var info *provider.FileInfo
		info, err = raw.FileInfo(provider.ChannelCookie, fileID, false, mapCookieBusinessError)
		if err == nil {
			return info, false, nil
		}
	}
	if !errors.Is(err, provider.ErrNotFound) {
		return nil, false, err
	}
	raw, err = c.fetchCategory(ctx, fileID)
	var info *provider.FileInfo
	if err == nil {
		info, err = raw.FileInfo(provider.ChannelCookie, fileID, true, mapCookieBusinessError)
	}
	return info, true, provider.SafeFileOpError(err, provider.ChannelCookie, "getCategory")
}

func (c *Client) fetchCategory(ctx context.Context, id string) (fileopswire.Object, error) {
	if err := fileopshttp.WaitExtra(ctx); err != nil {
		return nil, err
	}
	return c.fileRequest(ctx, "getCategory", http.MethodGet, "/category/get", url.Values{"cid": {id}}, nil)
}

func (c *Client) lookupAncestors(ctx context.Context, info *provider.FileInfo, fromCategory bool) ([]provider.PathAncestor, error) {
	if !fromCategory {
		raw, err := c.fetchCategory(ctx, info.FileID)
		if err == nil {
			var chain []provider.PathAncestor
			chain, err = raw.CategoryAncestors(info, mapCookieBusinessError)
			if len(chain) > 0 {
				return chain, nil
			}
		}
		if err != nil && !errors.Is(err, provider.ErrNotFound) {
			return nil, err
		}
	}
	if err := fileopshttp.WaitExtra(ctx); err != nil {
		return nil, err
	}
	raw, err := c.fileRequest(ctx, "getDirPath", http.MethodGet, "/files", listDirQuery(info.ParentCID, 0, 1), nil)
	if err == nil {
		chain, err := raw.DirPathAncestors(info.FileID, info.ParentCID, mapCookieBusinessError)
		if err != nil || len(chain) > 0 {
			return chain, err
		}
	} else if !errors.Is(err, errDirectoryOrder) {
		return nil, err
	}
	return c.walkAncestors(ctx, info)
}

// 只沿实时详情中的父目录向上走。已验证的上段可直接接入，但不得包含下段的任何节点。
func (c *Client) walkAncestors(ctx context.Context, info *provider.FileInfo) ([]provider.PathAncestor, error) {
	const maxDepth = 128
	seen := map[string]bool{info.FileID: true}
	var suffix []provider.PathAncestor
	prefix := []provider.PathAncestor{{CID: "0"}}
	for cur := info.ParentCID; cur != "0"; {
		if len(suffix) >= maxDepth || !fileopswire.ValidID(cur, false) || seen[cur] {
			return nil, provider.ErrInvalidFileResponse
		}
		seen[cur] = true
		if err := fileopshttp.WaitExtra(ctx); err != nil {
			return nil, err
		}
		parent, _, err := c.fetchFileDetail(ctx, cur)
		if err != nil {
			return nil, err
		}
		if !parent.IsDir || parent.FileID != cur {
			return nil, provider.ErrInvalidFileResponse
		}
		suffix = append(suffix, provider.PathAncestor{CID: cur, Name: parent.Name})
		cur = parent.ParentCID
		if len(parent.Ancestors) == 0 {
			continue
		}
		prefix = parent.Ancestors
		if prefix[0].CID != "0" || prefix[len(prefix)-1].CID != cur || len(prefix)-1+len(suffix) > maxDepth {
			return nil, provider.ErrInvalidFileResponse
		}
		for _, node := range prefix {
			if seen[node.CID] {
				return nil, provider.ErrInvalidFileResponse
			}
		}
		break
	}
	slices.Reverse(suffix)
	chain := append(prefix, suffix...)
	if chain[0].CID != "0" || chain[len(chain)-1].CID != info.ParentCID {
		return nil, provider.ErrInvalidFileResponse
	}
	return chain, nil
}

func (c *Client) ListRecycleBin(ctx context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	page := fileopswire.Page(offset, limit)
	raw, err := c.fileRequest(ctx, "listRecycleBin", http.MethodGet, "/rb", page, nil)
	if err != nil {
		return nil, err
	}
	return raw.RecycleBin(provider.ChannelCookie, page, mapCookieBusinessError)
}

func (c *Client) fileWrite(ctx context.Context, op, path, id string, form url.Values) (string, error) {
	raw, err := c.fileRequest(ctx, op, http.MethodPost, path, nil, form)
	if err != nil {
		return "", err
	}
	return raw.WriteResult(id, form.Get("pid"), provider.ChannelCookie, op, mapCookieBusinessError)
}

func (c *Client) Rename(ctx context.Context, fileID, newName string) (*provider.RenameResult, error) {
	if err := fileopswire.ValidateRename(fileID, newName); err != nil {
		return nil, err
	}
	form := url.Values{"files_new_name[" + fileID + "]": {newName}}
	_, err := c.fileWrite(ctx, "rename", "/files/batch_rename", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RenameResult{FileID: fileID, Name: newName, ChannelUsed: provider.ChannelCookie}, nil
}

func (c *Client) Move(ctx context.Context, fileID, targetCID string) (*provider.MoveResult, error) {
	if !fileopswire.ValidID(fileID, false) || !fileopswire.ValidID(targetCID, true) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"pid": {targetCID}, "fid[0]": {fileID}}
	_, err := c.fileWrite(ctx, "move", "/files/move", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.MoveResult{FileID: fileID, ParentCID: targetCID, ChannelUsed: provider.ChannelCookie}, nil
}

func (c *Client) Recycle(ctx context.Context, fileID, parentCID string) (*provider.RecycleResult, error) {
	if !fileopswire.ValidID(fileID, false) || !fileopswire.ValidID(parentCID, true) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"pid": {parentCID}, "fid[0]": {fileID}}
	rid, err := c.fileWrite(ctx, "recycle", "/rb/delete", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RecycleResult{FileID: fileID, ParentCID: parentCID, RecycleItemID: rid, ChannelUsed: provider.ChannelCookie}, nil
}

func (c *Client) RevertRecycleBin(ctx context.Context, recycleItemID string) (*provider.RevertRecycleResult, error) {
	if !fileopswire.ValidID(recycleItemID, false) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"rid[0]": {recycleItemID}}
	_, err := c.fileWrite(ctx, "revertRecycle", "/rb/revert", recycleItemID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RevertRecycleResult{RecycleItemID: recycleItemID, ChannelUsed: provider.ChannelCookie}, nil
}
