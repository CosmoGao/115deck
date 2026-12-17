package db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// PragmaStatus 记录关键 SQLite PRAGMA 实时生效值。
type PragmaStatus struct {
	JournalMode string `json:"journal_mode"`
	ForeignKeys bool   `json:"foreign_keys"`
	BusyTimeout int    `json:"busy_timeout"`
	Synchronous int    `json:"synchronous"`
}

// DB 封装 SQLite 数据库句柄。
type DB struct {
	*sql.DB
	path string
}

// Open 打开 SQLite 数据库并强制启用 WAL、外键约束、busy_timeout 与 FULL 同步模式。
func Open(ctx context.Context, path string) (*DB, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("database path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database parent directory: %w", err)
	}

	dsn := buildDSN(path)
	raw, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}

	// 单容器场景下限制连接池规模；每条连接均由 DSN _pragma 自动配置一致的参数。
	raw.SetMaxOpenConns(4)
	raw.SetMaxIdleConns(4)

	d := &DB{DB: raw, path: path}
	if err := d.PingContext(ctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}

	// 显式确保关键 PRAGMA 生效。
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA synchronous = FULL;",
	}
	for _, stmt := range pragmas {
		if _, err := d.ExecContext(ctx, stmt); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("apply %q: %w", stmt, err)
		}
	}

	return d, nil
}

func buildDSN(path string) string {
	u := &url.URL{
		Scheme: "file",
		Path:   filepath.ToSlash(path),
	}
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(FULL)")
	u.RawQuery = q.Encode()
	return u.String()
}

// Path 返回数据库文件路径。
func (d *DB) Path() string {
	return d.path
}

// InspectPragmas 读取当前连接的 SQLite PRAGMA 生效值。
func (d *DB) InspectPragmas(ctx context.Context) (PragmaStatus, error) {
	var st PragmaStatus
	var fk int
	if err := d.QueryRowContext(ctx, "PRAGMA journal_mode;").Scan(&st.JournalMode); err != nil {
		return st, fmt.Errorf("read journal_mode: %w", err)
	}
	st.JournalMode = strings.ToLower(strings.TrimSpace(st.JournalMode))
	if err := d.QueryRowContext(ctx, "PRAGMA foreign_keys;").Scan(&fk); err != nil {
		return st, fmt.Errorf("read foreign_keys: %w", err)
	}
	st.ForeignKeys = fk == 1
	if err := d.QueryRowContext(ctx, "PRAGMA busy_timeout;").Scan(&st.BusyTimeout); err != nil {
		return st, fmt.Errorf("read busy_timeout: %w", err)
	}
	if err := d.QueryRowContext(ctx, "PRAGMA synchronous;").Scan(&st.Synchronous); err != nil {
		return st, fmt.Errorf("read synchronous: %w", err)
	}
	return st, nil
}
