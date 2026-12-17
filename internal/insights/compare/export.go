package compare

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/CosmoGao/115deck/internal/redact"
)

// ExportReport 将指定离线比对批次的结果导出为脱敏 JSON 或 CSV（UTF-8 带表头，含 CSV 公式注入防护）。
//
// 脱敏红线：导出报告元数据与全部明细条目严禁包含宿主机绝对路径 local_root。
func (s *Service) ExportReport(ctx context.Context, runID, format, category string, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if w == nil {
		return fmt.Errorf("%w: export writer is nil", ErrInvalidInput)
	}

	fmtNorm := strings.ToLower(strings.TrimSpace(format))
	if fmtNorm == "" {
		fmtNorm = ExportFormatJSON
	}
	if fmtNorm != ExportFormatJSON && fmtNorm != ExportFormatCSV {
		return fmt.Errorf("%w: %q (want json or csv)", ErrUnsupportedFormat, format)
	}

	catNorm := strings.TrimSpace(category)
	if catNorm != "" && !isValidCategory(catNorm) {
		return fmt.Errorf("%w: invalid category %q", ErrInvalidInput, category)
	}

	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return err
	}

	items, err := s.loadExportItems(ctx, run.ID, catNorm)
	if err != nil {
		return err
	}

	sensitiveRoots := buildSensitiveRootLiterals(run.LocalRoot)

	if fmtNorm == ExportFormatJSON {
		return s.writeJSONReport(w, *run, catNorm, items, sensitiveRoots)
	}
	return writeCSVReport(w, items, sensitiveRoots)
}

func (s *Service) loadExportItems(ctx context.Context, runID, category string) ([]Item, error) {
	query := `
		SELECT id, run_id, category, rel_path, remote_path, local_size, remote_size,
		       local_sha1, remote_sha1, remote_file_id, remote_pick_code, note
		FROM compare_items
		WHERE run_id = ?`
	args := []any{runID}
	if category != "" {
		query += " AND category = ?"
		args = append(args, category)
	}
	query += " ORDER BY id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query compare_items for export: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Item, 0)
	for rows.Next() {
		var it Item
		if scanErr := rows.Scan(
			&it.ID, &it.RunID, &it.Category, &it.RelPath, &it.RemotePath,
			&it.LocalSize, &it.RemoteSize, &it.LocalSHA1, &it.RemoteSHA1,
			&it.RemoteFileID, &it.RemotePickCode, &it.Note,
		); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Service) writeJSONReport(w io.Writer, run Run, categoryFilter string, items []Item, sensitiveRoots []string) error {
	exportItems := make([]ExportItem, 0, len(items))
	for _, it := range items {
		exportItems = append(exportItems, ExportItem{
			Category:       it.Category,
			RelPath:        stripSensitiveLiterals(it.RelPath, sensitiveRoots),
			RemotePath:     stripSensitiveLiterals(it.RemotePath, sensitiveRoots),
			LocalSize:      it.LocalSize,
			RemoteSize:     it.RemoteSize,
			LocalSHA1:      it.LocalSHA1,
			RemoteSHA1:     it.RemoteSHA1,
			RemoteFileID:   it.RemoteFileID,
			RemotePickCode: it.RemotePickCode,
			Note:           sanitizeExportText(it.Note, sensitiveRoots),
		})
	}

	doc := ExportReportDocument{
		Meta: ExportReportMeta{
			RunID:                 run.ID,
			AccountID:             run.AccountID,
			SnapshotID:            run.SnapshotID,
			SyncJobID:             run.SyncJobID,
			SourceMountStatus:     run.SourceMountStatus,
			SourceWritableWarning: run.SourceWritableWarning,
			RemoteCID:             run.RemoteCID,
			RemotePathDisplay:     stripSensitiveLiterals(run.RemotePathDisplay, sensitiveRoots),
			VerifySHA1:            run.VerifySHA1,
			Status:                run.Status,
			CategoryFilter:        categoryFilter,
			LocalFilesScanned:     run.LocalFilesScanned,
			RemoteFilesLoaded:     run.RemoteFilesLoaded,
			MatchedCount:          run.MatchedCount,
			MatchedBytes:          run.MatchedBytes,
			LocalOnlyCount:        run.LocalOnlyCount,
			LocalOnlyBytes:        run.LocalOnlyBytes,
			RemoteOnlyCount:       run.RemoteOnlyCount,
			RemoteOnlyBytes:       run.RemoteOnlyBytes,
			ConflictSHA1Count:     run.ConflictSHA1Count,
			ConflictSHA1Bytes:     run.ConflictSHA1Bytes,
			MovedOrRenamedCount:   run.MovedOrRenamedCount,
			MovedOrRenamedBytes:   run.MovedOrRenamedBytes,
			ErrorMessage:          sanitizeExportText(run.ErrorMessage, sensitiveRoots),
			StartedAt:             run.StartedAt,
			FinishedAt:            run.FinishedAt,
			ExportedAt:            s.now().UTC(),
		},
		Items: exportItems,
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

func writeCSVReport(w io.Writer, items []Item, sensitiveRoots []string) error {
	cw := csv.NewWriter(w)
	header := []string{
		"category",
		"rel_path",
		"remote_path",
		"local_size",
		"remote_size",
		"local_sha1",
		"remote_sha1",
		"remote_file_id",
		"remote_pick_code",
		"note",
	}
	if err := cw.Write(header); err != nil {
		return err
	}

	for _, it := range items {
		record := []string{
			sanitizeCSVFormula(it.Category),
			sanitizeCSVFormula(stripSensitiveLiterals(it.RelPath, sensitiveRoots)),
			sanitizeCSVFormula(stripSensitiveLiterals(it.RemotePath, sensitiveRoots)),
			strconv.FormatInt(it.LocalSize, 10),
			strconv.FormatInt(it.RemoteSize, 10),
			sanitizeCSVFormula(it.LocalSHA1),
			sanitizeCSVFormula(it.RemoteSHA1),
			sanitizeCSVFormula(it.RemoteFileID),
			sanitizeCSVFormula(it.RemotePickCode),
			sanitizeCSVFormula(sanitizeExportText(it.Note, sensitiveRoots)),
		}
		if err := cw.Write(record); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func buildSensitiveRootLiterals(localRoot string) []string {
	var out []string
	add := func(s string) {
		trimmed := strings.TrimSpace(s)
		if len(trimmed) < 2 {
			return
		}
		for _, existing := range out {
			if existing == trimmed {
				return
			}
		}
		out = append(out, trimmed)
	}
	add(localRoot)
	if cleaned := filepath.Clean(strings.TrimSpace(localRoot)); cleaned != "" && cleaned != "." && cleaned != "/" {
		add(cleaned)
	}
	if slash := filepath.ToSlash(strings.TrimSpace(localRoot)); slash != "" && slash != "." && slash != "/" {
		add(slash)
	}
	return out
}

func stripSensitiveLiterals(s string, sensitiveRoots []string) string {
	out := s
	for _, root := range sensitiveRoots {
		if strings.Contains(out, root) {
			out = strings.ReplaceAll(out, root, "[REDACTED]")
		}
	}
	return out
}

func sanitizeExportText(s string, sensitiveRoots []string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return redact.SanitizeHostPaths(s, sensitiveRoots...)
}

// sanitizeCSVFormula 对以电子表格公式触发字符开头的值追加前导单引号，彻底防止 CSV/Excel 公式注入。
func sanitizeCSVFormula(cell string) string {
	if cell == "" {
		return ""
	}
	first := cell[0]
	if isCSVFormulaTrigger(first) || first == '\t' || first == '\r' || first == '\n' {
		return "'" + cell
	}
	trimmedLeft := strings.TrimLeft(cell, " \t\r\n")
	if trimmedLeft != "" && isCSVFormulaTrigger(trimmedLeft[0]) {
		return "'" + cell
	}
	return cell
}

func isCSVFormulaTrigger(b byte) bool {
	return b == '=' || b == '+' || b == '-' || b == '@'
}
