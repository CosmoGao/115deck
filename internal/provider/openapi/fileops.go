package openapi

import (
	"context"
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
	err := c.doAuthRawRequest(ctx, op, method, c.apiBaseURL+path, query, form, &raw)
	if err != nil {
		return nil, provider.SafeFileOpError(err, provider.ChannelOpenAPI, op)
	}
	return raw, raw.CheckStatus(provider.ChannelOpenAPI, op, mapBusinessError)
}

func (c *Client) GetFileInfo(ctx context.Context, fileID string) (*provider.FileInfo, error) {
	if !fileopswire.ValidID(fileID, true) {
		return nil, provider.ErrInvalidFileID
	}
	raw, err := c.fileRequest(ctx, "getFileInfo", http.MethodGet, "/open/folder/get_info", url.Values{"file_id": {fileID}}, nil)
	if err != nil {
		return nil, err
	}
	return raw.FileInfo(provider.ChannelOpenAPI, fileID, false)
}

func (c *Client) ListRecycleBin(ctx context.Context, offset, limit int64) (*provider.RecycleBinListing, error) {
	page := fileopswire.Page(offset, limit)
	raw, err := c.fileRequest(ctx, "listRecycleBin", http.MethodGet, "/open/rb/list", page, nil)
	if err != nil {
		return nil, err
	}
	return raw.RecycleBin(provider.ChannelOpenAPI, page, mapBusinessError)
}

func (c *Client) fileWrite(ctx context.Context, op, path, id string, form url.Values) (string, error) {
	raw, err := c.fileRequest(ctx, op, http.MethodPost, path, nil, form)
	if err != nil {
		return "", err
	}
	return raw.WriteResult(id, provider.ChannelOpenAPI, op, mapBusinessError)
}

func (c *Client) Rename(ctx context.Context, fileID, newName string) (*provider.RenameResult, error) {
	if err := fileopswire.ValidateRename(fileID, newName); err != nil {
		return nil, err
	}
	form := url.Values{"file_id": {fileID}, "file_name": {newName}}
	_, err := c.fileWrite(ctx, "rename", "/open/ufile/update", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RenameResult{FileID: fileID, Name: newName, ChannelUsed: provider.ChannelOpenAPI}, nil
}

func (c *Client) Move(ctx context.Context, fileID, targetCID string) (*provider.MoveResult, error) {
	if !fileopswire.ValidID(fileID, false) || !fileopswire.ValidID(targetCID, true) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"file_ids": {fileID}, "to_cid": {targetCID}}
	_, err := c.fileWrite(ctx, "move", "/open/ufile/move", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.MoveResult{FileID: fileID, ParentCID: targetCID, ChannelUsed: provider.ChannelOpenAPI}, nil
}

func (c *Client) Recycle(ctx context.Context, fileID, parentCID string) (*provider.RecycleResult, error) {
	if !fileopswire.ValidID(fileID, false) || !fileopswire.ValidID(parentCID, true) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"file_ids": {fileID}, "parent_id": {parentCID}}
	rid, err := c.fileWrite(ctx, "recycle", "/open/ufile/delete", fileID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RecycleResult{FileID: fileID, ParentCID: parentCID, RecycleItemID: rid, ChannelUsed: provider.ChannelOpenAPI}, nil
}

func (c *Client) RevertRecycleBin(ctx context.Context, recycleItemID string) (*provider.RevertRecycleResult, error) {
	if !fileopswire.ValidID(recycleItemID, false) {
		return nil, provider.ErrInvalidFileID
	}
	form := url.Values{"tid": {recycleItemID}}
	_, err := c.fileWrite(ctx, "revertRecycle", "/open/rb/revert", recycleItemID, form)
	if err != nil {
		return nil, err
	}
	return &provider.RevertRecycleResult{RecycleItemID: recycleItemID, ChannelUsed: provider.ChannelOpenAPI}, nil
}
