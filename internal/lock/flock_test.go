package lock

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestAcquireAndConcurrentReject(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "115deck.lock")

	first, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("first Acquire failed: %v", err)
	}
	if !first.Held() {
		t.Fatalf("expected first lock to report Held=true")
	}

	// 同目录再次申请必须立即被拒绝。
	second, err := Acquire(lockPath)
	if !errors.Is(err, ErrAlreadyLocked) {
		if second != nil {
			_ = second.Release()
		}
		t.Fatalf("expected ErrAlreadyLocked on second Acquire, got: %v", err)
	}

	// 并发多协程争抢同一个锁时，仅释放后允许重新获取。
	if err := first.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if first.Held() {
		t.Fatalf("expected Held=false after Release")
	}

	const goroutines = 16
	var acquiredCount atomic.Int32
	var wg sync.WaitGroup
	locks := make(chan *FileLock, goroutines)

	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fl, acquireErr := Acquire(lockPath)
			if acquireErr == nil {
				acquiredCount.Add(1)
				locks <- fl
			} else if !errors.Is(acquireErr, ErrAlreadyLocked) {
				t.Errorf("unexpected error during contention: %v", acquireErr)
			}
		}()
	}
	wg.Wait()
	close(locks)

	if acquiredCount.Load() != 1 {
		t.Fatalf("expected exactly 1 goroutine to hold flock, got %d", acquiredCount.Load())
	}
	for fl := range locks {
		if err := fl.Release(); err != nil {
			t.Fatalf("release winner lock failed: %v", err)
		}
	}
}

func TestSubprocessRejectWhenLocked(t *testing.T) {
	if target := os.Getenv("DECK_TEST_LOCK_HELPER_PATH"); target != "" {
		fl, err := Acquire(target)
		if err != nil {
			if errors.Is(err, ErrAlreadyLocked) {
				os.Exit(42)
			}
			os.Exit(1)
		}
		_ = fl.Release()
		os.Exit(0)
	}

	lockPath := filepath.Join(t.TempDir(), "115deck.lock")
	fl, err := Acquire(lockPath)
	if err != nil {
		t.Fatalf("parent Acquire failed: %v", err)
	}
	defer func() { _ = fl.Release() }()

	cmd := exec.Command(os.Args[0], "-test.run=^TestSubprocessRejectWhenLocked$")
	cmd.Env = append(os.Environ(), "DECK_TEST_LOCK_HELPER_PATH="+lockPath)
	err = cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("expected child process exit code 42 (ErrAlreadyLocked), got err=%v", err)
	}
}
