package cookie

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopshttp"
	"github.com/CosmoGao/115deck/internal/provider/internal/fileopswire"
)

var (
	_ provider.FileInfoProvider     = (*Client)(nil)
	_ provider.CloudFileMutator     = (*Client)(nil)
	_ provider.CloudRecycleProvider = (*Client)(nil)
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
	raw, err := c.fileRequest(ctx, "getFileInfo", http.MethodGet, "/files/get_info", url.Values{"file_id": {fileID}}, nil)
	if err == nil {
		var info *provider.FileInfo
		info, err = raw.FileInfo(provider.ChannelCookie, fileID, false, mapCookieBusinessError)
		if err == nil {
			return info, nil
		}
	}
	// 仅在文件查询明确未命中时查目录，绝不对认证、风控或解码异常追加请求。
	if !errors.Is(err, provider.ErrNotFound) {
		return nil, err
	}
	if err := fileopshttp.WaitExtra(ctx); err != nil {
		return nil, err
	}
	raw, err = c.fileRequest(ctx, "getCategory", http.MethodGet, "/category/get", url.Values{"cid": {fileID}}, nil)
	if err != nil {
		return nil, err
	}
	return raw.FileInfo(provider.ChannelCookie, fileID, true, mapCookieBusinessError)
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
	return raw.WriteResult(id, provider.ChannelCookie, op, mapCookieBusinessError)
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
