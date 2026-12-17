package syncmod

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const defaultMountInfoPath = "/proc/self/mountinfo"

// MountEntry 表示 /proc/self/mountinfo 解析出的单条挂载表项。
type MountEntry struct {
	MountPoint   string
	MountOptions []string
	FSType       string
	MountSource  string
	SuperOptions []string
}

// IsReadOnly 当挂载选项或超级块选项任一含 ro 时返回 true（覆盖 Docker bind-mount :ro 与只读文件系统）。
func (e MountEntry) IsReadOnly() bool {
	return hasMountOption(e.MountOptions, "ro") || hasMountOption(e.SuperOptions, "ro")
}

// IsReadWrite 当不包含 ro 且挂载选项或超级块选项含 rw 时返回 true。
func (e MountEntry) IsReadWrite() bool {
	if e.IsReadOnly() {
		return false
	}
	return hasMountOption(e.MountOptions, "rw") || hasMountOption(e.SuperOptions, "rw")
}

// CheckSourceMount 以严格零写入方式检测本地源目录的存在性、目录类型与挂载只读态。
// 严禁通过尝试在源目录创建/写入临时文件来探测只读态！
func CheckSourceMount(localRoot string) MountCheckResult {
	return checkSourceMountWithReader(localRoot, runtime.GOOS, func() (io.ReadCloser, error) {
		return os.Open(defaultMountInfoPath)
	})
}

// CheckSourceMountFromInfo 使用外部注入的 mountinfo 内容解析指定路径的挂载状态（便于确定性单元测试）。
func CheckSourceMountFromInfo(targetPath string, mountinfoReader io.Reader) MountCheckResult {
	cleaned := filepath.Clean(strings.TrimSpace(targetPath))
	res := MountCheckResult{
		Path:         targetPath,
		ResolvedPath: cleaned,
		Status:       "unknown",
	}
	if cleaned == "" || cleaned == "." {
		res.Message = "源目录路径为空"
		return res
	}
	entries, err := ParseMountInfo(mountinfoReader)
	if err != nil {
		res.Message = fmt.Sprintf("解析 mountinfo 失败：%v", err)
		return res
	}
	applyMountMatch(&res, cleaned, entries)
	return res
}

func checkSourceMountWithReader(localRoot, goos string, openMountInfo func() (io.ReadCloser, error)) MountCheckResult {
	trimmed := strings.TrimSpace(localRoot)
	res := MountCheckResult{
		Path:   trimmed,
		Status: "unknown",
	}
	if trimmed == "" {
		res.Message = "未配置本地源目录路径"
		return res
	}

	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		absPath = filepath.Clean(trimmed)
	}
	res.ResolvedPath = absPath

	// 仅执行只读 stat 校验目录存在且为目录，绝不执行任何写/建/改操作。
	info, statErr := os.Stat(absPath)
	if statErr != nil {
		res.Exists = false
		res.Message = "源目录不存在或无只读访问权限"
		return res
	}
	res.Exists = true
	res.IsDir = info.IsDir()
	if !info.IsDir() {
		res.Message = "源路径不是目录"
		return res
	}

	resolved := absPath
	if eval, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil && eval != "" {
		resolved = eval
		res.ResolvedPath = eval
	}

	if goos != "linux" {
		res.Status = "unknown"
		res.ReadOnly = false
		res.SourceWritableWarning = false
		res.Message = "当前非 Linux 运行环境，无法通过 /proc/self/mountinfo 检测挂载只读态；请自行确认源目录已以 :ro 只读挂载"
		return res
	}

	rc, openErr := openMountInfo()
	if openErr != nil {
		res.Status = "unknown"
		res.ReadOnly = false
		res.SourceWritableWarning = false
		res.Message = "无法读取 /proc/self/mountinfo，挂载只读态未知；请自行确认源目录已以 :ro 只读挂载"
		return res
	}
	defer func() { _ = rc.Close() }()

	entries, parseErr := ParseMountInfo(rc)
	if parseErr != nil {
		res.Status = "unknown"
		res.Message = "解析 /proc/self/mountinfo 失败，挂载只读态未知"
		return res
	}

	applyMountMatch(&res, resolved, entries)
	return res
}

func applyMountMatch(res *MountCheckResult, target string, entries []MountEntry) {
	entry, ok := FindBestMount(target, entries)
	if !ok {
		res.Status = "unknown"
		res.ReadOnly = false
		res.SourceWritableWarning = false
		res.Message = "未在 mountinfo 中匹配到对应挂载点"
		return
	}
	res.MountPoint = entry.MountPoint
	res.FSType = entry.FSType
	if entry.IsReadOnly() {
		res.Status = "ro"
		res.ReadOnly = true
		res.SourceWritableWarning = false
		res.Message = "源目录处于只读挂载（:ro）"
		return
	}
	if entry.IsReadWrite() {
		res.Status = "rw"
		res.ReadOnly = false
		res.SourceWritableWarning = true
		res.Message = "警告：检测到源目录所在挂载点为可写（rw），强烈建议在容器配置中使用 :ro 只读挂载"
		return
	}
	res.Status = "unknown"
	res.ReadOnly = false
	res.SourceWritableWarning = false
	res.Message = "无法从挂载选项确定只读或可写状态"
}

// ParseMountInfo 解析 Linux /proc/self/mountinfo 格式内容。
// 格式：<id> <parent> <major:minor> <root> <mountPoint> <mountOpts> [optional...] - <fsType> <source> <superOpts>
func ParseMountInfo(r io.Reader) ([]MountEntry, error) {
	if r == nil {
		return nil, fmt.Errorf("mountinfo reader is nil")
	}
	scanner := bufio.NewScanner(r)
	// 单行可能含较长挂载选项，适当放宽扫描缓冲上限。
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var entries []MountEntry
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		sepIdx := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sepIdx = i
				break
			}
		}
		if sepIdx < 0 || sepIdx+3 >= len(fields) {
			continue
		}
		mp := filepath.Clean(unescapeMountInfoField(fields[4]))
		entries = append(entries, MountEntry{
			MountPoint:   mp,
			MountOptions: splitCSV(fields[5]),
			FSType:       unescapeMountInfoField(fields[sepIdx+1]),
			MountSource:  unescapeMountInfoField(fields[sepIdx+2]),
			SuperOptions: splitCSV(fields[sepIdx+3]),
		})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return entries, nil
}

// FindBestMount 按最长挂载前缀匹配目标路径；同路径存在叠挂（overmount）时取后出现项。
func FindBestMount(targetPath string, entries []MountEntry) (MountEntry, bool) {
	target := filepath.Clean(targetPath)
	var (
		best    MountEntry
		bestLen = -1
		found   bool
	)
	for _, e := range entries {
		mp := filepath.Clean(e.MountPoint)
		if !pathUnderMount(target, mp) {
			continue
		}
		if len(mp) >= bestLen {
			best = e
			bestLen = len(mp)
			found = true
		}
	}
	return best, found
}

func pathUnderMount(target, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(target, "/")
	}
	if target == mountPoint {
		return true
	}
	return strings.HasPrefix(target, mountPoint+"/")
}

func hasMountOption(opts []string, want string) bool {
	for _, opt := range opts {
		if strings.TrimSpace(opt) == want {
			return true
		}
	}
	return false
}

func splitCSV(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// unescapeMountInfoField 还原 mountinfo 路径中的八进制转义（如 \040 空格、\011 制表符、\134 反斜杠）。
func unescapeMountInfoField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctalDigit(s[i+1]) && isOctalDigit(s[i+2]) && isOctalDigit(s[i+3]) {
			val, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(val))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctalDigit(c byte) bool {
	return c >= '0' && c <= '7'
}
