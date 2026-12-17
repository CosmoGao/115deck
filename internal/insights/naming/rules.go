package naming

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	// shortName8Dot3Pattern 识别 SMB/FAT 历史 8.3 短名截断形态（如 DOCUME~1.TXT、PROGRA~1、FILE~12.MP4）。
	shortName8Dot3Pattern = regexp.MustCompile(`^(?:[A-Z0-9!#$%&'()\-@^_{}]{1,6}~[1-9]|[A-Z0-9!#$%&'()\-@^_{}]{1,5}~[1-9][0-9])(?:\.[A-Z0-9]{1,3})?$`)

	// windowsReservedNames 为 Windows / SMB 保留设备名集合（去扩展名后忽略大小写比对）。
	windowsReservedNames = map[string]struct{}{
		"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
		"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
		"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
		"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
		"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
	}
)

// EvaluateTree 对整棵目录树节点（目录与文件）批量执行 5 大类命名兼容性深度体检。
// allowFix 仅在本地只读扫描时置 true；云端快照体检必须传 false（严守云端只读审计红线）。
func EvaluateTree(entries []EntryInput, allowFix bool) []AuditItem {
	if len(entries) == 0 {
		return []AuditItem{}
	}

	// 规范化输入并按父目录分组收集全部非排除同级项名称。
	normalized := make([]EntryInput, 0, len(entries))
	siblingsByParent := make(map[string][]string)
	for _, raw := range entries {
		e := normalizeEntryInput(raw)
		if e.Name == "" || e.RelPath == "" {
			continue
		}
		normalized = append(normalized, e)
		siblingsByParent[e.ParentRelPath] = append(siblingsByParent[e.ParentRelPath], e.Name)
	}

	// 按父目录和名称排序，确保规则判定与同级冲突候选名分配完全确定。
	sort.Slice(normalized, func(i, j int) bool {
		if normalized[i].ParentRelPath != normalized[j].ParentRelPath {
			return normalized[i].ParentRelPath < normalized[j].ParentRelPath
		}
		if normalized[i].Name != normalized[j].Name {
			return normalized[i].Name < normalized[j].Name
		}
		return normalized[i].RelPath < normalized[j].RelPath
	})

	// 为每个父目录构建大小写碰撞组与已占用名称表（防止同目录下多个违规项生成彼此碰撞的候选名）。
	type parentContext struct {
		siblings      []string
		caseGroups    map[string][]string // lowerName -> sorted distinct names (len >= 2)
		exactReserved map[string]struct{}
		lowerReserved map[string]struct{}
	}
	parentCtxs := make(map[string]*parentContext, len(siblingsByParent))
	for parent, sibs := range siblingsByParent {
		uniqExact := make(map[string]struct{}, len(sibs))
		dedup := make([]string, 0, len(sibs))
		for _, s := range sibs {
			if _, ok := uniqExact[s]; ok {
				continue
			}
			uniqExact[s] = struct{}{}
			dedup = append(dedup, s)
		}
		sort.Strings(dedup)

		byLower := make(map[string][]string, len(dedup))
		lowerReserved := make(map[string]struct{}, len(dedup))
		for _, s := range dedup {
			low := strings.ToLower(s)
			byLower[low] = append(byLower[low], s)
			lowerReserved[low] = struct{}{}
		}

		caseGroups := make(map[string][]string)
		for low, group := range byLower {
			if len(group) >= 2 {
				sort.Strings(group)
				caseGroups[low] = group
			}
		}

		parentCtxs[parent] = &parentContext{
			siblings:      dedup,
			caseGroups:    caseGroups,
			exactReserved: uniqExact,
			lowerReserved: lowerReserved,
		}
	}

	items := make([]AuditItem, 0)
	for _, entry := range normalized {
		pctx := parentCtxs[entry.ParentRelPath]
		item, hasIssue := evaluateSingleEntry(entry, pctx.siblings, pctx.caseGroups, pctx.exactReserved, pctx.lowerReserved, allowFix)
		if !hasIssue {
			continue
		}
		if item.Fixable && item.ProposedName != "" {
			pctx.exactReserved[item.ProposedName] = struct{}{}
			pctx.lowerReserved[strings.ToLower(item.ProposedName)] = struct{}{}
		}
		items = append(items, item)
	}

	// 输出按相对路径稳定排序，便于分页浏览与断言。
	sort.Slice(items, func(i, j int) bool {
		if items[i].RelPath != items[j].RelPath {
			return items[i].RelPath < items[j].RelPath
		}
		return items[i].Name < items[j].Name
	})
	return items
}

// EvaluateEntry 对单个节点（配合其父目录同级项列表）执行 5 大类命名兼容性检测（纯函数，便于单测）。
func EvaluateEntry(entry EntryInput, siblings []string, allowFix bool) (AuditItem, bool) {
	e := normalizeEntryInput(entry)
	if e.Name == "" || e.RelPath == "" {
		return AuditItem{}, false
	}

	exactReserved := make(map[string]struct{}, len(siblings)+1)
	dedup := make([]string, 0, len(siblings)+1)
	addSib := func(s string) {
		if s == "" {
			return
		}
		if _, ok := exactReserved[s]; ok {
			return
		}
		exactReserved[s] = struct{}{}
		dedup = append(dedup, s)
	}
	addSib(e.Name)
	for _, s := range siblings {
		addSib(s)
	}
	sort.Strings(dedup)

	byLower := make(map[string][]string, len(dedup))
	lowerReserved := make(map[string]struct{}, len(dedup))
	for _, s := range dedup {
		low := strings.ToLower(s)
		byLower[low] = append(byLower[low], s)
		lowerReserved[low] = struct{}{}
	}
	caseGroups := make(map[string][]string)
	for low, group := range byLower {
		if len(group) >= 2 {
			sort.Strings(group)
			caseGroups[low] = group
		}
	}

	return evaluateSingleEntry(e, dedup, caseGroups, exactReserved, lowerReserved, allowFix)
}

func evaluateSingleEntry(
	entry EntryInput,
	siblings []string,
	caseGroups map[string][]string,
	exactReserved map[string]struct{},
	lowerReserved map[string]struct{},
	allowFix bool,
) (AuditItem, bool) {
	name := entry.Name
	relPath := entry.RelPath

	var (
		codes       []string
		reasons     []string
		suggestions []string
		seenCode    = make(map[string]struct{})
		severity    = SeverityWarning
		needsRename = false
	)

	addIssue := func(code, sev, reason, suggestion string) {
		if sev == SeverityError {
			severity = SeverityError
		}
		if _, exists := seenCode[code]; !exists {
			seenCode[code] = struct{}{}
			codes = append(codes, code)
			if suggestion != "" {
				suggestions = append(suggestions, suggestion)
			}
		}
		reasons = append(reasons, reason)
	}

	// 规则 1：前导/尾随 ASCII 空格与去空格同级撞名（error）。
	if strings.HasPrefix(name, " ") || strings.HasSuffix(name, " ") {
		needsRename = true
		trimmed := strings.Trim(name, " ")
		if collision := findTrimmedSpaceCollision(name, trimmed, siblings); collision != "" {
			addIssue(
				RuleLeadingTrailingSpaceCollision,
				SeverityError,
				fmt.Sprintf("名称含前导或尾随空格，去除空格后与同目录项 %q 撞名", collision),
				"移除名称首尾空格并附加不冲突的区分后缀",
			)
		} else {
			addIssue(
				RuleLeadingTrailingSpace,
				SeverityError,
				"名称含前导或尾随 ASCII 空格（115 云端会自动裁剪首尾空格导致路径错位或重名）",
				"移除名称首尾空格",
			)
		}
	}

	// 规则 2a：单段 UTF-8 字节长度 > 255（error）。
	if segBytes := len([]byte(name)); segBytes > MaxSegmentUTF8Bytes {
		needsRename = true
		addIssue(
			RuleUTF8LengthExceeded,
			SeverityError,
			fmt.Sprintf("单段名称 UTF-8 字节长度为 %d，超过 %d 字节上限", segBytes, MaxSegmentUTF8Bytes),
			"按 UTF-8 字符边界安全截断并保留扩展名与 4 位短哈希后缀",
		)
	}

	// 规则 2b：SMB/FAT 历史 8.3 短名截断风险（warning，仅提示不自动猜测原名）。
	if IsShortName8Dot3(name) {
		addIssue(
			RuleShortName8Dot3Risk,
			SeverityWarning,
			"名称符合 SMB/FAT 历史 8.3 短名截断形态，可能存在原长文件名丢失或跨端同步异常风险",
			"请人工确认是否为历史 8.3 短名并按需恢复完整可读名称",
		)
	}

	// 规则 2c：全路径 UTF-8 总字节 > 4096（warning，需缩短目录层级）。
	if pathBytes := len([]byte(relPath)); pathBytes > MaxFullPathUTF8Bytes {
		addIssue(
			RulePathTooLong,
			SeverityWarning,
			fmt.Sprintf("相对全路径 UTF-8 总字节长度为 %d，超过 %d 字节安全上限", pathBytes, MaxFullPathUTF8Bytes),
			"请缩短上级目录嵌套层级或各目录名称长度",
		)
	}

	// 规则 3：非法控制字符 0x00–0x1F 或 0x7F（error）。
	if ctrlByte, hasCtrl := findControlChar(name); hasCtrl {
		needsRename = true
		addIssue(
			RuleIllegalControlChar,
			SeverityError,
			fmt.Sprintf("名称包含非法控制字符（0x%02X）", ctrlByte),
			"移除或替换名称中的换行、制表符及不可见控制字符",
		)
	}

	// 规则 4a：Windows / SMB 跨平台非法字符 < > : " \ | ? *（warning）。
	if badChars := findCrossPlatformIllegalChars(name); len(badChars) > 0 {
		needsRename = true
		addIssue(
			RuleCrossPlatformIllegalChar,
			SeverityWarning,
			fmt.Sprintf("名称包含跨平台非法字符（%s）", strings.Join(badChars, " ")),
			"将跨平台非法字符替换为下划线 _",
		)
	}

	// 规则 4b：尾随点号（非 . / ..）（warning）。
	if name != "." && name != ".." && strings.HasSuffix(name, ".") {
		needsRename = true
		addIssue(
			RuleTrailingDot,
			SeverityWarning,
			"名称以点号 . 结尾（Windows / SMB 与部分网盘客户端不兼容尾随点号）",
			"移除名称末尾的点号",
		)
	}

	// 规则 4c：Windows 保留设备名（CON/PRN/AUX/NUL/COM1-9/LPT1-9）（warning）。
	if IsWindowsReservedName(name) {
		needsRename = true
		addIssue(
			RuleWindowsReservedName,
			SeverityWarning,
			"去扩展名后的基名命中 Windows 保留设备名，在 Windows/SMB 挂载下不可访问",
			"在基名末尾附加 _safe 后缀",
		)
	}

	// 规则 5：同目录大小写碰撞（warning）。
	lowerName := strings.ToLower(name)
	isNonCanonicalCasePeer := false
	if group, collided := caseGroups[lowerName]; collided && len(group) >= 2 {
		peers := make([]string, 0, len(group)-1)
		for _, peer := range group {
			if peer != name {
				peers = append(peers, peer)
			}
		}
		if group[0] != name {
			isNonCanonicalCasePeer = true
			needsRename = true
			addIssue(
				RuleCaseInsensitiveCollision,
				SeverityWarning,
				fmt.Sprintf("同目录存在仅大小写不同的冲突项（%s），在大小写不敏感文件系统或云端易引发覆盖错位", strings.Join(peers, "、")),
				"为冲突副本附加区分后缀以消除同目录大小写碰撞",
			)
		} else {
			addIssue(
				RuleCaseInsensitiveCollision,
				SeverityWarning,
				fmt.Sprintf("同目录存在仅大小写不同的冲突项（%s）；本项保留为主名称，其余冲突项建议重命名区分", strings.Join(peers, "、")),
				"保留当前主名称，对同组其余大小写冲突项重命名区分",
			)
		}
	}

	if len(codes) == 0 {
		return AuditItem{}, false
	}

	item := AuditItem{
		RelPath:       relPath,
		ParentRelPath: entry.ParentRelPath,
		Name:          name,
		IsDir:         entry.IsDir,
		Severity:      severity,
		RuleCodes:     codes,
		Reasons:       reasons,
		Suggestion:    strings.Join(suggestions, "；"),
		RemoteFileID:  entry.RemoteFileID,
	}

	// 仅对本地体检且具备确定安全重命名目标的条目生成修复方案；含 NUL 字节的路径不可经 POSIX shell 参数传递。
	if allowFix && needsRename && !strings.ContainsRune(relPath, 0) {
		proposed, ok := ProposeSafeName(name, entry.IsDir, isNonCanonicalCasePeer, exactReserved, lowerReserved)
		if ok && proposed != "" && proposed != name {
			item.ProposedName = proposed
			item.ProposedRelPath = joinRelPath(entry.ParentRelPath, proposed)
			item.Fixable = true
		}
	}

	return item, true
}

// IsShortName8Dot3 判断名称是否命中 SMB/FAT 历史 8.3 短名截断形态。
func IsShortName8Dot3(name string) bool {
	return shortName8Dot3Pattern.MatchString(name)
}

// IsWindowsReservedName 判断名称去扩展名（首个点号前基名，去除尾随空格与点号）后是否命中 Windows 保留名。
func IsWindowsReservedName(name string) bool {
	stem := name
	if dot := strings.IndexByte(stem, '.'); dot >= 0 {
		stem = stem[:dot]
	}
	stem = strings.TrimRight(stem, " .")
	if stem == "" {
		return false
	}
	_, ok := windowsReservedNames[strings.ToUpper(stem)]
	return ok
}

// ProposeSafeName 按安全规则为违规名称生成合法且不与同目录已占名称（含大小写不敏感）碰撞的候选名称。
func ProposeSafeName(
	original string,
	isDir bool,
	forceDistinct bool,
	exactReserved map[string]struct{},
	lowerReserved map[string]struct{},
) (string, bool) {
	// 1. 替换非法控制字符与跨平台非法字符为下划线，同时确保不产生路径分隔符。
	var b strings.Builder
	b.Grow(len(original))
	for _, r := range original {
		switch {
		case r <= 0x1F || r == 0x7F:
			b.WriteByte('_')
		case isCrossPlatformIllegalRune(r) || r == '/':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	cleaned := b.String()

	// 2. 循环裁剪前导空格以及尾随空格/点号，防止 "foo ." 裁剪点号后遗留空格。
	cleaned = strings.TrimLeft(cleaned, " ")
	cleaned = strings.TrimRight(cleaned, " .")
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		cleaned = "unnamed"
	}

	// 3. 若命中 Windows 保留设备名，在首个点号前的基名末尾附加 _safe。
	if IsWindowsReservedName(cleaned) {
		if dot := strings.IndexByte(cleaned, '.'); dot >= 0 {
			stem := strings.TrimRight(cleaned[:dot], " .")
			rest := cleaned[dot:]
			cleaned = stem + "_safe" + rest
		} else {
			cleaned += "_safe"
		}
	}

	// 4. 若超出 255 UTF-8 字节，按 UTF-8 rune 边界安全截断并保留扩展名 + 4 位短哈希后缀。
	if len([]byte(cleaned)) > MaxSegmentUTF8Bytes {
		cleaned = TruncateUTF8Name(cleaned, original, isDir, MaxSegmentUTF8Bytes)
	}

	// 5. 检查是否与原名不同且不与同目录已有或已分配名称（含大小写不敏感）冲突；冲突时自动追加 _1/_2...。
	isTaken := func(cand string) bool {
		if cand == original {
			return true
		}
		if _, ok := exactReserved[cand]; ok {
			return true
		}
		if _, ok := lowerReserved[strings.ToLower(cand)]; ok {
			return true
		}
		return false
	}

	if !forceDistinct && !isTaken(cleaned) && isCleanCandidate(cleaned) {
		return cleaned, true
	}

	base, ext := splitBaseAndExt(cleaned, isDir)
	for i := 1; i <= 9999; i++ {
		suffix := "_" + strconv.Itoa(i)
		cand := assembleWithinByteLimit(base, suffix, ext, MaxSegmentUTF8Bytes)
		if !isTaken(cand) && isCleanCandidate(cand) {
			return cand, true
		}
	}
	return "", false
}

// TruncateUTF8Name 按 UTF-8 rune 边界将超长文件名安全截断到 maxBytes 以内，保留合理扩展名并附加 4 位短哈希后缀。
func TruncateUTF8Name(cleaned, originalSeed string, isDir bool, maxBytes int) string {
	if maxBytes < 16 {
		maxBytes = 16
	}
	sum := sha1.Sum([]byte(originalSeed))
	hashSuffix := "_" + hex.EncodeToString(sum[:])[:4]

	base, ext := splitBaseAndExt(cleaned, isDir)
	return assembleWithinByteLimit(base, hashSuffix, ext, maxBytes)
}

func assembleWithinByteLimit(base, suffix, ext string, maxBytes int) string {
	// 仅在扩展名长度合理且为截断基名留出足够空间时保留扩展名。
	if len([]byte(ext)) > 32 || len([]byte(ext))+len([]byte(suffix))+1 > maxBytes {
		ext = ""
	}
	budget := maxBytes - len([]byte(suffix)) - len([]byte(ext))
	if budget < 1 {
		budget = 1
	}

	truncated := truncateUTF8ByBytes(base, budget)
	truncated = strings.TrimRight(truncated, " .")
	if truncated == "" {
		truncated = "file"
		truncated = truncateUTF8ByBytes(truncated, budget)
	}

	cand := truncated + suffix + ext
	// 再次防护极端保留名或长度边界。
	if IsWindowsReservedName(cand) {
		cand = truncateUTF8ByBytes(truncated, maxInt(1, budget-5)) + "_safe" + suffix + ext
	}
	if len([]byte(cand)) > maxBytes {
		cand = truncateUTF8ByBytes(cand, maxBytes)
	}
	return cand
}

func truncateUTF8ByBytes(s string, maxBytes int) string {
	if len([]byte(s)) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(maxBytes)
	used := 0
	for _, r := range s {
		rLen := utf8.RuneLen(r)
		if rLen < 0 {
			rLen = 1
		}
		if used+rLen > maxBytes {
			break
		}
		b.WriteRune(r)
		used += rLen
	}
	return b.String()
}

func splitBaseAndExt(name string, isDir bool) (base, ext string) {
	if isDir {
		return name, ""
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 || dot == len(name)-1 {
		return name, ""
	}
	ext = name[dot:]
	if len([]byte(ext)) > 32 {
		return name, ""
	}
	return name[:dot], ext
}

func isCleanCandidate(cand string) bool {
	if cand == "" || cand == "." || cand == ".." {
		return false
	}
	if !utf8.ValidString(cand) {
		return false
	}
	if len([]byte(cand)) > MaxSegmentUTF8Bytes {
		return false
	}
	if strings.HasPrefix(cand, " ") || strings.HasSuffix(cand, " ") || strings.HasSuffix(cand, ".") {
		return false
	}
	if _, hasCtrl := findControlChar(cand); hasCtrl {
		return false
	}
	if len(findCrossPlatformIllegalChars(cand)) > 0 {
		return false
	}
	if IsWindowsReservedName(cand) {
		return false
	}
	return true
}

func findTrimmedSpaceCollision(self, trimmed string, siblings []string) string {
	if trimmed == "" {
		return ""
	}
	for _, sib := range siblings {
		if sib == self {
			continue
		}
		if sib == trimmed || strings.Trim(sib, " ") == trimmed {
			return sib
		}
	}
	return ""
}

func findControlChar(seg string) (byte, bool) {
	for i := 0; i < len(seg); i++ {
		b := seg[i]
		if b <= 0x1F || b == 0x7F {
			return b, true
		}
	}
	return 0, false
}

func isCrossPlatformIllegalRune(r rune) bool {
	switch r {
	case '<', '>', ':', '"', '\\', '|', '?', '*':
		return true
	default:
		return false
	}
}

func findCrossPlatformIllegalChars(seg string) []string {
	seen := make(map[rune]struct{})
	var out []string
	for _, r := range seg {
		if !isCrossPlatformIllegalRune(r) {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, string(r))
	}
	return out
}

func normalizeEntryInput(raw EntryInput) EntryInput {
	// 注意：仅规范化路径分隔符，绝不 Trim 名称首尾空格或破坏控制字符！
	rel := strings.TrimPrefix(raw.RelPath, "/")
	parent := strings.TrimPrefix(raw.ParentRelPath, "/")
	if parent == "." {
		parent = ""
	}
	name := raw.Name
	if name == "" && rel != "" {
		if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
			parent = rel[:idx]
			name = rel[idx+1:]
		} else {
			parent = ""
			name = rel
		}
	}
	if rel == "" && name != "" {
		rel = joinRelPath(parent, name)
	}
	if parent == "" && strings.Contains(rel, "/") {
		if idx := strings.LastIndexByte(rel, '/'); idx >= 0 {
			parent = rel[:idx]
		}
	}
	return EntryInput{
		RelPath:       rel,
		ParentRelPath: parent,
		Name:          name,
		IsDir:         raw.IsDir,
		RemoteFileID:  raw.RemoteFileID,
	}
}

func joinRelPath(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return strings.TrimSuffix(parent, "/") + "/" + name
}

func pathDepth(relPath string) int {
	trimmed := strings.Trim(relPath, "/")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "/") + 1
}

// cleanRelPathForSafeCheck 用于验证非恶意相对路径，禁止绝对路径或 .. 穿越段。
func isSafeRelativePath(relPath string) bool {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsRune(relPath, 0) {
		return false
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	// 借助 path.Clean 再次确认不出现越界前缀。
	cleaned := path.Clean(relPath)
	return cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../") && !strings.HasPrefix(cleaned, "/")
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
