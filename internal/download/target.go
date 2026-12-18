package download

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// 进程已有数据卷独占锁。这里只在登记和释放时持有互斥锁，等待同一目标时可以暂停、取消或停机。
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

func (l *keyedLocks) acquire(ctx context.Context, key string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		l.mu.Lock()
		if l.held == nil {
			l.held = make(map[string]chan struct{})
		}
		done := l.held[key]
		if done == nil {
			done = make(chan struct{})
			l.held[key] = done
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.held, key)
				close(done)
				l.mu.Unlock()
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

// 目录内的合法符号链接也可能指向同一个目标。锁和断点按真实父目录归一化，
// 成品相对路径仍按用户指定的目录展示。尚不存在的目录由 canonicalizePath 补齐。
func resolveDestination(ctx context.Context, guard *PathGuard, subdir, rel string) (*ResolvedTarget, error) {
	t, err := guard.ResolveTarget(ctx, subdir, rel)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(strings.ToLower(t.FinalRelPath), PartFileSuffix) {
		return nil, fmt.Errorf("%w: reserved part suffix", ErrPathIsolationViolation)
	}
	part, err := canonicalPartPath(t.BaseDir, t.PartRelPath, nil)
	if err != nil {
		return nil, err
	}
	t.PartRelPath = part
	t.PartAbsPath = filepath.Join(t.BaseDir, filepath.FromSlash(part))
	t.FinalAbsPath = strings.TrimSuffix(t.PartAbsPath, PartFileSuffix)
	return t, nil
}

// 分片路径来自磁盘或数据库，不能像表单输入一样修剪。原名和解析别名后的实际名称
// 都必须能原样通过 PathGuard 的相对路径校验，否则登记、恢复和清理可能指向不同文件。
func validatePartPath(part string) error {
	clean, err := ValidateRelPath(part)
	if err != nil {
		return err
	}
	if clean != part || !strings.HasSuffix(part, PartFileSuffix) {
		return fmt.Errorf("%w: checkpoint path must be preserved exactly", ErrPathIsolationViolation)
	}
	return nil
}

func canonicalPartPath(base, part string, dirs map[string]string) (string, error) {
	if err := validatePartPath(part); err != nil {
		return "", err
	}
	dir := path.Dir(part)
	if dir == "." {
		return part, nil
	}
	parent, ok := dirs[dir]
	if !ok {
		real, err := canonicalizePath(filepath.Join(base, filepath.FromSlash(dir)))
		if err != nil || !isWithinBase(real, base) {
			return "", fmt.Errorf("%w: cannot resolve checkpoint directory", ErrPathIsolationViolation)
		}
		rel, err := filepath.Rel(base, real)
		if err != nil {
			return "", ErrPathIsolationViolation
		}
		parent = filepath.ToSlash(rel)
		if dirs != nil {
			dirs[dir] = parent
		}
	}
	if parent == dir {
		return part, nil
	}
	resolved := path.Join(parent, path.Base(part))
	if err := validatePartPath(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// 重叠任务的断点仍在同目录。双后缀不会与任何合法成品的默认分片名重合。
func privatePartPath(partRel, itemID string) string {
	return path.Join(path.Dir(partRel), "."+itemID+PartFileSuffix+PartFileSuffix)
}

// 尚未完成的分片由 download_items 持久占用。只读未完成项，按目录缓存旧版记录里的
// 符号链接别名。这里仅计算归属，实际读写和删除必须再次通过 PathGuard。
type partClaim struct {
	id, original, rel string
	shared            bool
	pathErr           error
}

func partClaims(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, base, taskID string) ([]partClaim, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, task_id, part_rel_path FROM download_items
		WHERE status IN ('pending','downloading','verifying','paused','failed','cancelled')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dirs := make(map[string]string)
	occupied := make(map[string]bool)
	var own []partClaim
	for rows.Next() {
		var id, task, part string
		if err := rows.Scan(&id, &task, &part); err != nil {
			return nil, err
		}
		rel, pathErr := canonicalPartPath(base, part, dirs)
		if task == taskID {
			own = append(own, partClaim{id: id, original: part, rel: rel, pathErr: pathErr})
		} else if pathErr == nil {
			occupied[strings.ToLower(rel)] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, part := range own {
		if part.pathErr != nil {
			continue
		}
		key := strings.ToLower(part.rel)
		own[i].shared = occupied[key]
		occupied[key] = true
	}
	return own, nil
}

// 在创建或恢复的 BEGIN IMMEDIATE 事务内分配分片。若旧任务共用同一断点，
// 保留原件给其他任务，本次使用独立分片，从零开始并清除旧的 If-Range。
func separateSharedParts(ctx context.Context, conn *sql.Conn, base, taskID string) error {
	claims, err := partClaims(ctx, conn, base, taskID)
	if err != nil {
		return err
	}
	for _, part := range claims {
		if part.pathErr != nil {
			return part.pathErr
		}
		if !part.shared && part.rel == part.original {
			continue
		}
		rel := part.rel
		if part.shared {
			rel = privatePartPath(rel, part.id)
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE download_items SET part_rel_path = ?,
				downloaded_bytes = CASE WHEN ? THEN 0 ELSE downloaded_bytes END,
				etag = CASE WHEN ? THEN '' ELSE etag END
			WHERE id = ? AND status = 'pending'`, rel, part.shared, part.shared, part.id); err != nil {
			return err
		}
	}
	return nil
}

// 每次复检都必须仍指向上锁时的目标。分片只接受默认路径或由本项 ID 派生的同目录路径。
func (d *Downloader) recheckTarget(ctx context.Context, req DownloadRequest, locked string) (*ResolvedTarget, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t, err := resolveDestination(ctx, d.pathGuard, req.DestSubdir, req.RelPath)
	if err != nil {
		return nil, err
	}
	if t.FinalAbsPath != locked {
		return nil, fmt.Errorf("%w: download target changed", ErrPathIsolationViolation)
	}
	if (req.itemID == "" && req.partRelPath == "") || req.partRelPath == t.PartRelPath {
		return t, nil
	}
	if req.itemID == "" || req.partRelPath != privatePartPath(t.PartRelPath, req.itemID) {
		return nil, fmt.Errorf("%w: unexpected checkpoint path", ErrPathIsolationViolation)
	}
	part, err := d.pathGuard.ResolveExistingPartForCleanup(ctx, req.partRelPath)
	if err != nil {
		return nil, err
	}
	if filepath.Dir(part) != filepath.Dir(t.FinalAbsPath) {
		return nil, ErrPathIsolationViolation
	}
	t.PartRelPath, t.PartAbsPath = req.partRelPath, part
	return t, nil
}
