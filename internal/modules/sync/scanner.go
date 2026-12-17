package syncmod

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/CosmoGao/115deck/internal/events"
	"github.com/CosmoGao/115deck/internal/transfer"
)

// ScannerConfig 配置只读安全扫描器。
type ScannerConfig struct {
	DB                        *db.DB
	CheckpointStore           transfer.CheckpointStore
	EventBus                  events.Bus
	SmallFileBytes            int64
	SmallFileDensityThreshold int
	Clock                     func() time.Time
}

// ScanStats 记录单次只读扫描的增量统计结果。
type ScanStats struct {
	Mount                 MountCheckResult
	ScannedFiles          int64
	SkippedUnchanged      int64
	ExcludedEntries       int64
	PendingQueued         int64
	NamingBlocked         int64
	HighDensityDirs       []string
	SourceWritableWarning bool
}

// Scanner 以严格只读方式遍历本地源目录、执行排除过滤与命名预检，并增量更新 local_file_index。
type Scanner struct {
	db                        *db.DB
	checkpointStore           transfer.CheckpointStore
	eventBus                  events.Bus
	smallFileBytes            int64
	smallFileDensityThreshold int
	now                       func() time.Time
}

// NewScanner 创建只读安全扫描器。
func NewScanner(cfg ScannerConfig) *Scanner {
	sfBytes := cfg.SmallFileBytes
	if sfBytes <= 0 {
		sfBytes = DefaultSmallFileBytes
	}
	sfThreshold := cfg.SmallFileDensityThreshold
	if sfThreshold <= 0 {
		sfThreshold = DefaultSmallFileDensityThreshold
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	return &Scanner{
		db:                        cfg.DB,
		checkpointStore:           cfg.CheckpointStore,
		eventBus:                  cfg.EventBus,
		smallFileBytes:            sfBytes,
		smallFileDensityThreshold: sfThreshold,
		now:                       clock,
	}
}

// SetSmallFileDensityThreshold 热更新单目录小文件密度预警阈值。
func (s *Scanner) SetSmallFileDensityThreshold(threshold int) {
	if threshold > 0 {
		s.smallFileDensityThreshold = threshold
	}
}

type existingIndexRow struct {
	ID             string
	RelPath        string
	Size           int64
	MtimeNS        int64
	PreSHA1        string
	FullSHA1       string
	SyncState      string
	ConflictReason string
	NamingIssue    string
}

// Scan 对同步任务源目录执行只读扫描与增量索引更新（绝不向源目录写入或删除任何内容）。
func (s *Scanner) Scan(ctx context.Context, job Job, runID string) (*ScanStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	mountRes := CheckSourceMount(job.LocalRoot)
	if !mountRes.Exists || !mountRes.IsDir {
		return nil, fmt.Errorf("source directory unavailable: %s", mountRes.Message)
	}

	matcher, err := NewExcludeMatcher(job.ExcludeRules)
	if err != nil {
		return nil, err
	}

	existingMap, err := s.loadExistingIndex(ctx, job.ID)
	if err != nil {
		return nil, err
	}

	stats := &ScanStats{
		Mount:                 mountRes,
		SourceWritableWarning: mountRes.SourceWritableWarning,
	}

	if mountRes.SourceWritableWarning {
		_ = s.recordAudit(ctx, job.AccountID, job.ID, runID, "sync", "warning", "sync.source_writable",
			fmt.Sprintf("同步任务「%s」源目录未以只读挂载（status=%s），已按只读策略执行扫描且绝不写入源盘", job.Name, mountRes.Status),
			map[string]any{"mount_status": mountRes.Status})
	}

	siblingsByParent := make(map[string][]string)
	smallFileCounts := make(map[string]int)
	seenRelPaths := make(map[string]struct{})

	var walkDir func(absDir, relDir string) error
	walkDir = func(absDir, relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(absDir)
		if err != nil {
			return fmt.Errorf("read directory read-only: %w", err)
		}

		// 先收集本目录全部非排除的同级名称，用于去空格撞名检测。
		siblings := make([]string, 0, len(entries))
		for _, entry := range entries {
			name := entry.Name()
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			if entry.IsDir() {
				if matcher.ShouldExcludeDir(childRel, name) {
					continue
				}
			} else {
				if matcher.ShouldExcludeFile(childRel, name) {
					continue
				}
			}
			siblings = append(siblings, name)
		}
		siblingsByParent[relDir] = siblings

		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			childAbs := filepath.Join(absDir, name)

			// 跳过符号链接与非普通文件，杜绝符号链接循环或越界读取。
			entryType := entry.Type()
			if entryType&os.ModeSymlink != 0 {
				stats.ExcludedEntries++
				continue
			}

			if entry.IsDir() {
				if matcher.ShouldExcludeDir(childRel, name) {
					stats.ExcludedEntries++
					continue
				}
				if err := walkDir(childAbs, childRel); err != nil {
					return err
				}
				continue
			}

			if !entryType.IsRegular() {
				stats.ExcludedEntries++
				continue
			}
			if matcher.ShouldExcludeFile(childRel, name) {
				stats.ExcludedEntries++
				continue
			}

			info, infoErr := entry.Info()
			if infoErr != nil {
				return fmt.Errorf("stat source file %q: %w", childRel, infoErr)
			}
			size := info.Size()
			mtimeNS := info.ModTime().UTC().UnixNano()

			if job.MinFileSizeBytes > 0 && size < job.MinFileSizeBytes {
				stats.ExcludedEntries++
				continue
			}

			stats.ScannedFiles++
			seenRelPaths[childRel] = struct{}{}
			if size < s.smallFileBytes {
				dirKey := relDir
				if dirKey == "" {
					dirKey = "."
				}
				smallFileCounts[dirKey]++
			}

			if err := s.reconcileFile(ctx, job, runID, childRel, size, mtimeNS, siblingsByParent, existingMap, stats); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walkDir(job.LocalRoot, ""); err != nil {
		return nil, err
	}

	// 若本地源端已移除或被新排除规则过滤掉此前尚未同步的文件，将其本地索引标为 skipped（云端严格只增不删）。
	nowStr := s.now().UTC().Format(utcTimestampLayout)
	for relPath, row := range existingMap {
		if _, present := seenRelPaths[relPath]; present {
			continue
		}
		switch row.SyncState {
		case FileStatePending, FileStateUploading, FileStateFailed, FileStateNamingBlocked:
			_, _ = s.db.ExecContext(ctx, `
				UPDATE local_file_index
				SET sync_state = ?, updated_at = ?
				WHERE id = ?`,
				FileStateSkipped, nowStr, row.ID,
			)
		}
	}

	// 单目录小文件密度预警（写入 audit_events，仅使用相对目录，绝不泄露宿主机根路径）。
	for relDir, count := range smallFileCounts {
		if count > s.smallFileDensityThreshold {
			stats.HighDensityDirs = append(stats.HighDensityDirs, relDir)
			_ = s.recordAudit(ctx, job.AccountID, job.ID, runID, "sync", "warning", "sync.small_file_density",
				fmt.Sprintf("目录 %q 含 %d 个小于 %d KiB 的小文件（超过阈值 %d），可能增加 115 接口调用频次",
					relDir, count, s.smallFileBytes/1024, s.smallFileDensityThreshold),
				map[string]any{
					"rel_dir":        relDir,
					"small_files":    count,
					"threshold":      s.smallFileDensityThreshold,
					"size_limit_kib": s.smallFileBytes / 1024,
				})
		}
	}

	return stats, nil
}

func (s *Scanner) reconcileFile(
	ctx context.Context,
	job Job,
	runID string,
	relPath string,
	size int64,
	mtimeNS int64,
	siblingsByParent map[string][]string,
	existingMap map[string]existingIndexRow,
	stats *ScanStats,
) error {
	now := s.now()
	nowStr := now.UTC().Format(utcTimestampLayout)
	existing, hasExisting := existingMap[relPath]

	// 1. 命名兼容性只读预检（绝不修改本地文件、绝不盲目上传）。
	namingRes := CheckNaming(relPath, siblingsByParent)
	if !namingRes.Valid {
		issueText := namingRes.FormattedIssue()
		// 若该文件此前已被管理员标记已知晓且本地未变化，则继续保持 acknowledged 且绝不上传。
		if hasExisting && existing.SyncState == FileStateAcknowledged &&
			existing.Size == size && existing.MtimeNS == mtimeNS && existing.NamingIssue == issueText {
			stats.SkippedUnchanged++
			return nil
		}

		isNewOrChanged := !hasExisting || existing.SyncState != FileStateNamingBlocked || existing.NamingIssue != issueText
		id := uuid.NewString()
		if hasExisting {
			id = existing.ID
		}
		if err := s.upsertNamingBlocked(ctx, id, job.ID, relPath, size, mtimeNS, issueText, nowStr); err != nil {
			return err
		}
		stats.NamingBlocked++
		if isNewOrChanged {
			_ = s.recordAudit(ctx, job.AccountID, job.ID, runID, "sync", "warning", "sync.naming_blocked",
				fmt.Sprintf("命名预检拦截 %q：%s", relPath, issueText),
				map[string]any{
					"rel_path":   relPath,
					"codes":      namingRes.Codes,
					"suggestion": namingRes.Suggestion,
				})
			if s.eventBus != nil {
				s.eventBus.Publish(events.Event{
					Type:      EventIssueDetected,
					Timestamp: now,
					Payload: map[string]any{
						"job_id":     job.ID,
						"run_id":     runID,
						"file_id":    id,
						"rel_path":   relPath,
						"issue_type": FileStateNamingBlocked,
						"reason":     namingRes.Reason,
						"suggestion": namingRes.Suggestion,
					},
				})
			}
		}
		return nil
	}

	// 2. 增量比对 local_file_index：(rel_path, size, mtime_ns) 与已 synced 一致时直接跳过（零哈希、零网络）。
	if hasExisting && existing.Size == size && existing.MtimeNS == mtimeNS {
		switch existing.SyncState {
		case FileStateSynced:
			stats.SkippedUnchanged++
			return nil
		case FileStateConflict, FileStateAcknowledged:
			// 已记录的同名异哈希冲突或已确认记录在本地文件未修改前保持原态、不重复上传。
			stats.SkippedUnchanged++
			return nil
		case FileStatePending, FileStateUploading, FileStateFailed:
			// 保留既有行 ID、已缓存 SHA-1 与 upload_checkpoints 断点，确保重启/重试可复用断点续传！
			if existing.SyncState != FileStatePending {
				if _, err := s.db.ExecContext(ctx, `
					UPDATE local_file_index
					SET sync_state = ?, last_error = '', updated_at = ?
					WHERE id = ?`,
					FileStatePending, nowStr, existing.ID,
				); err != nil {
					return fmt.Errorf("reset pending state for %q: %w", relPath, err)
				}
			}
			stats.PendingQueued++
			return nil
		}
	}

	// 3. 新文件、本地已修改文件（size/mtime_ns 变更）或曾命名拦截现已修复的文件：标记为 pending 并清理过期哈希/断点。
	id := uuid.NewString()
	if hasExisting {
		id = existing.ID
		if s.checkpointStore != nil {
			_ = s.checkpointStore.Delete(ctx, id)
		}
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO local_file_index (
			id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1,
			sync_state, remote_file_id, remote_pick_code, conflict_reason, naming_issue, last_error, updated_at
		) VALUES (?, ?, ?, ?, ?, '', '', ?, '', '', '', '', '', ?)
		ON CONFLICT(job_id, rel_path) DO UPDATE SET
			size = excluded.size,
			mtime_ns = excluded.mtime_ns,
			pre_sha1 = '',
			full_sha1 = '',
			sync_state = excluded.sync_state,
			conflict_reason = '',
			naming_issue = '',
			last_error = '',
			updated_at = excluded.updated_at`,
		id, job.ID, relPath, size, mtimeNS, FileStatePending, nowStr,
	); err != nil {
		return fmt.Errorf("upsert pending local_file_index %q: %w", relPath, err)
	}
	stats.PendingQueued++
	return nil
}

func (s *Scanner) upsertNamingBlocked(ctx context.Context, id, jobID, relPath string, size, mtimeNS int64, issueText, nowStr string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO local_file_index (
			id, job_id, rel_path, size, mtime_ns, pre_sha1, full_sha1,
			sync_state, remote_file_id, remote_pick_code, conflict_reason, naming_issue, last_error, updated_at
		) VALUES (?, ?, ?, ?, ?, '', '', ?, '', '', '', ?, '', ?)
		ON CONFLICT(job_id, rel_path) DO UPDATE SET
			size = excluded.size,
			mtime_ns = excluded.mtime_ns,
			sync_state = excluded.sync_state,
			naming_issue = excluded.naming_issue,
			last_error = '',
			updated_at = excluded.updated_at`,
		id, jobID, relPath, size, mtimeNS, FileStateNamingBlocked, issueText, nowStr,
	)
	if err != nil {
		return fmt.Errorf("upsert naming_blocked %q: %w", relPath, err)
	}
	return nil
}

func (s *Scanner) loadExistingIndex(ctx context.Context, jobID string) (map[string]existingIndexRow, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, rel_path, size, mtime_ns, pre_sha1, full_sha1, sync_state, conflict_reason, naming_issue
		FROM local_file_index
		WHERE job_id = ?`, jobID)
	if err != nil {
		return nil, fmt.Errorf("load local_file_index for job %s: %w", jobID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]existingIndexRow)
	for rows.Next() {
		var r existingIndexRow
		if err := rows.Scan(&r.ID, &r.RelPath, &r.Size, &r.MtimeNS, &r.PreSHA1, &r.FullSHA1, &r.SyncState, &r.ConflictReason, &r.NamingIssue); err != nil {
			return nil, err
		}
		out[r.RelPath] = r
	}
	return out, rows.Err()
}

func (s *Scanner) recordAudit(ctx context.Context, accountID, jobID, runID, category, severity, eventType, summary string, details map[string]any) error {
	if s.db == nil {
		return nil
	}
	detailsJSON := "{}"
	if len(details) > 0 {
		if b, err := json.Marshal(details); err == nil {
			detailsJSON = string(b)
		}
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_events (id, account_id, job_id, run_id, category, severity, event_type, summary, details_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.NewString(),
		nullableStr(accountID),
		nullableStr(jobID),
		nullableStr(runID),
		category,
		severity,
		eventType,
		summary,
		detailsJSON,
		s.now().UTC().Format(utcTimestampLayout),
	)
	return err
}

func nullableStr(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// cleanRelDir 返回规范化后的相对父目录（根目录返回 ""）。
func cleanRelDir(relPath string) string {
	dir := path.Dir(strings.ReplaceAll(relPath, "\\", "/"))
	if dir == "." || dir == "/" {
		return ""
	}
	return strings.TrimPrefix(dir, "/")
}
