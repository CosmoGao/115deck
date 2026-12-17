package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
)

// ServiceConfig 配置离线云端查重与空间洞察服务。
type ServiceConfig struct {
	DB    *db.DB
	Clock func() time.Time
}

// Service 基于本地 SQLite remote_tree_cache 与 tree_snapshots 执行完全离线、零流量、只读的云端查重与空间洞察。
// 严守云端只读审计红线：本包绝不依赖 provider.CloudProvider，不提供任何云端删除、移动、覆盖或重命名能力。
type Service struct {
	db  *db.DB
	now func() time.Time
}

// NewService 创建云端查重与空间洞察引擎。
func NewService(cfg ServiceConfig) *Service {
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Service{
		db:  cfg.DB,
		now: clock,
	}
}

// Overview 返回指定账号与子树范围的空间总览、最新完成快照元信息与 SHA-1 重复可回收冗余统计。
func (s *Service) Overview(ctx context.Context, query OverviewQuery) (*Overview, error) {
	ctx, accountID, rootCID, err := s.normalizeBase(ctx, query.AccountID, query.RootCID)
	if err != nil {
		return nil, err
	}
	minSize := query.MinDuplicateSize
	if minSize <= 0 {
		minSize = 1
	}

	tree, err := loadScopeTree(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}
	meta, err := loadLatestCompletedSnapshot(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}

	groups := computeDuplicateGroups(tree.Files, minSize, "")
	var (
		dupFiles    int64
		reclaimable int64
	)
	for _, g := range groups {
		dupFiles += int64(g.CopyCount)
		reclaimable += g.ReclaimableBytes
	}

	return &Overview{
		AccountID:          accountID,
		RootCID:            rootCID,
		SnapshotID:         meta.SnapshotID,
		SnapshotFinishedAt: meta.SnapshotFinishedAt,
		StrategyUsed:       meta.StrategyUsed,
		ChannelUsed:        meta.ChannelUsed,
		TotalFiles:         int64(len(tree.Files)),
		TotalDirs:          int64(len(tree.Dirs)),
		TotalBytes:         tree.TotalSize,
		DuplicateGroups:    int64(len(groups)),
		DuplicateFiles:     dupFiles,
		ReclaimableBytes:   reclaimable,
	}, nil
}

// ListDuplicates 按 SHA-1 聚合重复文件分组（默认排除 0 字节文件），支持关键词筛选、最小体积与分页。
func (s *Service) ListDuplicates(ctx context.Context, query DuplicatesQuery) (*DuplicatesPage, error) {
	ctx, accountID, rootCID, err := s.normalizeBase(ctx, query.AccountID, query.RootCID)
	if err != nil {
		return nil, err
	}
	minSize := query.MinSize
	if minSize <= 0 {
		minSize = 1
	}
	page := query.Page
	if page <= 0 {
		page = 1
	}
	pageSize := query.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 200 {
		pageSize = 200
	}

	tree, err := loadScopeTree(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}

	allGroups := computeDuplicateGroups(tree.Files, minSize, query.Search)
	var totalReclaimable int64
	for _, g := range allGroups {
		totalReclaimable += g.ReclaimableBytes
	}

	totalGroups := int64(len(allGroups))
	start := (page - 1) * pageSize
	if start >= len(allGroups) {
		return &DuplicatesPage{
			Groups:                []DuplicateGroup{},
			TotalGroups:           totalGroups,
			TotalReclaimableBytes: totalReclaimable,
			Page:                  page,
			PageSize:              pageSize,
		}, nil
	}
	end := start + pageSize
	if end > len(allGroups) {
		end = len(allGroups)
	}

	return &DuplicatesPage{
		Groups:                allGroups[start:end],
		TotalGroups:           totalGroups,
		TotalReclaimableBytes: totalReclaimable,
		Page:                  page,
		PageSize:              pageSize,
	}, nil
}

type dirAgg struct {
	totalBytes  int64
	directBytes int64
	fileCount   int64
	dirCount    int64
}

// TopDirs 递归自底向上汇总目录容量并返回 Top-N，支持 parent_cid 逐层下钻与 max_depth (1..5) 控制。
func (s *Service) TopDirs(ctx context.Context, query TopDirsQuery) (*TopDirsResult, error) {
	ctx, accountID, rootCID, err := s.normalizeBase(ctx, query.AccountID, query.RootCID)
	if err != nil {
		return nil, err
	}
	parentCID := strings.TrimSpace(query.ParentCID)
	if parentCID == "" {
		parentCID = rootCID
	}
	maxDepth := query.MaxDepth
	if maxDepth <= 0 {
		maxDepth = 2
	}
	if maxDepth > 5 {
		maxDepth = 5
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	tree, err := loadScopeTree(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}

	// 自底向上计算每个目录节点的子树容量、直属容量、文件数与子目录数。
	aggByDir := make(map[string]dirAgg, len(tree.Dirs))
	computed := make(map[string]bool, len(tree.Dirs))

	var computeDir func(dirID string) dirAgg
	computeDir = func(dirID string) dirAgg {
		if computed[dirID] {
			return aggByDir[dirID]
		}
		computed[dirID] = true // 提前占位防环
		var agg dirAgg
		for _, child := range tree.Children[dirID] {
			if child.IsDir {
				sub := computeDir(child.FileID)
				agg.totalBytes += sub.totalBytes
				agg.fileCount += sub.fileCount
				agg.dirCount += 1 + sub.dirCount
			} else {
				agg.directBytes += child.Size
				agg.totalBytes += child.Size
				agg.fileCount++
			}
		}
		aggByDir[dirID] = agg
		return agg
	}
	for _, d := range tree.Dirs {
		computeDir(d.FileID)
	}

	result := &TopDirsResult{
		AccountID:       accountID,
		RootCID:         rootCID,
		ParentCID:       parentCID,
		ScopeTotalBytes: tree.TotalSize,
		MaxDepth:        maxDepth,
		Limit:           limit,
		Dirs:            []DirUsage{},
	}

	if parentCID == rootCID {
		result.ParentRelPath = ""
		result.ParentTotalBytes = tree.TotalSize
	} else {
		pNode, ok := tree.DirByID[parentCID]
		if !ok {
			// 下钻目标不在 root_cid 范围内，返回空结果且绝不越界读取。
			return result, nil
		}
		result.ParentRelPath = pNode.RelPath
		result.ParentTotalBytes = aggByDir[parentCID].totalBytes
	}

	// 从 parentCID 出发收集相对深度 1..maxDepth 的全部目录。
	candidates := make([]DirUsage, 0)
	var collect func(currParent string, depth int)
	collect = func(currParent string, depth int) {
		if depth > maxDepth {
			return
		}
		for _, child := range tree.Children[currParent] {
			if !child.IsDir {
				continue
			}
			agg := aggByDir[child.FileID]
			candidates = append(candidates, DirUsage{
				FileID:      child.FileID,
				ParentCID:   child.ParentCID,
				Name:        child.Name,
				RelPath:     child.RelPath,
				Depth:       depth,
				TotalBytes:  agg.totalBytes,
				DirectBytes: agg.directBytes,
				FileCount:   agg.fileCount,
				DirCount:    agg.dirCount,
				ShareRatio:  safeRatio(agg.totalBytes, tree.TotalSize),
			})
			if depth < maxDepth {
				collect(child.FileID, depth+1)
			}
		}
	}
	collect(parentCID, 1)

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].TotalBytes != candidates[j].TotalBytes {
			return candidates[i].TotalBytes > candidates[j].TotalBytes
		}
		if candidates[i].RelPath != candidates[j].RelPath {
			return candidates[i].RelPath < candidates[j].RelPath
		}
		return candidates[i].FileID < candidates[j].FileID
	})

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	result.Dirs = candidates
	return result, nil
}

// TypeBreakdown 统计 7 大文件类别与 Top-N 扩展名的文件数及容量占比。
func (s *Service) TypeBreakdown(ctx context.Context, query TypeBreakdownQuery) (*TypeBreakdownResult, error) {
	ctx, accountID, rootCID, err := s.normalizeBase(ctx, query.AccountID, query.RootCID)
	if err != nil {
		return nil, err
	}
	extLimit := query.ExtLimit
	if extLimit <= 0 {
		extLimit = 20
	}
	if extLimit > 100 {
		extLimit = 100
	}

	tree, err := loadScopeTree(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}

	catMap := make(map[string]*CategoryUsage, len(canonicalCategories))
	for _, cat := range canonicalCategories {
		catMap[cat] = &CategoryUsage{Category: cat}
	}
	extMap := make(map[string]*ExtensionUsage)

	for _, f := range tree.Files {
		ext, cat := ClassifyExtension(f.Name)
		c := catMap[cat]
		c.FileCount++
		c.TotalBytes += f.Size

		eu, ok := extMap[ext]
		if !ok {
			eu = &ExtensionUsage{Ext: ext, Category: cat}
			extMap[ext] = eu
		}
		eu.FileCount++
		eu.TotalBytes += f.Size
	}

	categories := make([]CategoryUsage, 0, len(canonicalCategories))
	for _, cat := range canonicalCategories {
		c := catMap[cat]
		c.ShareRatio = safeRatio(c.TotalBytes, tree.TotalSize)
		categories = append(categories, *c)
	}
	sort.Slice(categories, func(i, j int) bool {
		if categories[i].TotalBytes != categories[j].TotalBytes {
			return categories[i].TotalBytes > categories[j].TotalBytes
		}
		if categories[i].FileCount != categories[j].FileCount {
			return categories[i].FileCount > categories[j].FileCount
		}
		return categoryOrder[categories[i].Category] < categoryOrder[categories[j].Category]
	})

	extensions := make([]ExtensionUsage, 0, len(extMap))
	for _, eu := range extMap {
		eu.ShareRatio = safeRatio(eu.TotalBytes, tree.TotalSize)
		extensions = append(extensions, *eu)
	}
	sort.Slice(extensions, func(i, j int) bool {
		if extensions[i].TotalBytes != extensions[j].TotalBytes {
			return extensions[i].TotalBytes > extensions[j].TotalBytes
		}
		if extensions[i].FileCount != extensions[j].FileCount {
			return extensions[i].FileCount > extensions[j].FileCount
		}
		return extensions[i].Ext < extensions[j].Ext
	})
	if len(extensions) > extLimit {
		extensions = extensions[:extLimit]
	}

	return &TypeBreakdownResult{
		AccountID:  accountID,
		RootCID:    rootCID,
		TotalFiles: int64(len(tree.Files)),
		TotalBytes: tree.TotalSize,
		Categories: categories,
		Extensions: extensions,
	}, nil
}

// TemperatureBreakdown 基于 remote_updated_at 与可注入参考时钟将文件划入 6 档有序冷热时间桶。
func (s *Service) TemperatureBreakdown(ctx context.Context, query TemperatureQuery) (*TemperatureBreakdownResult, error) {
	ctx, accountID, rootCID, err := s.normalizeBase(ctx, query.AccountID, query.RootCID)
	if err != nil {
		return nil, err
	}
	refNow := query.Now
	if refNow.IsZero() {
		refNow = s.now()
	}
	refNow = refNow.UTC()

	tree, err := loadScopeTree(ctx, s.db, accountID, rootCID)
	if err != nil {
		return nil, err
	}

	buckets := make([]TemperatureBucket, len(orderedTempBuckets))
	idxByBucket := make(map[string]int, len(orderedTempBuckets))
	for i, def := range orderedTempBuckets {
		buckets[i] = TemperatureBucket{
			Bucket: def.bucket,
			Label:  def.label,
		}
		idxByBucket[def.bucket] = i
	}

	for _, f := range tree.Files {
		bKey := ClassifyTemperature(f.RemoteUpdatedAt, refNow)
		idx := idxByBucket[bKey]
		buckets[idx].FileCount++
		buckets[idx].TotalBytes += f.Size
	}

	for i := range buckets {
		buckets[i].ShareRatio = safeRatio(buckets[i].TotalBytes, tree.TotalSize)
	}

	return &TemperatureBreakdownResult{
		AccountID:   accountID,
		RootCID:     rootCID,
		ReferenceAt: refNow,
		TotalFiles:  int64(len(tree.Files)),
		TotalBytes:  tree.TotalSize,
		Buckets:     buckets,
	}, nil
}

func (s *Service) normalizeBase(ctx context.Context, rawAccountID, rawRootCID string) (context.Context, string, string, error) {
	if s.db == nil {
		return ctx, "", "", fmt.Errorf("database is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	accountID := strings.TrimSpace(rawAccountID)
	if accountID == "" {
		return ctx, "", "", fmt.Errorf("%w: account_id is required", ErrInvalidInput)
	}
	rootCID := strings.TrimSpace(rawRootCID)
	if rootCID == "" {
		rootCID = "0"
	}
	return ctx, accountID, rootCID, nil
}

func computeDuplicateGroups(files []*resolvedNode, minSize int64, search string) []DuplicateGroup {
	bySHA1 := make(map[string][]*resolvedNode)
	for _, f := range files {
		if f.IsDir || f.SHA1 == "" || f.Size < minSize {
			continue
		}
		bySHA1[f.SHA1] = append(bySHA1[f.SHA1], f)
	}

	searchLower := strings.ToLower(strings.TrimSpace(search))
	groups := make([]DuplicateGroup, 0)

	for sha1Hex, nodes := range bySHA1 {
		if len(nodes) < 2 {
			continue
		}

		sort.Slice(nodes, func(i, j int) bool {
			if nodes[i].RelPath != nodes[j].RelPath {
				return nodes[i].RelPath < nodes[j].RelPath
			}
			return nodes[i].FileID < nodes[j].FileID
		})

		if searchLower != "" {
			matched := false
			for _, n := range nodes {
				if strings.Contains(strings.ToLower(n.Name), searchLower) ||
					strings.Contains(strings.ToLower(n.RelPath), searchLower) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		copies := make([]DuplicateCopy, 0, len(nodes))
		var (
			totalSize int64
			maxSize   int64
		)
		for _, n := range nodes {
			totalSize += n.Size
			if n.Size > maxSize {
				maxSize = n.Size
			}
			copies = append(copies, DuplicateCopy{
				FileID:          n.FileID,
				Name:            n.Name,
				RelPath:         n.RelPath,
				ParentCID:       n.ParentCID,
				PickCode:        n.PickCode,
				RemoteUpdatedAt: n.RemoteUpdatedAt,
			})
		}

		reclaimable := totalSize - maxSize
		if reclaimable < 0 {
			reclaimable = 0
		}

		groups = append(groups, DuplicateGroup{
			SHA1:             sha1Hex,
			FileSize:         nodes[0].Size,
			CopyCount:        len(copies),
			ReclaimableBytes: reclaimable,
			Copies:           copies,
		})
	}

	sort.Slice(groups, func(i, j int) bool {
		if groups[i].ReclaimableBytes != groups[j].ReclaimableBytes {
			return groups[i].ReclaimableBytes > groups[j].ReclaimableBytes
		}
		if groups[i].CopyCount != groups[j].CopyCount {
			return groups[i].CopyCount > groups[j].CopyCount
		}
		return groups[i].SHA1 < groups[j].SHA1
	})
	return groups
}

func safeRatio(part, total int64) float64 {
	if total <= 0 || part <= 0 {
		return 0
	}
	return float64(part) / float64(total)
}
