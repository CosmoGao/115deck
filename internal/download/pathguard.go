package download

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/CosmoGao/115deck/internal/db"
	syncmod "github.com/CosmoGao/115deck/internal/modules/sync"
)

// PathGuardConfig 配置独立下载卷物理路径隔离守卫。
type PathGuardConfig struct {
	DownloadDir    string
	DataDir        string
	DB             *db.DB
	CheckMountFunc func(path string) syncmod.MountCheckResult
	ExtraForbidden []string
}

// PathGuard 强制执行独立 /downloads 物理路径隔离红线：
//  1. 仅当显式配置 DECK_DOWNLOAD_DIR 且非只读挂载时才允许下载落盘；
//  2. 动态收集系统禁区（/sources、/data、DataDir）与 SQLite 中全部已配置 local_root，
//     对任何双向重叠（相等、嵌套于禁区、或包含禁区）一律拒绝返回 ErrPathIsolationViolation；
//  3. 严格拒绝相对路径中的绝对路径、.. 穿越、NUL 字节、Windows 盘符前缀与逐段 os.Lstat 检测出的符号链接逃逸；
//  4. 在任务创建、写 .115deck.part 前与最终原子落盘前多点校验，防御 TOCTOU 符号链接替换攻击。
type PathGuard struct {
	downloadDir    string
	dataDir        string
	db             *db.DB
	checkMount     func(path string) syncmod.MountCheckResult
	extraForbidden []string
}

// NewPathGuard 创建物理路径隔离守卫。
func NewPathGuard(cfg PathGuardConfig) *PathGuard {
	checkMount := cfg.CheckMountFunc
	if checkMount == nil {
		checkMount = syncmod.CheckSourceMount
	}
	extra := make([]string, 0, len(cfg.ExtraForbidden))
	for _, p := range cfg.ExtraForbidden {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			extra = append(extra, trimmed)
		}
	}
	return &PathGuard{
		downloadDir:    strings.TrimSpace(cfg.DownloadDir),
		dataDir:        strings.TrimSpace(cfg.DataDir),
		db:             cfg.DB,
		checkMount:     checkMount,
		extraForbidden: extra,
	}
}

// InspectStorage 以零写入方式检查 DECK_DOWNLOAD_DIR 的启用态、挂载态与物理隔离状态。
// 返回体中绝不暴露宿主机绝对路径。
func (g *PathGuard) InspectStorage(ctx context.Context) StorageStatus {
	if g == nil || strings.TrimSpace(g.downloadDir) == "" {
		return StorageStatus{
			Configured:  false,
			Enabled:     false,
			Isolated:    true,
			MountStatus: "",
			Reason:      ErrDownloadDirNotConfigured.Error(),
		}
	}

	raw := strings.TrimSpace(g.downloadDir)
	if !filepath.IsAbs(raw) || hasWindowsDrivePrefix(raw) || strings.ContainsRune(raw, 0) {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: "unknown",
			Reason:      "DECK_DOWNLOAD_DIR must be a valid absolute path",
		}
	}

	// 即使目标目录尚未挂载或不存在，先做词法/规范化禁区重叠预检，优先暴露隔离违例。
	baseCanon, canonErr := canonicalizePath(raw)
	if canonErr != nil {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: "unknown",
			Reason:      "failed to canonicalize download directory path",
		}
	}
	forbidden, forbErr := g.collectForbiddenRoots(ctx)
	if forbErr != nil {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: "unknown",
			Reason:      "failed to verify path isolation against configured roots",
		}
	}
	if overlapped, label := checkOverlapWithForbidden(raw, baseCanon, forbidden); overlapped {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: "unknown",
			Reason:      fmt.Sprintf("download directory overlaps with forbidden boundary (%s)", label),
		}
	}

	mountRes := g.checkMount(raw)
	mountStatus := normalizeMountStatus(mountRes.Status)
	if !mountRes.Exists {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    true,
			MountStatus: "unknown",
			Reason:      "download directory does not exist or is inaccessible",
		}
	}
	if !mountRes.IsDir {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    true,
			MountStatus: "unknown",
			Reason:      "download path is not a directory",
		}
	}

	// 目录实际存在后，再以真实 EvalSymlinks 结果做二次隔离复检。
	realBase, realErr := filepath.EvalSymlinks(raw)
	if realErr != nil {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: mountStatus,
			Reason:      "failed to resolve download directory symlinks",
		}
	}
	realBase = filepath.Clean(realBase)
	if overlapped, label := checkOverlapWithForbidden(raw, realBase, forbidden); overlapped {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    false,
			MountStatus: mountStatus,
			Reason:      fmt.Sprintf("download directory overlaps with forbidden boundary (%s)", label),
		}
	}

	if mountRes.ReadOnly || mountStatus == "ro" {
		return StorageStatus{
			Configured:  true,
			Enabled:     false,
			Isolated:    true,
			MountStatus: "ro",
			Reason:      "download directory is mounted read-only (ro)",
		}
	}

	return StorageStatus{
		Configured:  true,
		Enabled:     true,
		Isolated:    true,
		MountStatus: mountStatus,
	}
}

// ValidateBase 校验独立下载目录已配置、存在、可写且与全部禁区物理隔离，返回其规范化真实根路径。
func (g *PathGuard) ValidateBase(ctx context.Context) (string, error) {
	if g == nil || strings.TrimSpace(g.downloadDir) == "" {
		return "", ErrDownloadDirNotConfigured
	}
	raw := strings.TrimSpace(g.downloadDir)
	if !filepath.IsAbs(raw) || hasWindowsDrivePrefix(raw) || strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: DECK_DOWNLOAD_DIR must be a valid absolute path", ErrPathIsolationViolation)
	}

	baseCanon, err := canonicalizePath(raw)
	if err != nil {
		return "", fmt.Errorf("%w: cannot resolve download directory", ErrPathIsolationViolation)
	}
	forbidden, err := g.collectForbiddenRoots(ctx)
	if err != nil {
		return "", fmt.Errorf("load forbidden isolation roots: %w", err)
	}
	if overlapped, label := checkOverlapWithForbidden(raw, baseCanon, forbidden); overlapped {
		return "", fmt.Errorf("%w: download directory overlaps with %s", ErrPathIsolationViolation, label)
	}

	mountRes := g.checkMount(raw)
	if !mountRes.Exists || !mountRes.IsDir {
		return "", fmt.Errorf("%w: download directory is missing or not a directory", ErrDownloadDirUnavailable)
	}

	realBase, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", fmt.Errorf("%w: failed to resolve download directory", ErrPathIsolationViolation)
	}
	realBase = filepath.Clean(realBase)
	if overlapped, label := checkOverlapWithForbidden(raw, realBase, forbidden); overlapped {
		return "", fmt.Errorf("%w: download directory overlaps with %s", ErrPathIsolationViolation, label)
	}

	mountStatus := normalizeMountStatus(mountRes.Status)
	if mountRes.ReadOnly || mountStatus == "ro" {
		return "", fmt.Errorf("%w: mount status is ro", ErrDownloadDirReadOnly)
	}

	return realBase, nil
}

// ValidateDestSubdir 严格校验可选的相对目标子目录，返回规范化的 "/" 分隔相对路径（可为空）。
func ValidateDestSubdir(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	return validateRelativeSegments(trimmed, "dest_subdir")
}

// ValidateRelPath 严格校验单文件下载项的相对路径（不能为空），返回规范化的 "/" 分隔相对路径。
func ValidateRelPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: rel_path must not be empty", ErrPathIsolationViolation)
	}
	return validateRelativeSegments(trimmed, "rel_path")
}

// ValidateSingleFileName 严格校验单文件下载模式下的文件名（仅允许单段文件名，不含路径分隔符或穿越）。
func ValidateSingleFileName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: file_name must not be empty", ErrInvalidInput)
	}
	if strings.ContainsRune(trimmed, 0) || strings.ContainsAny(trimmed, "/\\") || hasWindowsDrivePrefix(trimmed) {
		return "", fmt.Errorf("%w: file_name contains illegal path separator or prefix", ErrPathIsolationViolation)
	}
	if trimmed == "." || trimmed == ".." {
		return "", fmt.Errorf("%w: file_name must not be '.' or '..'", ErrPathIsolationViolation)
	}
	return trimmed, nil
}

// ResolveTarget 执行完整的隔离校验并解析最终落盘路径与 .115deck.part 临时文件路径。
// 每次调用都会动态校验数据库禁区并逐段 os.Lstat 拦截符号链接逃逸。
func (g *PathGuard) ResolveTarget(ctx context.Context, destSubdir, relPath string) (*ResolvedTarget, error) {
	baseDir, err := g.ValidateBase(ctx)
	if err != nil {
		return nil, err
	}

	cleanSubdir, err := ValidateDestSubdir(destSubdir)
	if err != nil {
		return nil, err
	}
	cleanRel, err := ValidateRelPath(relPath)
	if err != nil {
		return nil, err
	}

	finalRel := cleanRel
	if cleanSubdir != "" {
		finalRel = cleanSubdir + "/" + cleanRel
	}
	if strings.HasSuffix(finalRel, PartFileSuffix) {
		return nil, fmt.Errorf("%w: target path must not end with %s", ErrPathIsolationViolation, PartFileSuffix)
	}
	partRel := finalRel + PartFileSuffix

	forbidden, err := g.collectForbiddenRoots(ctx)
	if err != nil {
		return nil, fmt.Errorf("load forbidden isolation roots: %w", err)
	}

	finalAbs, err := g.verifyContainedPath(baseDir, finalRel, forbidden, true)
	if err != nil {
		return nil, err
	}
	partAbs, err := g.verifyContainedPath(baseDir, partRel, forbidden, true)
	if err != nil {
		return nil, err
	}

	return &ResolvedTarget{
		BaseDir:      baseDir,
		DestSubdir:   cleanSubdir,
		FinalRelPath: finalRel,
		PartRelPath:  partRel,
		FinalAbsPath: finalAbs,
		PartAbsPath:  partAbs,
	}, nil
}

// ResolveExistingPartForCleanup 仅校验用于清理的 .115deck.part 相对路径（不要求目录可写但强制隔离且绝不放行非 .part 或符号链接）。
func (g *PathGuard) ResolveExistingPartForCleanup(ctx context.Context, partRel string) (string, error) {
	baseDir, err := g.ValidateBase(ctx)
	if err != nil {
		return "", err
	}
	cleanRel, err := ValidateRelPath(partRel)
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(cleanRel, PartFileSuffix) {
		return "", fmt.Errorf("%w: cleanup only permits %s files", ErrPathIsolationViolation, PartFileSuffix)
	}
	forbidden, err := g.collectForbiddenRoots(ctx)
	if err != nil {
		return "", fmt.Errorf("load forbidden isolation roots: %w", err)
	}
	return g.verifyContainedPath(baseDir, cleanRel, forbidden, true)
}

// EnsureParentDirSafe 在已通过隔离校验的 baseDir 内逐级安全创建目标文件的父目录。
// 每级目录创建前均使用 os.Lstat 检测符号链接，彻底拒绝沿符号链接创建或越界写入。
func (g *PathGuard) EnsureParentDirSafe(ctx context.Context, target *ResolvedTarget) error {
	if target == nil {
		return fmt.Errorf("%w: resolved target is nil", ErrPathIsolationViolation)
	}
	baseDir, err := g.ValidateBase(ctx)
	if err != nil {
		return err
	}
	if baseDir != target.BaseDir {
		return fmt.Errorf("%w: download base directory changed during execution", ErrPathIsolationViolation)
	}

	forbidden, err := g.collectForbiddenRoots(ctx)
	if err != nil {
		return fmt.Errorf("load forbidden isolation roots: %w", err)
	}

	parentRel := path.Dir(target.FinalRelPath)
	if parentRel == "." || parentRel == "" || parentRel == "/" {
		return nil
	}
	segments := strings.Split(parentRel, "/")
	cur := baseDir
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: invalid parent path segment", ErrPathIsolationViolation)
		}
		cur = filepath.Join(cur, seg)
		info, lerr := os.Lstat(cur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				if mkErr := os.Mkdir(cur, 0o755); mkErr != nil && !os.IsExist(mkErr) {
					return fmt.Errorf("create download subdirectory: %w", mkErr)
				}
				info, lerr = os.Lstat(cur)
				if lerr != nil {
					return fmt.Errorf("stat created download subdirectory: %w", lerr)
				}
			} else {
				return fmt.Errorf("lstat download subdirectory: %w", lerr)
			}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			realLink, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return fmt.Errorf("%w: dangling or unreadable symlink in download path", ErrPathIsolationViolation)
			}
			realLink = filepath.Clean(realLink)
			if !isWithinBase(realLink, baseDir) {
				return fmt.Errorf("%w: symlink escapes download directory", ErrPathIsolationViolation)
			}
			if overlapped, label := checkOverlapWithForbidden(cur, realLink, forbidden); overlapped {
				return fmt.Errorf("%w: symlink target overlaps with %s", ErrPathIsolationViolation, label)
			}
			statInfo, statErr := os.Stat(realLink)
			if statErr != nil || !statInfo.IsDir() {
				return fmt.Errorf("%w: symlink parent component is not a directory", ErrPathIsolationViolation)
			}
		} else if !info.IsDir() {
			return fmt.Errorf("%w: parent path component is not a directory", ErrPathIsolationViolation)
		}

		realCur, evalErr := filepath.EvalSymlinks(cur)
		if evalErr != nil {
			return fmt.Errorf("%w: failed to evaluate download subdirectory", ErrPathIsolationViolation)
		}
		realCur = filepath.Clean(realCur)
		if !isWithinBase(realCur, baseDir) {
			return fmt.Errorf("%w: directory escaped download root", ErrPathIsolationViolation)
		}
		if overlapped, label := checkOverlapWithForbidden(cur, realCur, forbidden); overlapped {
			return fmt.Errorf("%w: download path overlaps with %s", ErrPathIsolationViolation, label)
		}
	}

	return nil
}

// verifyContainedPath 逐段 Lstat 校验 baseDir 下的相对路径无符号链接逃逸，且解析后的最终路径严格位于 baseDir 内且不与禁区重叠。
func (g *PathGuard) verifyContainedPath(
	baseDir string,
	cleanRel string,
	forbidden []forbiddenRoot,
	forbidLeafSymlink bool,
) (string, error) {
	segments := strings.Split(cleanRel, "/")
	cur := baseDir
	for i, seg := range segments {
		isLeaf := i == len(segments)-1
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				// 剩余段尚未创建，跳出逐段 Lstat，在下方校验词法与规范化路径。
				break
			}
			return "", fmt.Errorf("lstat download path: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if isLeaf && forbidLeafSymlink {
				return "", fmt.Errorf("%w: target path must not be a symlink", ErrPathIsolationViolation)
			}
			// 中间目录若为符号链接，必须可解析且严格留在 baseDir 内且不触及任何禁区；否则一律拒绝。
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				return "", fmt.Errorf("%w: dangling or unreadable symlink in download path", ErrPathIsolationViolation)
			}
			resolved = filepath.Clean(resolved)
			if !isWithinBase(resolved, baseDir) {
				return "", fmt.Errorf("%w: symlink escapes download directory", ErrPathIsolationViolation)
			}
			if overlapped, label := checkOverlapWithForbidden(cur, resolved, forbidden); overlapped {
				return "", fmt.Errorf("%w: symlink target overlaps with %s", ErrPathIsolationViolation, label)
			}
		}
	}

	fullAbs := filepath.Join(append([]string{baseDir}, segments...)...)
	fullAbs = filepath.Clean(fullAbs)
	if !isWithinBase(fullAbs, baseDir) {
		return "", fmt.Errorf("%w: target path escapes download directory", ErrPathIsolationViolation)
	}

	canonAbs, err := canonicalizePath(fullAbs)
	if err != nil {
		return "", fmt.Errorf("%w: failed to canonicalize target path", ErrPathIsolationViolation)
	}
	if !isWithinBase(canonAbs, baseDir) {
		return "", fmt.Errorf("%w: canonical target path escapes download directory", ErrPathIsolationViolation)
	}
	if overlapped, label := checkOverlapWithForbidden(fullAbs, canonAbs, forbidden); overlapped {
		return "", fmt.Errorf("%w: target path overlaps with %s", ErrPathIsolationViolation, label)
	}

	return fullAbs, nil
}

type forbiddenRoot struct {
	label string
	clean string
	canon string
}

func (g *PathGuard) collectForbiddenRoots(ctx context.Context) ([]forbiddenRoot, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	type rawEntry struct {
		label string
		path  string
	}
	candidates := []rawEntry{
		{label: "/sources", path: "/sources"},
		{label: "/data", path: "/data"},
	}
	if g.dataDir != "" {
		candidates = append(candidates, rawEntry{label: "DECK_DATA_DIR", path: g.dataDir})
	}
	for _, p := range g.extraForbidden {
		candidates = append(candidates, rawEntry{label: "forbidden_root", path: p})
	}

	if g.db != nil {
		queries := []struct {
			label string
			sql   string
		}{
			{label: "sync_jobs.local_root", sql: `SELECT DISTINCT local_root FROM sync_jobs WHERE TRIM(local_root) <> ''`},
			{label: "compare_runs.local_root", sql: `SELECT DISTINCT local_root FROM compare_runs WHERE TRIM(local_root) <> ''`},
			{label: "naming_audit_runs.local_root", sql: `SELECT DISTINCT local_root FROM naming_audit_runs WHERE TRIM(local_root) <> ''`},
			{label: "patrol_schedules.local_root", sql: `SELECT DISTINCT local_root FROM patrol_schedules WHERE TRIM(local_root) <> ''`},
		}
		for _, q := range queries {
			rows, err := g.db.QueryContext(ctx, q.sql)
			if err != nil {
				return nil, fmt.Errorf("query %s: %w", q.label, err)
			}
			for rows.Next() {
				var root string
				if scanErr := rows.Scan(&root); scanErr != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("scan %s: %w", q.label, scanErr)
				}
				if trimmed := strings.TrimSpace(root); trimmed != "" {
					candidates = append(candidates, rawEntry{label: q.label, path: trimmed})
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("iterate %s: %w", q.label, err)
			}
			_ = rows.Close()
		}
	}

	seen := make(map[string]struct{}, len(candidates))
	out := make([]forbiddenRoot, 0, len(candidates))
	for _, c := range candidates {
		clean := filepath.Clean(c.path)
		if !filepath.IsAbs(clean) {
			if abs, err := filepath.Abs(clean); err == nil {
				clean = filepath.Clean(abs)
			}
		}
		canon, err := canonicalizePath(clean)
		if err != nil {
			canon = clean
		}
		key := clean + "\x00" + canon
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, forbiddenRoot{
			label: c.label,
			clean: clean,
			canon: canon,
		})
	}
	return out, nil
}

func checkOverlapWithForbidden(rawPath, canonPath string, forbidden []forbiddenRoot) (bool, string) {
	cleanRaw := filepath.Clean(rawPath)
	cleanCanon := filepath.Clean(canonPath)
	for _, f := range forbidden {
		if pathsOverlap(cleanRaw, f.clean) ||
			pathsOverlap(cleanRaw, f.canon) ||
			pathsOverlap(cleanCanon, f.clean) ||
			pathsOverlap(cleanCanon, f.canon) {
			return true, f.label
		}
	}
	return false, ""
}

// pathsOverlap 执行双向重叠判断：相等、a 嵌套于 b、或 a 包含 b 均视为重叠。
func pathsOverlap(a, b string) bool {
	ca := filepath.Clean(a)
	cb := filepath.Clean(b)
	if ca == "" || cb == "" {
		return false
	}
	return ca == cb || isStrictChild(ca, cb) || isStrictChild(cb, ca)
}

func isWithinBase(target, base string) bool {
	ct := filepath.Clean(target)
	cb := filepath.Clean(base)
	return ct == cb || isStrictChild(ct, cb)
}

func isStrictChild(child, parent string) bool {
	if parent == string(filepath.Separator) {
		return strings.HasPrefix(child, parent) && child != parent
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// canonicalizePath 对已存在或部分尚未创建的路径执行 filepath.Clean + 最深已有祖先 EvalSymlinks 规范化拼接。
func canonicalizePath(p string) (string, error) {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), nil
	}

	cur := clean
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				// 遇到悬空符号链接，不能静默回退到未解析路径。
				return "", evalErr
			}
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...)), nil
		} else if !os.IsNotExist(err) {
			return "", err
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			// 已回退到根目录仍无法解析，直接返回清理后的路径。
			return clean, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func validateRelativeSegments(raw, fieldName string) (string, error) {
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: %s contains NUL byte", ErrPathIsolationViolation, fieldName)
	}
	if strings.ContainsRune(raw, '\\') {
		return "", fmt.Errorf("%w: %s must not contain backslashes", ErrPathIsolationViolation, fieldName)
	}
	if strings.HasPrefix(raw, "/") || filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: %s must be a relative path", ErrPathIsolationViolation, fieldName)
	}
	if hasWindowsDrivePrefix(raw) {
		return "", fmt.Errorf("%w: %s must not contain Windows drive prefix", ErrPathIsolationViolation, fieldName)
	}

	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be root slash", ErrPathIsolationViolation, fieldName)
	}

	parts := strings.Split(trimmed, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			return "", fmt.Errorf("%w: %s contains empty path segment", ErrPathIsolationViolation, fieldName)
		}
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: %s must not contain '.' or '..' traversal", ErrPathIsolationViolation, fieldName)
		}
		if hasWindowsDrivePrefix(seg) {
			return "", fmt.Errorf("%w: %s contains Windows drive prefix", ErrPathIsolationViolation, fieldName)
		}
		cleanParts = append(cleanParts, seg)
	}
	if len(cleanParts) == 0 {
		return "", fmt.Errorf("%w: %s is empty", ErrPathIsolationViolation, fieldName)
	}
	return strings.Join(cleanParts, "/"), nil
}

func hasWindowsDrivePrefix(s string) bool {
	if len(s) < 2 {
		return false
	}
	c := s[0]
	return ((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) && s[1] == ':'
}

func normalizeMountStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ro":
		return "ro"
	case "rw":
		return "rw"
	default:
		return "unknown"
	}
}
