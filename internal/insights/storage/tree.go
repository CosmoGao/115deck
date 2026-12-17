package storage

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

type cacheNode struct {
	FileID          string
	ParentCID       string
	Name            string
	IsDir           bool
	Size            int64
	SHA1            string
	PickCode        string
	RemoteUpdatedAt *time.Time
	RawRelPath      string
}

type resolvedNode struct {
	FileID          string
	ParentCID       string
	Name            string
	RelPath         string
	IsDir           bool
	Size            int64
	SHA1            string
	PickCode        string
	RemoteUpdatedAt *time.Time
}

type scopeTree struct {
	RootCID   string
	Nodes     []*resolvedNode
	Files     []*resolvedNode
	Dirs      []*resolvedNode
	DirByID   map[string]*resolvedNode
	Children  map[string][]*resolvedNode // parent_cid -> resolved direct children inside scope
	TotalSize int64
}

type snapshotMeta struct {
	SnapshotID         string
	SnapshotFinishedAt *time.Time
	StrategyUsed       string
	ChannelUsed        string
}

// loadScopeTree 一次性从 SQLite remote_tree_cache 读取指定账号缓存并按 rootCID 构建防环子树，
// 自动兼容 rel_path 缺失的历史记录（通过 parent_cid 链路回溯完整相对路径）。
func loadScopeTree(ctx context.Context, d *db.DB, accountID, rootCID string) (*scopeTree, error) {
	rows, err := d.QueryContext(ctx, `
		SELECT file_id, parent_cid, name, is_dir, size, sha1, pick_code, remote_updated_at, rel_path
		FROM remote_tree_cache
		WHERE account_id = ?`, accountID)
	if err != nil {
		return nil, fmt.Errorf("query remote_tree_cache: %w", err)
	}
	defer func() { _ = rows.Close() }()

	byID := make(map[string]*cacheNode)
	rawChildren := make(map[string][]*cacheNode)
	for rows.Next() {
		var (
			n           cacheNode
			isDirInt    int
			updatedNull sql.NullString
		)
		if err := rows.Scan(
			&n.FileID,
			&n.ParentCID,
			&n.Name,
			&isDirInt,
			&n.Size,
			&n.SHA1,
			&n.PickCode,
			&updatedNull,
			&n.RawRelPath,
		); err != nil {
			return nil, fmt.Errorf("scan remote_tree_cache row: %w", err)
		}
		n.IsDir = isDirInt == 1
		if n.Size < 0 {
			n.Size = 0
		}
		n.SHA1 = strings.ToUpper(strings.TrimSpace(n.SHA1))
		if strings.TrimSpace(n.ParentCID) == "" {
			n.ParentCID = "0"
		}
		if updatedNull.Valid {
			if t := parseRemoteTime(updatedNull.String); !t.IsZero() {
				tt := t
				n.RemoteUpdatedAt = &tt
			}
		}
		nodeCopy := n
		byID[nodeCopy.FileID] = &nodeCopy
		rawChildren[nodeCopy.ParentCID] = append(rawChildren[nodeCopy.ParentCID], &nodeCopy)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate remote_tree_cache: %w", err)
	}

	for pid := range rawChildren {
		sort.Slice(rawChildren[pid], func(i, j int) bool {
			if rawChildren[pid][i].Name != rawChildren[pid][j].Name {
				return rawChildren[pid][i].Name < rawChildren[pid][j].Name
			}
			return rawChildren[pid][i].FileID < rawChildren[pid][j].FileID
		})
	}

	tree := &scopeTree{
		RootCID:  rootCID,
		DirByID:  make(map[string]*resolvedNode),
		Children: make(map[string][]*resolvedNode),
	}

	visited := make(map[string]struct{}, len(byID)+1)
	if rootCID != "0" {
		visited[rootCID] = struct{}{}
	}

	var walk func(n *cacheNode, parentKey, parentRel string)
	walk = func(n *cacheNode, parentKey, parentRel string) {
		if _, seen := visited[n.FileID]; seen {
			return
		}
		visited[n.FileID] = struct{}{}

		rel := joinRelPath(parentRel, n.Name)
		rn := &resolvedNode{
			FileID:          n.FileID,
			ParentCID:       n.ParentCID,
			Name:            n.Name,
			RelPath:         rel,
			IsDir:           n.IsDir,
			Size:            n.Size,
			SHA1:            n.SHA1,
			PickCode:        n.PickCode,
			RemoteUpdatedAt: n.RemoteUpdatedAt,
		}
		tree.Nodes = append(tree.Nodes, rn)
		tree.Children[parentKey] = append(tree.Children[parentKey], rn)
		if rn.IsDir {
			tree.Dirs = append(tree.Dirs, rn)
			tree.DirByID[rn.FileID] = rn
			for _, child := range rawChildren[n.FileID] {
				walk(child, n.FileID, rel)
			}
		} else {
			tree.Files = append(tree.Files, rn)
			tree.TotalSize += rn.Size
		}
	}

	for _, top := range rawChildren[rootCID] {
		walk(top, rootCID, "")
	}

	// 全盘统计（rootCID == "0"）兼容 v0.1 局部同步缓存（其父目录未入库、仅有子节点在表内）。
	if rootCID == "0" {
		orphans := make([]*cacheNode, 0)
		for _, n := range byID {
			if _, seen := visited[n.FileID]; seen {
				continue
			}
			if _, hasParent := byID[n.ParentCID]; !hasParent && n.ParentCID != "0" {
				orphans = append(orphans, n)
			}
		}
		sort.Slice(orphans, func(i, j int) bool {
			return orphans[i].FileID < orphans[j].FileID
		})
		for _, root := range orphans {
			parentRel := ""
			if cleaned := strings.TrimPrefix(strings.ReplaceAll(root.RawRelPath, "\\", "/"), "/"); cleaned != "" {
				if idx := strings.LastIndexByte(cleaned, '/'); idx >= 0 {
					parentRel = cleaned[:idx]
				}
			}
			walk(root, rootCID, parentRel)
		}
	}

	return tree, nil
}

func loadLatestCompletedSnapshot(ctx context.Context, d *db.DB, accountID, rootCID string) (snapshotMeta, error) {
	var (
		meta         snapshotMeta
		finishedNull sql.NullString
	)
	err := d.QueryRowContext(ctx, `
		SELECT id, strategy_used, channel_used, finished_at
		FROM tree_snapshots
		WHERE account_id = ? AND status = 'completed' AND (root_cid = ? OR root_cid = '0')
		ORDER BY CASE WHEN root_cid = ? THEN 0 ELSE 1 END, finished_at DESC, updated_at DESC
		LIMIT 1`, accountID, rootCID, rootCID).Scan(
		&meta.SnapshotID,
		&meta.StrategyUsed,
		&meta.ChannelUsed,
		&finishedNull,
	)
	if err == sql.ErrNoRows {
		return snapshotMeta{}, nil
	}
	if err != nil {
		return snapshotMeta{}, fmt.Errorf("query latest completed tree_snapshot: %w", err)
	}
	if finishedNull.Valid {
		if t := parseRemoteTime(finishedNull.String); !t.IsZero() {
			tt := t
			meta.SnapshotFinishedAt = &tt
		}
	}
	return meta, nil
}

func joinRelPath(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return strings.TrimSuffix(parent, "/") + "/" + name
}

func parseRemoteTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			if t.Unix() <= 0 {
				return time.Time{}
			}
			return t.UTC()
		}
	}
	// 兼容纯 Unix 秒时间戳字符串。
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil && secs > 0 {
		return time.Unix(secs, 0).UTC()
	}
	return time.Time{}
}
