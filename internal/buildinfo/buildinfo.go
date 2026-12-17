package buildinfo

import (
	"fmt"
	"runtime"
	"strings"
)

const (
	defaultVersion   = "0.1.0-dev"
	defaultCommit    = "unknown"
	defaultBuildDate = "unknown"
)

// 构建期通过 -ldflags 注入以下变量。
var (
	Version   = defaultVersion
	Commit    = defaultCommit
	BuildDate = defaultBuildDate
)

// Info 描述当前构建版本与运行时环境信息。
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	GoVersion string `json:"go_version"`
}

// NormalizeVersion 规范化构建版本号：去除首尾空白及数字版本前的 v/V 前缀（如 v0.1.0 -> 0.1.0），
// 保证 /api/v1/health 与前端展示的 v{version} 始终整洁、不出现双 v。
func NormalizeVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return defaultVersion
	}
	if len(v) >= 2 && (v[0] == 'v' || v[0] == 'V') && isASCIIBase10Digit(v[1]) {
		return v[1:]
	}
	return v
}

// DisplayVersion 返回面向 CLI 展示的整洁版本号（数字版本自动带前导 v，如 v0.1.0）。
func (i Info) DisplayVersion() string {
	v := NormalizeVersion(i.Version)
	if len(v) > 0 && isASCIIBase10Digit(v[0]) {
		return "v" + v
	}
	return v
}

// String 返回 115deck version 子命令的标准单行输出。
func (i Info) String() string {
	commit := fallbackString(i.Commit, defaultCommit)
	buildDate := fallbackString(i.BuildDate, defaultBuildDate)
	goVersion := fallbackString(i.GoVersion, runtime.Version())
	return fmt.Sprintf("115deck %s (commit=%s, built=%s, go=%s)", i.DisplayVersion(), commit, buildDate, goVersion)
}

// Current 返回当前二进制的构建信息快照。
func Current() Info {
	return Info{
		Version:   NormalizeVersion(Version),
		Commit:    fallbackString(Commit, defaultCommit),
		BuildDate: fallbackString(BuildDate, defaultBuildDate),
		GoVersion: runtime.Version(),
	}
}

func fallbackString(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	return s
}

func isASCIIBase10Digit(b byte) bool {
	return b >= '0' && b <= '9'
}
