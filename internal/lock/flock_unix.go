//go:build unix

package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// ErrAlreadyLocked 表示同一数据目录已被其他活跃实例持有独占锁。
var ErrAlreadyLocked = errors.New("data directory is already locked by another 115deck instance")

// FileLock 表示持有的进程级独占文件锁。
type FileLock struct {
	mu   sync.Mutex
	path string
	file *os.File
	held bool
}

// Acquire 以非阻塞独占模式申请指定路径的 flock 锁。
// 若已有活跃实例持有锁，立即返回包含 ErrAlreadyLocked 的明确错误。
func Acquire(path string) (*FileLock, error) {
	if path == "" {
		return nil, errors.New("lock path must not be empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock parent directory: %w", err)
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", path, err)
	}

	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("%w (%s): refusing to start concurrent instance sharing the same data directory", ErrAlreadyLocked, path)
		}
		return nil, fmt.Errorf("acquire flock on %s: %w", path, err)
	}

	// 记录当前持有锁的 PID 以便排障（非锁判断依据）。
	_ = f.Truncate(0)
	_, _ = f.Seek(0, 0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	_ = f.Sync()

	return &FileLock{
		path: path,
		file: f,
		held: true,
	}, nil
}

// Release 释放文件锁并关闭文件句柄，可安全重复调用。
func (l *FileLock) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held || l.file == nil {
		return nil
	}
	unlockErr := unix.Flock(int(l.file.Fd()), unix.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	l.held = false
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}

// Held 返回当前锁是否仍处于持有状态。
func (l *FileLock) Held() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held
}

// Path 返回锁文件路径。
func (l *FileLock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}
