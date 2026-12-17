package syncmod

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// DefaultExcludedDirs 为内置默认排除的 NAS 系统回收站、缩略图与索引目录。
var DefaultExcludedDirs = []string{
	"@Recycle",
	"#recycle",
	".@__thumb",
	"@eaDir",
	"@Transcode",
	".Spotlight-V100",
	".Trashes",
	".fseventsd",
	"System Volume Information",
	"$RECYCLE.BIN",
}

// DefaultExcludedFilePatterns 为内置默认排除的系统元数据与未完成下载临时文件模式。
var DefaultExcludedFilePatterns = []string{
	".DS_Store",
	"Thumbs.db",
	"desktop.ini",
	"._*",
	"*.tmp",
	"*.part",
	"*.crdownload",
	"*.aria2",
	"*.!qB",
}

// ExcludeDefaults 返回供 WebUI 展示的内置默认排除规则模板。
type ExcludeDefaults struct {
	Directories  []string `json:"directories"`
	FilePatterns []string `json:"file_patterns"`
}

// GetExcludeDefaults 返回内置默认排除规则的只读副本。
func GetExcludeDefaults() ExcludeDefaults {
	dirs := append([]string(nil), DefaultExcludedDirs...)
	files := append([]string(nil), DefaultExcludedFilePatterns...)
	return ExcludeDefaults{
		Directories:  dirs,
		FilePatterns: files,
	}
}

type customRule struct {
	raw     string
	isRegex bool
	re      *regexp.Regexp
	glob    string
	hasPath bool
}

// ExcludeMatcher 负责判定目录或文件相对路径是否命中默认排除模板或任务自定义规则。
type ExcludeMatcher struct {
	defaultDirs  map[string]struct{}
	defaultFiles []string
	custom       []customRule
}

// NewExcludeMatcher 编译默认排除规则与用户自定义 glob/正则规则（支持 re:/regex: 前缀）。
func NewExcludeMatcher(customRules []string) (*ExcludeMatcher, error) {
	dirSet := make(map[string]struct{}, len(DefaultExcludedDirs))
	for _, d := range DefaultExcludedDirs {
		dirSet[d] = struct{}{}
	}
	m := &ExcludeMatcher{
		defaultDirs:  dirSet,
		defaultFiles: append([]string(nil), DefaultExcludedFilePatterns...),
	}
	for _, raw := range customRules {
		rule := strings.TrimSpace(raw)
		if rule == "" {
			continue
		}
		if strings.HasPrefix(rule, "re:") || strings.HasPrefix(rule, "regex:") {
			expr := strings.TrimPrefix(rule, "re:")
			if strings.HasPrefix(rule, "regex:") {
				expr = strings.TrimPrefix(rule, "regex:")
			}
			compiled, err := regexp.Compile(expr)
			if err != nil {
				return nil, fmt.Errorf("invalid exclude regex %q: %w", raw, err)
			}
			m.custom = append(m.custom, customRule{
				raw:     raw,
				isRegex: true,
				re:      compiled,
			})
			continue
		}
		normGlob := strings.ReplaceAll(rule, "\\", "/")
		// 校验 glob 语法合法性。
		if _, err := path.Match(normGlob, "sample"); err != nil {
			return nil, fmt.Errorf("invalid exclude glob %q: %w", raw, err)
		}
		m.custom = append(m.custom, customRule{
			raw:     raw,
			glob:    normGlob,
			hasPath: strings.Contains(normGlob, "/"),
		})
	}
	return m, nil
}

// ShouldExcludeDir 判断目录相对路径与目录名是否应整目录跳过。
func (m *ExcludeMatcher) ShouldExcludeDir(relPath, name string) bool {
	if _, ok := m.defaultDirs[name]; ok {
		return true
	}
	return m.matchCustom(relPath, name)
}

// ShouldExcludeFile 判断文件相对路径与文件名是否命中默认或自定义排除规则。
func (m *ExcludeMatcher) ShouldExcludeFile(relPath, name string) bool {
	// 检查路径中是否存在默认排除目录段。
	norm := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(relPath, "\\", "/")), "/")
	for _, seg := range strings.Split(norm, "/") {
		if _, ok := m.defaultDirs[seg]; ok {
			return true
		}
	}
	for _, pat := range m.defaultFiles {
		if matched, _ := path.Match(pat, name); matched {
			return true
		}
	}
	return m.matchCustom(norm, name)
}

func (m *ExcludeMatcher) matchCustom(relPath, name string) bool {
	norm := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(relPath, "\\", "/")), "/")
	for _, r := range m.custom {
		if r.isRegex {
			if r.re.MatchString(name) || r.re.MatchString(norm) {
				return true
			}
			continue
		}
		if r.hasPath {
			if matched, _ := path.Match(r.glob, norm); matched {
				return true
			}
			// 支持 **/suffix 形式匹配任意子层级。
			if strings.HasPrefix(r.glob, "**/") {
				suffix := strings.TrimPrefix(r.glob, "**/")
				if matched, _ := path.Match(suffix, name); matched {
					return true
				}
				if matched, _ := path.Match(suffix, norm); matched {
					return true
				}
			}
			continue
		}
		if matched, _ := path.Match(r.glob, name); matched {
			return true
		}
		for _, seg := range strings.Split(norm, "/") {
			if matched, _ := path.Match(r.glob, seg); matched {
				return true
			}
		}
	}
	return false
}
