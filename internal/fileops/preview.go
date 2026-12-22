package fileops

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/provider"
	"github.com/CosmoGao/115deck/internal/redact"
)

func validName(n string) bool {
	return n != "" && len(n) <= 255 && n != "." && n != ".." && strings.TrimSpace(n) == n && utf8.ValidString(n) &&
		!strings.ContainsAny(n, "/\\") && strings.IndexFunc(n, unicode.IsControl) < 0
}

func validKey(key string) bool {
	return len(key) <= 256 && strings.TrimSpace(key) == key && strings.IndexFunc(key, unicode.IsControl) < 0
}

// 只按批次、账号和明确给出的明细主键查询，禁止拿文件名或大小补配。
func (s *Service) inputs(ctx context.Context, r CreatePlanRequest) ([]ItemInput, error) {
	if r.CompareRunID == "" {
		if len(r.Items) == 0 || len(r.CompareItemIDs) != 0 || r.Action != "" || r.TargetRootCID != "" {
			return nil, ErrInvalid
		}
		return r.Items, nil
	}
	if len(r.Items) > 0 || len(r.CompareItemIDs) == 0 || (r.Action != "" && r.Action != "organize" && r.Action != "recycle") {
		return nil, ErrInvalid
	}
	items := make([]ItemInput, len(r.CompareItemIDs))
	for j, id := range r.CompareItemIDs {
		var path, category string
		in := &items[j]
		err := s.cfg.DB.QueryRowContext(ctx, `SELECT i.remote_file_id,i.rel_path,i.category FROM compare_items i JOIN compare_runs r ON r.id=i.run_id
   WHERE r.status='completed' AND r.account_id=? AND r.id=? AND i.id=?`, r.AccountID, r.CompareRunID, id).Scan(&in.FileID, &path, &category)
		if err != nil {
			return nil, err
		}
		if r.Action == "recycle" {
			if category != "remote_only" {
				return nil, ErrInvalid
			}
			in.Action = "recycle"
		} else {
			if category != "moved_or_renamed" && category != "matched" {
				return nil, ErrInvalid
			}
			in.Action, in.TargetRootCID, in.TargetRelPath = "move_and_rename", r.TargetRootCID, path
		}
	}
	return items, nil
}

type remote struct {
	pin *provider.PinnedChannel
	permission
}

func (r remote) directory(ctx context.Context, cid string) (*provider.FileInfo, error) {
	if !validCID(cid) {
		return nil, ErrInvalid
	}
	f, err := r.pin.GetFileInfo(ctx, cid)
	if err != nil {
		return nil, err
	}
	if f.FileID != cid || !f.IsDir {
		return nil, ErrTargetChanged
	}
	return f, r.scope(f)
}

// 即使首页没有同名项也必须翻到最后一页。分页停滞、重叠或目录变化时拒写。
func (r remote) list(ctx context.Context, cid string) ([]provider.DirEntry, error) {
	var entries []provider.DirEntry
	seen := map[string]bool{}
	var total int64
	for {
		offset := int64(len(entries))
		page, err := r.pin.ListDir(ctx, cid, offset, provider.MaxListDirLimit)
		if err != nil {
			return nil, err
		}
		if page.CID != cid || page.Offset != offset || offset > 0 && total != page.Total {
			return nil, provider.ErrInvalidFileResponse
		}
		total = page.Total
		for _, e := range page.Entries {
			if !validCID(e.FileID) || e.FileID == "0" || seen[e.FileID] || e.Name == "" || e.ParentCID != "" && e.ParentCID != cid {
				return nil, provider.ErrInvalidFileResponse
			}
			seen[e.FileID] = true
			entries = append(entries, e)
		}
		if !page.HasMore && int64(len(entries)) >= total {
			return entries, nil
		}
		if len(page.Entries) == 0 {
			return nil, provider.ErrInvalidFileResponse
		}
	}
}

func named(entries []provider.DirEntry, name string) (*provider.DirEntry, error) {
	var found *provider.DirEntry
	for j := range entries {
		if entries[j].Name != name {
			continue
		}
		if found != nil {
			return nil, ErrTargetExists
		}
		found = &entries[j]
	}
	return found, nil
}

type preview struct {
	remote
	plan     *Plan
	listings map[string][]provider.DirEntry
	dirs     map[string]bool
	sources  map[string]bool
}

func (b *preview) entries(ctx context.Context, cid string) ([]provider.DirEntry, error) {
	if entries, ok := b.listings[cid]; ok {
		return entries, nil
	}
	entries, err := b.list(ctx, cid)
	if err == nil {
		b.listings[cid] = entries
	}
	return entries, err
}

func (b *preview) source(ctx context.Context, i *Item) error {
	if !validCID(i.FileID) || i.FileID == "0" {
		return ErrInvalid
	}
	f, err := b.pin.GetFileInfo(ctx, i.FileID)
	if err != nil {
		return err
	}
	if f.IsDir || f.FileID != i.FileID || f.Size < 0 || f.Name == "" || f.ChecksumAvailable && f.SHA1 == "" {
		return ErrInvalid
	}
	if f.SHA1 != "" {
		if _, e := hex.DecodeString(f.SHA1); e != nil || len(f.SHA1) != 40 {
			return provider.ErrInvalidFileResponse
		}
	}
	if err = b.scope(f); err != nil {
		return err
	}
	i.BeforeName, i.BeforeParentCID, i.BeforeSize = f.Name, f.ParentCID, f.Size
	i.BeforeSHA1, i.ChecksumAvailable = f.SHA1, f.SHA1 != ""
	var parts []string
	for _, node := range f.Ancestors {
		if node.CID != "0" && node.Name != "" {
			parts = append(parts, node.Name)
		}
	}
	i.BeforePathDisplay = strings.Join(append(parts, f.Name), "/")
	b.sources[f.ParentCID] = true
	_, err = b.entries(ctx, i.BeforeParentCID)
	return err
}

// 将两种目标表达归一化。改名只能在原父目录内，单纯移动必须保留原名。
func normalizeTarget(i *Item) error {
	if i.Action == "recycle" {
		if i.TargetRootCID+i.TargetRelPath+i.TargetParentCID+i.TargetName != "" {
			return ErrInvalid
		}
		return nil
	}
	if i.Action == "rename" && i.TargetParentCID == "" && i.TargetRootCID == "" {
		i.TargetParentCID = i.BeforeParentCID
	}
	if i.TargetParentCID != "" {
		if i.TargetRootCID != "" || i.TargetRelPath != "" {
			return ErrInvalid
		}
		i.TargetRootCID = i.TargetParentCID
	}
	if !validCID(i.TargetRootCID) {
		return ErrInvalid
	}
	if i.TargetRelPath == "" {
		if i.Action == "move" && i.TargetName == "" {
			i.TargetName = i.BeforeName
		}
		if !validName(i.TargetName) {
			return ErrInvalid
		}
		i.TargetRelPath = i.TargetName
	}
	parts := strings.Split(i.TargetRelPath, "/")
	if len(parts) > 128 || len(i.TargetRelPath) > 4096 {
		return ErrInvalid
	}
	for _, name := range parts {
		if !validName(name) {
			return ErrInvalid
		}
	}
	name := parts[len(parts)-1]
	if i.TargetName != "" && i.TargetName != name || i.Action == "move" && name != i.BeforeName {
		return ErrInvalid
	}
	i.TargetName = name
	return nil
}

func (b *preview) addDir(root, rel, parent, name string) error {
	if err := b.allow("mkdir"); err != nil {
		return err
	}
	key := root + "/" + rel
	if !b.dirs[key] {
		b.dirs[key] = true
		b.plan.PlannedMkdirs = append(b.plan.PlannedMkdirs, PlanDir{ID: uuid.NewString(), RootCID: root, RelDir: rel, ParentCID: parent, DirName: name, Status: "planned"})
	}
	return nil
}

// 返回以最近已存在目录 CID 为锚点的冲突键，避免不同根 CID 指向同一实际目标。
func (b *preview) target(ctx context.Context, i *Item) (string, error) {
	cid := i.TargetRootCID
	if _, err := b.directory(ctx, cid); err != nil {
		return "", err
	}
	parts := strings.Split(i.TargetRelPath, "/")
	key := cid + "/" + i.TargetRelPath
	for j, name := range parts[:len(parts)-1] {
		if cid != "" {
			entries, err := b.entries(ctx, cid)
			if err != nil {
				return "", err
			}
			e, err := named(entries, name)
			if err != nil || e != nil && !e.IsDir {
				return key, ErrTargetExists
			}
			if e != nil {
				f, err := b.directory(ctx, e.FileID)
				if err != nil {
					return "", err
				}
				if f.Name != name || f.ParentCID != cid {
					return "", ErrTargetChanged
				}
				cid = e.FileID
				key = cid + "/" + strings.Join(parts[j+1:], "/")
				continue
			}
		}
		if i.Action == "rename" {
			return "", ErrInvalid
		}
		if err := b.addDir(i.TargetRootCID, strings.Join(parts[:j+1], "/"), cid, name); err != nil {
			return "", err
		}
		cid = ""
	}
	i.TargetParentCID = cid
	var dst []provider.DirEntry
	if cid != "" {
		var err error
		dst, err = b.entries(ctx, cid)
		if err != nil {
			return "", err
		}
	}
	if i.Action == "rename" && cid != i.BeforeParentCID {
		return "", ErrInvalid
	}
	existing, err := named(dst, i.TargetName)
	if err != nil {
		return key, err
	}
	if i.Action == "mkdir" {
		if existing != nil {
			if !existing.IsDir {
				return key, ErrTargetExists
			}
			i.Status, i.ReasonCode = "skipped", "directory_exists"
			return key, nil
		}
		return key, b.addDir(i.TargetRootCID, i.TargetRelPath, cid, i.TargetName)
	}
	if existing != nil {
		return key, ErrTargetExists
	}
	switch {
	case cid == i.BeforeParentCID:
		if i.Action == "move" || i.BeforeName == i.TargetName {
			return key, ErrTargetExists
		}
		i.Action, i.StepOrder = "rename", "rename"
	case i.BeforeName == i.TargetName:
		i.Action, i.StepOrder = "move", "move"
	default:
		if i.Action != "move_and_rename" {
			return "", ErrInvalid
		}
		i.StepOrder = "move_then_rename"
		if e, err := named(dst, i.BeforeName); e != nil || err != nil {
			i.StepOrder = "rename_then_move"
			if e, err := named(b.listings[i.BeforeParentCID], i.TargetName); e != nil || err != nil {
				i.Status, i.ReasonCode = "needs_manual", "double_name_collision"
			}
		}
	}
	return key, nil
}

func (b *preview) build(ctx context.Context, inputs []ItemInput, ids []int64) error {
	selected := map[string]bool{}
	targets := map[string][]int{}
	p := b.plan
	for j, in := range inputs {
		if in.Action == "mkdir" {
			if in.FileID != "" {
				return ErrInvalid
			}
		} else {
			if selected[in.FileID] {
				return ErrInvalid
			}
			selected[in.FileID] = true
		}
		if in.Action == "recycle" {
			p.HasRecycle = true
			p.RecycleCount++
		}
		i := Item{ItemSpec: ItemSpec{ID: uuid.NewString(), Seq: j + 1, ItemInput: in, IsDir: in.Action == "mkdir"}, StepState: "pending", Status: "planned"}
		if len(ids) > 0 {
			i.CompareItemID = ids[j]
		}
		p.Items = append(p.Items, i)
	}
	if p.HasRecycle {
		if _, err := b.bin(ctx, 0, 1); err != nil {
			return err
		}
	}
	for j := range p.Items {
		i := &p.Items[j]
		if !i.IsDir {
			if err := b.source(ctx, i); err != nil {
				return err
			}
		}
		if err := normalizeTarget(i); err != nil {
			return err
		}
		if i.Action == "recycle" {
			if _, err := b.directory(ctx, i.BeforeParentCID); err != nil {
				return err
			}
			continue
		}
		key, err := b.target(ctx, i)
		if errors.Is(err, ErrTargetExists) {
			i.Status, i.ReasonCode = "skipped", string(ErrTargetExists)
		} else if err != nil {
			return err
		}
		if err = b.allow(i.Action); err != nil {
			return err
		}
		targets[key] = append(targets[key], j)
	}
	// 同一目标的所有写者，以及把文件目标同时用作中间目录的条目，都不能执行。
	conflict := func(j int) { p.Items[j].Status, p.Items[j].ReasonCode = "needs_manual", "batch_duplicate_target" }
	for key, indices := range targets {
		if len(indices) > 1 {
			for _, j := range indices {
				conflict(j)
			}
		}
		for prefix := key; ; {
			n := strings.LastIndexByte(prefix, '/')
			if n < 0 {
				break
			}
			prefix = prefix[:n]
			for _, other := range targets[prefix] {
				if !p.Items[other].IsDir {
					conflict(other)
					for _, j := range indices {
						conflict(j)
					}
				}
			}
		}
	}
	for cid := range b.sources {
		group := PreservedSiblings{ParentCID: cid, Names: []string{}}
		for _, e := range b.listings[cid] {
			if !selected[e.FileID] && !e.IsDir {
				group.Count++
				name := redact.Text(e.Name)
				if !validName(e.Name) {
					name = "[REDACTED]"
				}
				group.Names = append(group.Names, name)
			}
		}
		sort.Strings(group.Names)
		p.PreservedSiblings = append(p.PreservedSiblings, group)
	}
	sort.Slice(p.PreservedSiblings, func(i, j int) bool { return p.PreservedSiblings[i].ParentCID < p.PreservedSiblings[j].ParentCID })
	sort.SliceStable(p.PlannedMkdirs, func(i, j int) bool {
		return strings.Count(p.PlannedMkdirs[i].RelDir, "/") < strings.Count(p.PlannedMkdirs[j].RelDir, "/")
	})
	for j := range p.PlannedMkdirs {
		p.PlannedMkdirs[j].Seq = j + 1
	}
	p.TotalItems, p.PlannedMkdirCount = len(p.Items), len(p.PlannedMkdirs)
	for _, i := range p.Items {
		switch i.Status {
		case "skipped":
			p.SkippedCount++
		case "needs_manual":
			p.NeedsManualCount++
		}
	}
	return nil
}

func (s *Service) CreatePlan(ctx context.Context, a ActorAuth, req CreatePlanRequest) (result *Plan, resultErr error) {
	defer func() { s.auditRejection(ctx, "preview", resultErr) }()
	if !s.cfg.Enabled {
		return nil, ErrFileOpsDisabled
	}
	if !validKey(req.PreviewIdempotencyKey) || req.AccountID == "" {
		return nil, ErrInvalid
	}
	policy, err := s.GetPolicy(ctx, req.AccountID)
	if err != nil {
		return nil, err
	}
	if !a.IsAdmin && !a.CanOrganize && !a.CanRecycle {
		return nil, ErrInsufficientScope
	}
	if !policy.Enabled {
		return nil, ErrPolicyDisabled
	}
	if len(req.Items)+len(req.CompareItemIDs) > policy.MaxBatchItems {
		return nil, ErrorCode("batch_limit_exceeded")
	}
	inputs, err := s.inputs(ctx, req)
	if err != nil {
		return nil, err
	}
	router, err := s.cfg.Accounts.GetRouter(ctx, req.AccountID)
	if err != nil {
		return nil, err
	}
	ch := router.ActiveChannel()
	pin, err := router.PinnedChannel(ch)
	if err != nil {
		return nil, err
	}
	p := &Plan{ID: uuid.NewString(), AccountID: req.AccountID, CompareRunID: req.CompareRunID, ActorKind: a.Kind, ActorID: a.ActorID,
		ChannelPlanned: ch, ChannelCapabilities: pin.Capabilities(), Status: "previewed", PreservedSiblings: []PreservedSiblings{}, PlannedMkdirs: []PlanDir{},
		previewKey: keyHash(req.PreviewIdempotencyKey), inputHash: digest(req)}
	g := permission{a, policy, p.ChannelCapabilities, true}
	for _, in := range inputs {
		// 比对路径解析完成后才能确定实际是仅移动、仅改名还是两步操作。
		if req.CompareRunID != "" && in.Action == "move_and_rename" && (g.allow("move") == nil || g.allow("rename") == nil) {
			continue
		}
		if !slices.Contains(operations, in.Action) {
			return nil, ErrInvalid
		}
		if err = g.allow(in.Action); err != nil {
			return nil, err
		}
	}
	if old, e := s.previousPreview(ctx, p); e != nil || old != nil {
		if old != nil {
			if _, e = s.authorize(ctx, a, old); e != nil {
				return nil, e
			}
		}
		return old, e
	}
	b := preview{remote: remote{pin, g}, plan: p, listings: map[string][]provider.DirEntry{}, dirs: map[string]bool{}, sources: map[string]bool{}}
	if err = b.build(ctx, inputs, req.CompareItemIDs); err != nil {
		return nil, err
	}
	now := s.now()
	p.CreatedAt = now.Format(time.RFC3339Nano)
	p.UpdatedAt = p.CreatedAt
	p.ExpiresAt = now.Add(s.cfg.PlanTTL).Format(time.RFC3339Nano)
	p.PlanDigest = p.digest()
	if err = s.insertPlan(ctx, p); err != nil {
		if old, e := s.previousPreview(ctx, p); old != nil || e != nil {
			return old, e
		}
		return nil, err
	}
	s.publish(p, "plan_updated")
	return p, nil
}
