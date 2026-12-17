package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/CosmoGao/115deck/internal/db"
	"github.com/google/uuid"
)

// 定宽 UTC 纳秒时间戳格式，确保 SQLite 字符串字典序与真实时间序严格一致。
const utcTimestampLayout = "2006-01-02T15:04:05.000000000Z"

// CheckpointStore 定义分片断点持久化接口。
type CheckpointStore interface {
	// GetValid 按 file_index_id 查询未过期且与当前目标匹配的断点记录；
	// 若不存在则返回 (nil, nil)；若存在但已过期、损坏或与当前目标不匹配，原子清理旧记录并返回 (nil, nil)。
	GetValid(ctx context.Context, fileIndexID string, match CheckpointMatch) (*UploadCheckpoint, error)
	// Save 原子写入或替换 file_index_id 对应的断点记录。
	Save(ctx context.Context, cp *UploadCheckpoint) error
	// AppendPart 持久化新增/更新单个已完成分片的 ETag，并在单事务内保持按 part_number 升序去重。
	AppendPart(ctx context.Context, fileIndexID string, part UploadedPart, expiresAt time.Time) error
	// Delete 按 file_index_id 原子删除断点记录。
	Delete(ctx context.Context, fileIndexID string) error
	// DeleteExpired 批量清理已过期断点记录，返回删除条数。
	DeleteExpired(ctx context.Context) (int64, error)
}

// SQLiteCheckpointStore 基于 SQLite upload_checkpoints 表实现 CheckpointStore。
type SQLiteCheckpointStore struct {
	db  *db.DB
	now func() time.Time
}

// NewSQLiteCheckpointStore 创建基于 SQLite 的分片断点存储实例。
func NewSQLiteCheckpointStore(database *db.DB) *SQLiteCheckpointStore {
	return &SQLiteCheckpointStore{
		db:  database,
		now: func() time.Time { return time.Now().UTC() },
	}
}

// WithClock 注入自定义时钟（主要用于单元测试覆盖过期清理逻辑）。
func (s *SQLiteCheckpointStore) WithClock(now func() time.Time) *SQLiteCheckpointStore {
	if now != nil {
		s.now = now
	}
	return s
}

// GetValid 查询未过期且匹配目标的断点记录；若旧断点失效或目标变更则原子删除并返回 (nil, nil)。
func (s *SQLiteCheckpointStore) GetValid(ctx context.Context, fileIndexID string, match CheckpointMatch) (*UploadCheckpoint, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(fileIndexID) == "" {
		return nil, nil
	}

	var (
		cp           UploadCheckpoint
		partsJSON    string
		expiresAtStr string
		createdAtStr string
		updatedAtStr string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT id, file_index_id, oss_upload_id, bucket, object_key, endpoint,
		       part_size, file_size, full_sha1, uploaded_parts_json,
		       expires_at, created_at, updated_at
		FROM upload_checkpoints
		WHERE file_index_id = ?
	`, fileIndexID).Scan(
		&cp.ID,
		&cp.FileIndexID,
		&cp.UploadID,
		&cp.Bucket,
		&cp.ObjectKey,
		&cp.Endpoint,
		&cp.PartSize,
		&cp.FileSize,
		&cp.FullSHA1,
		&partsJSON,
		&expiresAtStr,
		&createdAtStr,
		&updatedAtStr,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query upload checkpoint %q: %w", fileIndexID, err)
	}

	expiresAt, expErr := time.Parse(time.RFC3339Nano, expiresAtStr)
	createdAt, _ := time.Parse(time.RFC3339Nano, createdAtStr)
	updatedAt, _ := time.Parse(time.RFC3339Nano, updatedAtStr)
	cp.ExpiresAt = expiresAt
	cp.CreatedAt = createdAt
	cp.UpdatedAt = updatedAt

	// 校验未过期、核心字段完整、分片数合法、与当前目标一致、JSON 可解析。
	if expErr != nil || !expiresAt.After(s.now()) || !checkpointMatches(&cp, match) {
		if delErr := s.Delete(ctx, fileIndexID); delErr != nil {
			return nil, fmt.Errorf("cleanup stale checkpoint %q: %w", fileIndexID, delErr)
		}
		return nil, nil
	}

	var parts []UploadedPart
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		if delErr := s.Delete(ctx, fileIndexID); delErr != nil {
			return nil, fmt.Errorf("cleanup corrupted checkpoint %q: %w", fileIndexID, delErr)
		}
		return nil, nil
	}

	totalParts, err := CalculatePartCount(cp.FileSize, cp.PartSize)
	if err != nil {
		if delErr := s.Delete(ctx, fileIndexID); delErr != nil {
			return nil, fmt.Errorf("cleanup invalid-partsize checkpoint %q: %w", fileIndexID, delErr)
		}
		return nil, nil
	}

	normalized, valid := normalizeAndValidateParts(parts, totalParts)
	if !valid {
		if delErr := s.Delete(ctx, fileIndexID); delErr != nil {
			return nil, fmt.Errorf("cleanup invalid-parts checkpoint %q: %w", fileIndexID, delErr)
		}
		return nil, nil
	}
	cp.UploadedParts = normalized
	return &cp, nil
}

// Save 原子写入或替换指定 file_index_id 的分片断点记录。
func (s *SQLiteCheckpointStore) Save(ctx context.Context, cp *UploadCheckpoint) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cp == nil {
		return fmt.Errorf("checkpoint must not be nil")
	}
	if strings.TrimSpace(cp.FileIndexID) == "" {
		return fmt.Errorf("checkpoint file_index_id must not be empty")
	}
	if strings.TrimSpace(cp.UploadID) == "" {
		return fmt.Errorf("checkpoint oss_upload_id must not be empty")
	}
	if strings.TrimSpace(cp.Bucket) == "" || strings.TrimSpace(cp.ObjectKey) == "" {
		return fmt.Errorf("checkpoint bucket and object_key must not be empty")
	}
	if cp.PartSize <= 0 {
		return fmt.Errorf("checkpoint part_size must be positive")
	}

	now := s.now()
	if cp.ID == "" {
		cp.ID = uuid.NewString()
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now
	if cp.ExpiresAt.IsZero() {
		cp.ExpiresAt = now.Add(defaultCheckpointTTL)
	}

	parts := deduplicateSortParts(cp.UploadedParts)
	partsJSON, err := json.Marshal(parts)
	if err != nil {
		return fmt.Errorf("marshal uploaded_parts_json: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO upload_checkpoints (
			id, file_index_id, oss_upload_id, bucket, object_key, endpoint,
			part_size, file_size, full_sha1, uploaded_parts_json,
			expires_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(file_index_id) DO UPDATE SET
			oss_upload_id = excluded.oss_upload_id,
			bucket = excluded.bucket,
			object_key = excluded.object_key,
			endpoint = excluded.endpoint,
			part_size = excluded.part_size,
			file_size = excluded.file_size,
			full_sha1 = excluded.full_sha1,
			uploaded_parts_json = excluded.uploaded_parts_json,
			expires_at = excluded.expires_at,
			updated_at = excluded.updated_at
	`,
		cp.ID,
		cp.FileIndexID,
		cp.UploadID,
		cp.Bucket,
		cp.ObjectKey,
		normalizeEndpoint(cp.Endpoint),
		cp.PartSize,
		cp.FileSize,
		strings.ToUpper(strings.TrimSpace(cp.FullSHA1)),
		string(partsJSON),
		formatTimestamp(cp.ExpiresAt),
		formatTimestamp(cp.CreatedAt),
		formatTimestamp(cp.UpdatedAt),
	)
	if err != nil {
		return fmt.Errorf("upsert upload checkpoint %q: %w", cp.FileIndexID, err)
	}
	return nil
}

// AppendPart 在单 SQLite BEGIN IMMEDIATE 事务内原子追加/更新单个已完成分片并落盘 ETag。
func (s *SQLiteCheckpointStore) AppendPart(ctx context.Context, fileIndexID string, part UploadedPart, expiresAt time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(fileIndexID) == "" {
		return fmt.Errorf("checkpoint file_index_id must not be empty")
	}
	if part.PartNumber <= 0 || strings.TrimSpace(part.ETag) == "" {
		return fmt.Errorf("invalid uploaded part: part_number=%d etag=%q", part.PartNumber, part.ETag)
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire sqlite conn: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin append part tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var (
		partsJSON    string
		currentExpAt string
	)
	err = conn.QueryRowContext(ctx, `
		SELECT uploaded_parts_json, expires_at
		FROM upload_checkpoints
		WHERE file_index_id = ?
	`, fileIndexID).Scan(&partsJSON, &currentExpAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("upload checkpoint %q not found", fileIndexID)
	}
	if err != nil {
		return fmt.Errorf("read upload checkpoint %q: %w", fileIndexID, err)
	}

	var parts []UploadedPart
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return fmt.Errorf("unmarshal uploaded_parts_json for %q: %w", fileIndexID, err)
	}

	parts = append(parts, part)
	parts = deduplicateSortParts(parts)
	encoded, err := json.Marshal(parts)
	if err != nil {
		return fmt.Errorf("marshal uploaded_parts_json for %q: %w", fileIndexID, err)
	}

	nowStr := formatTimestamp(s.now())
	expStr := currentExpAt
	if !expiresAt.IsZero() {
		expStr = formatTimestamp(expiresAt)
	}

	if _, err := conn.ExecContext(ctx, `
		UPDATE upload_checkpoints
		SET uploaded_parts_json = ?, expires_at = ?, updated_at = ?
		WHERE file_index_id = ?
	`, string(encoded), expStr, nowStr, fileIndexID); err != nil {
		return fmt.Errorf("update upload checkpoint %q: %w", fileIndexID, err)
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit append part tx: %w", err)
	}
	committed = true
	return nil
}

// Delete 原子清理指定 file_index_id 的断点记录。
func (s *SQLiteCheckpointStore) Delete(ctx context.Context, fileIndexID string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(fileIndexID) == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM upload_checkpoints WHERE file_index_id = ?`, fileIndexID); err != nil {
		return fmt.Errorf("delete upload checkpoint %q: %w", fileIndexID, err)
	}
	return nil
}

// DeleteExpired 清理所有已过期的断点记录。
func (s *SQLiteCheckpointStore) DeleteExpired(ctx context.Context) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM upload_checkpoints WHERE expires_at <= ?`, formatTimestamp(s.now()))
	if err != nil {
		return 0, fmt.Errorf("delete expired upload checkpoints: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count expired upload checkpoints: %w", err)
	}
	return n, nil
}

func checkpointMatches(cp *UploadCheckpoint, match CheckpointMatch) bool {
	if cp == nil || strings.TrimSpace(cp.UploadID) == "" || cp.PartSize <= 0 {
		return false
	}
	if match.Bucket != "" && cp.Bucket != match.Bucket {
		return false
	}
	if match.ObjectKey != "" && cp.ObjectKey != match.ObjectKey {
		return false
	}
	if match.Endpoint != "" && cp.Endpoint != "" {
		if normalizeEndpoint(cp.Endpoint) != normalizeEndpoint(match.Endpoint) {
			return false
		}
	}
	if match.FileSize > 0 && cp.FileSize != match.FileSize {
		return false
	}
	if match.FullSHA1 != "" && cp.FullSHA1 != "" {
		if !strings.EqualFold(strings.TrimSpace(cp.FullSHA1), strings.TrimSpace(match.FullSHA1)) {
			return false
		}
	}
	return true
}

func normalizeAndValidateParts(parts []UploadedPart, totalParts int32) ([]UploadedPart, bool) {
	byNum := make(map[int32]UploadedPart, len(parts))
	for _, p := range parts {
		if p.PartNumber <= 0 || p.PartNumber > totalParts || strings.TrimSpace(p.ETag) == "" {
			return nil, false
		}
		byNum[p.PartNumber] = p
	}
	out := make([]UploadedPart, 0, len(byNum))
	for _, p := range byNum {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PartNumber < out[j].PartNumber
	})
	return out, true
}

func deduplicateSortParts(parts []UploadedPart) []UploadedPart {
	if len(parts) == 0 {
		return []UploadedPart{}
	}
	byNum := make(map[int32]UploadedPart, len(parts))
	for _, p := range parts {
		byNum[p.PartNumber] = p
	}
	out := make([]UploadedPart, 0, len(byNum))
	for _, p := range byNum {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PartNumber < out[j].PartNumber
	})
	return out
}

func normalizeEndpoint(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.TrimRight(trimmed, "/")
	if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		return strings.TrimRight(u.String(), "/")
	}
	return strings.ToLower(trimmed)
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(utcTimestampLayout)
}
