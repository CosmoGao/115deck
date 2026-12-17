package syncmod

import (
	"fmt"
	"strings"
)

const (
	// MaxSegmentUTF8Bytes 为 115 / POSIX 文件名与路径段单段 UTF-8 字节长度上限。
	MaxSegmentUTF8Bytes = 255
)

// NamingCheckResult 描述单条相对路径的只读命名兼容性预检结果。
type NamingCheckResult struct {
	Valid      bool     `json:"valid"`
	Codes      []string `json:"codes,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Suggestion string   `json:"suggestion,omitempty"`
}

// FormattedIssue 返回持久化写入 local_file_index.naming_issue 的可读原因与修复建议。
func (r NamingCheckResult) FormattedIssue() string {
	if r.Valid {
		return ""
	}
	if r.Suggestion == "" {
		return r.Reason
	}
	return fmt.Sprintf("%s；建议：%s", r.Reason, r.Suggestion)
}

// SplitFormattedIssue 从持久化 naming_issue 文本中拆分原因与建议，便于 API 结构化返回。
func SplitFormattedIssue(raw string) (reason, suggestion string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	const sep = "；建议："
	if idx := strings.Index(trimmed, sep); idx >= 0 {
		return strings.TrimSpace(trimmed[:idx]), strings.TrimSpace(trimmed[idx+len(sep):])
	}
	return trimmed, "请在 NAS 源端重命名修复后重新触发同步"
}

// CheckNaming 对相对路径的每一段（所有父目录名与最终文件名）执行只读命名兼容性预检：
// 1. 前导/尾随空格（并检查去空格后是否与同级目录项撞名）；
// 2. 单段 UTF-8 字节长度 > 255；
// 3. 含非法控制字符（0x00–0x1F、0x7F）。
//
// siblingsByParent 可选：key 为父目录相对路径（根目录为 "" 或 "."），value 为该目录下所有同级项名称切片。
func CheckNaming(relPath string, siblingsByParent map[string][]string) NamingCheckResult {
	norm := strings.ReplaceAll(relPath, "\\", "/")
	norm = strings.TrimPrefix(norm, "/")
	if norm == "" {
		return NamingCheckResult{
			Valid:      false,
			Codes:      []string{"empty_path"},
			Reason:     "文件路径为空",
			Suggestion: "请检查源目录文件结构",
		}
	}

	segments := strings.Split(norm, "/")
	var (
		codes       []string
		reasons     []string
		suggestions []string
		seenCode    = make(map[string]struct{})
	)
	addCode := func(code, reason, suggestion string) {
		if _, exists := seenCode[code]; !exists {
			seenCode[code] = struct{}{}
			codes = append(codes, code)
			suggestions = append(suggestions, suggestion)
		}
		reasons = append(reasons, reason)
	}

	for idx, seg := range segments {
		label := "文件名"
		if idx < len(segments)-1 {
			label = fmt.Sprintf("目录段 #%d", idx+1)
		}
		parentKey := ""
		if idx > 0 {
			parentKey = strings.Join(segments[:idx], "/")
		}

		// 规则 1：前导或尾随空格（以及去空格后是否与同级项撞名）。
		if strings.HasPrefix(seg, " ") || strings.HasSuffix(seg, " ") {
			trimmed := strings.Trim(seg, " ")
			collision := hasTrimmedSiblingCollision(seg, trimmed, lookupSiblings(siblingsByParent, parentKey))
			if collision != "" {
				addCode(
					"leading_trailing_space_collision",
					fmt.Sprintf("%s包含前导或尾随空格，且去除空格后与同级项 %q 撞名", label, collision),
					"请在 NAS 源端手动移除名称首尾空格并解决同级重名冲突后再同步",
				)
			} else {
				addCode(
					"leading_trailing_space",
					fmt.Sprintf("%s包含前导或尾随空格（115 云端会自动裁剪空格导致路径错位或重名）", label),
					"请在 NAS 源端重命名移除文件名或目录名首尾空格后再同步",
				)
			}
		}

		// 规则 2：UTF-8 字节长度 > 255。
		if byteLen := len([]byte(seg)); byteLen > MaxSegmentUTF8Bytes {
			addCode(
				"utf8_length_exceeded",
				fmt.Sprintf("%s UTF-8 字节长度为 %d，超过 %d 字节上限", label, byteLen, MaxSegmentUTF8Bytes),
				"请在 NAS 源端缩短该文件或目录名称至 255 UTF-8 字节以内后再同步",
			)
		}

		// 规则 3：含非法控制字符（0x00–0x1F、0x7F）。
		if ctrlByte, hasCtrl := findControlChar(seg); hasCtrl {
			addCode(
				"illegal_control_char",
				fmt.Sprintf("%s包含非法控制字符（0x%02X）", label, ctrlByte),
				"请在 NAS 源端移除名称中的控制字符（换行、制表符或不可见字符）后再同步",
			)
		}
	}

	if len(codes) == 0 {
		return NamingCheckResult{Valid: true}
	}

	return NamingCheckResult{
		Valid:      false,
		Codes:      codes,
		Reason:     strings.Join(reasons, "；"),
		Suggestion: strings.Join(suggestions, "；"),
	}
}

func lookupSiblings(m map[string][]string, parentKey string) []string {
	if len(m) == 0 {
		return nil
	}
	if list, ok := m[parentKey]; ok {
		return list
	}
	if parentKey == "" {
		return m["."]
	}
	return nil
}

func hasTrimmedSiblingCollision(self, trimmed string, siblings []string) string {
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
