package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// writeJSON 以易读的缩进 JSON 输出到 stdout，方便脚本与 jq 管道消费。
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
}

func printKV(w io.Writer, rows [][2]string) {
	tw := newTabWriter(w)
	for _, row := range rows {
		_, _ = fmt.Fprintf(tw, "%s:\t%s\n", row[0], row[1])
	}
	_ = tw.Flush()
}

func formatBytes(b int64) string {
	if b < 0 {
		return "-"
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	return fmt.Sprintf("%.2f %s", float64(b)/float64(div), units[exp])
}

func formatTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05Z")
}

func formatTimeVal(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format("2006-01-02 15:04:05Z")
}

func formatBool(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func fallbackDash(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "-"
	}
	return trimmed
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}

// stringSliceFlag 支持可重复传入的字符串参数（例如 --url u1 --url u2 或 --exclude rule）。
type stringSliceFlag []string

func (f *stringSliceFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringSliceFlag) Set(val string) error {
	*f = append(*f, val)
	return nil
}

// int64SliceFlag 支持可重复传入的正整数 ID 参数（支持逗号分隔）。
type int64SliceFlag []int64

func (f *int64SliceFlag) String() string {
	parts := make([]string, len(*f))
	for i, v := range *f {
		parts[i] = strconv.FormatInt(v, 10)
	}
	return strings.Join(parts, ",")
}

func (f *int64SliceFlag) Set(raw string) error {
	for _, seg := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			return fmt.Errorf("明细 ID 不能为空，如需下载整批请省略 --item-id")
		}
		v, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil || v <= 0 {
			return fmt.Errorf("非法正整数 ID %q", seg)
		}
		*f = append(*f, v)
	}
	return nil
}

// optionalBoolFlag 记录布尔参数是否被显式指定。
type optionalBoolFlag struct {
	set   bool
	value bool
}

func (f *optionalBoolFlag) String() string {
	if !f.set {
		return ""
	}
	return strconv.FormatBool(f.value)
}

func (f *optionalBoolFlag) Set(raw string) error {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	f.set = true
	f.value = b
	return nil
}

func (f *optionalBoolFlag) IsBoolFlag() bool {
	return true
}

func (f *optionalBoolFlag) Ptr() *bool {
	if !f.set {
		return nil
	}
	v := f.value
	return &v
}
