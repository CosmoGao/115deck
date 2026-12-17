package cookie

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/CosmoGao/115deck/internal/provider"
)

var _ provider.DirTreeExporter = (*Client)(nil)

// StartExportDir 向 webapi.115.com/files/export_dir 提交异步目录树导出请求。
func (c *Client) StartExportDir(ctx context.Context, req provider.ExportDirRequest) (*provider.ExportDirTask, error) {
	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}

	rootCID := strings.TrimSpace(req.RootCID)
	if rootCID == "" {
		rootCID = "0"
	}
	targetCID := strings.TrimSpace(req.TargetCID)
	if targetCID == "" {
		targetCID = "0"
	}

	form := url.Values{}
	form.Set("file_ids", rootCID)
	form.Set("target", formatTarget(targetCID))
	if req.LayerLimit > 0 {
		form.Set("layer_limit", strconv.Itoa(req.LayerLimit))
	}

	var raw struct {
		ExportID flexString      `json:"export_id"`
		Data     json.RawMessage `json:"data"`
	}
	if err := c.doCookieJSON(ctx, "exportDirStart", http.MethodPost, c.webapiBaseURL+"/files/export_dir", nil, form, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	exportID := strings.TrimSpace(string(raw.ExportID))
	trimmedData := bytes.TrimSpace(raw.Data)
	if exportID == "" && len(trimmedData) > 0 && string(trimmedData) != "null" {
		if trimmedData[0] == '{' {
			var nested struct {
				ExportID flexString `json:"export_id"`
			}
			if err := json.Unmarshal(trimmedData, &nested); err != nil {
				return nil, fmt.Errorf("cookie exportDirStart decode data: %w", err)
			}
			exportID = strings.TrimSpace(string(nested.ExportID))
		} else if trimmedData[0] != '[' {
			var scalar flexString
			if err := json.Unmarshal(trimmedData, &scalar); err == nil {
				exportID = strings.TrimSpace(string(scalar))
			}
		}
	}

	if exportID == "" {
		return nil, &provider.APIError{
			Channel:   provider.ChannelCookie,
			Operation: "exportDirStart",
			Message:   "upstream returned empty export_id",
		}
	}

	return &provider.ExportDirTask{
		ExportID:    exportID,
		ChannelUsed: provider.ChannelCookie,
	}, nil
}

// PollExportDir 轮询 webapi.115.com/files/export_dir 导出状态。
// 导出尚未完成时上游 data 常为 [] / {} / null，此时返回 Completed=false 且不报错。
func (c *Client) PollExportDir(ctx context.Context, exportID string) (*provider.ExportDirStatus, error) {
	id := strings.TrimSpace(exportID)
	if id == "" {
		return nil, &provider.APIError{
			Channel:   provider.ChannelCookie,
			Operation: "exportDirPoll",
			Message:   "export_id must not be empty",
		}
	}

	cookieHeader, err := c.cookieHeader(ctx)
	if err != nil {
		return nil, err
	}

	query := url.Values{}
	query.Set("export_id", id)

	var raw struct {
		Data json.RawMessage `json:"data"`
	}
	if err := c.doCookieJSON(ctx, "exportDirPoll", http.MethodGet, c.webapiBaseURL+"/files/export_dir", query, nil, cookieHeader, false, &raw); err != nil {
		return nil, err
	}

	status := &provider.ExportDirStatus{
		ExportID:    id,
		Completed:   false,
		ChannelUsed: provider.ChannelCookie,
	}

	trimmed := bytes.TrimSpace(raw.Data)
	if len(trimmed) == 0 || string(trimmed) == "null" || trimmed[0] == '[' || string(trimmed) == `""` || string(trimmed) == "false" {
		return status, nil
	}
	if trimmed[0] != '{' {
		return status, nil
	}

	var payload struct {
		ExportID  flexString `json:"export_id"`
		FileID    flexString `json:"file_id"`
		FileName  string     `json:"file_name"`
		PickCode  string     `json:"pick_code"`
		Completed flexBool   `json:"completed"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, fmt.Errorf("cookie exportDirPoll decode data: %w", err)
	}

	if eid := strings.TrimSpace(string(payload.ExportID)); eid != "" {
		status.ExportID = eid
	}
	status.FileID = strings.TrimSpace(string(payload.FileID))
	status.FileName = strings.TrimSpace(payload.FileName)
	status.PickCode = strings.TrimSpace(payload.PickCode)
	status.Completed = status.FileID != "" || status.PickCode != "" || (payload.Completed.set && payload.Completed.val)
	return status, nil
}

// ParseExportDirText 纯 Go 解析 115 目录树导出文本（无第三方依赖、边界安全零 panic）。
// 兼容 UTF-16LE BOM、UTF-16BE BOM、UTF-8 BOM 与无 BOM UTF-8，支持 |—— / |— / |- / ├─ / └─ 多级缩进与中文路径。
func ParseExportDirText(raw []byte) ([]provider.ExportedTreeNode, error) {
	if len(raw) == 0 {
		return []provider.ExportedTreeNode{}, nil
	}

	text, err := decodeExportDirBytes(raw)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return []provider.ExportedTreeNode{}, nil
	}

	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")

	type stackEntry struct {
		col     int
		relPath string
		nodeIdx int
	}

	nodes := make([]provider.ExportedTreeNode, 0, len(lines))
	stack := make([]stackEntry, 0, 16)

	for _, line := range lines {
		col, name, explicitDir, ok := parseExportTreeLine(line)
		if !ok {
			continue
		}

		for len(stack) > 0 && stack[len(stack)-1].col >= col {
			stack = stack[:len(stack)-1]
		}

		parentRel := ""
		if len(stack) > 0 {
			parent := stack[len(stack)-1]
			parentRel = parent.relPath
			nodes[parent.nodeIdx].IsDir = true
		}

		relPath := name
		if parentRel != "" {
			relPath = parentRel + "/" + name
		}

		nodeIdx := len(nodes)
		nodes = append(nodes, provider.ExportedTreeNode{
			Name:          name,
			RelPath:       relPath,
			ParentRelPath: parentRel,
			Depth:         len(stack),
			IsDir:         explicitDir,
		})
		stack = append(stack, stackEntry{
			col:     col,
			relPath: relPath,
			nodeIdx: nodeIdx,
		})
	}

	return nodes, nil
}

func decodeExportDirBytes(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	// UTF-16LE BOM: FF FE
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		payload := raw[2:]
		if len(payload)%2 != 0 {
			return "", fmt.Errorf("malformed utf-16le export_dir text: odd payload length %d", len(payload))
		}
		if len(payload) == 0 {
			return "", nil
		}
		units := make([]uint16, len(payload)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(payload[i*2 : i*2+2])
		}
		return string(utf16.Decode(units)), nil
	}
	// UTF-16BE BOM: FE FF
	if len(raw) >= 2 && raw[0] == 0xFE && raw[1] == 0xFF {
		payload := raw[2:]
		if len(payload)%2 != 0 {
			return "", fmt.Errorf("malformed utf-16be export_dir text: odd payload length %d", len(payload))
		}
		if len(payload) == 0 {
			return "", nil
		}
		units := make([]uint16, len(payload)/2)
		for i := range units {
			units[i] = binary.BigEndian.Uint16(payload[i*2 : i*2+2])
		}
		return string(utf16.Decode(units)), nil
	}
	// UTF-8 BOM: EF BB BF
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return string(raw[3:]), nil
	}
	return string(raw), nil
}

func isBranchDash(r rune) bool {
	return r == '—' || r == '-' || r == '─'
}

func parseExportTreeLine(line string) (col int, name string, explicitDir bool, ok bool) {
	if strings.TrimSpace(line) == "" {
		return 0, "", false, false
	}

	idx := 0
	visualCol := 0
	for idx < len(line) {
		r, size := utf8.DecodeRuneInString(line[idx:])
		if size <= 0 {
			break
		}

		// 检查 |— / |—— / |- / │— / │- 分支标记。
		if r == '|' || r == '│' {
			nextIdx := idx + size
			if nextIdx < len(line) {
				nextRune, _ := utf8.DecodeRuneInString(line[nextIdx:])
				if isBranchDash(nextRune) {
					pos := nextIdx
					for pos < len(line) {
						dr, dsize := utf8.DecodeRuneInString(line[pos:])
						if dsize <= 0 || !isBranchDash(dr) {
							break
						}
						pos += dsize
					}
					rest := strings.TrimPrefix(line[pos:], " ")
					return finalizeExportedNodeName(visualCol, rest)
				}
			}
			visualCol++
			idx += size
			continue
		}

		// 检查标准树形连接符 ├─ / └─。
		if r == '├' || r == '└' {
			pos := idx + size
			for pos < len(line) {
				dr, dsize := utf8.DecodeRuneInString(line[pos:])
				if dsize <= 0 || !isBranchDash(dr) {
					break
				}
				pos += dsize
			}
			rest := strings.TrimPrefix(line[pos:], " ")
			return finalizeExportedNodeName(visualCol, rest)
		}

		if r == ' ' {
			visualCol++
			idx += size
			continue
		}
		if r == '\t' {
			visualCol += 4
			idx += size
			continue
		}

		// 未携带树形分支标记的顶层根名称行（col = -1）。
		return finalizeExportedNodeName(-1, line[idx:])
	}

	return 0, "", false, false
}

func finalizeExportedNodeName(col int, rawName string) (int, string, bool, bool) {
	if strings.TrimSpace(rawName) == "" {
		return 0, "", false, false
	}
	explicitDir := false
	name := rawName
	if len(name) > 1 && strings.HasSuffix(name, "/") {
		trimmed := strings.TrimSuffix(name, "/")
		if strings.TrimSpace(trimmed) != "" {
			name = trimmed
			explicitDir = true
		}
	}
	return col, name, explicitDir, true
}
