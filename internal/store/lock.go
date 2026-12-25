package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LockName is the exclusive watch lock file inside the store directory.
const LockName = "watch.lock"

// ErrWatchLocked is returned when another watch already holds the store lock.
var ErrWatchLocked = errors.New("另一个 watch 已在监听该目录")

// WatchLock is a held exclusive lock on a store's watch.lock. Keep it open
// for the lifetime of the watch run and Release it on every exit path.
type WatchLock struct {
	f *os.File
}

// AcquireWatchLock takes an exclusive, non-blocking OS lock on
// <watchDir>/.draftproof/watch.lock. It fails with ErrWatchLocked when
// another watch already holds the lock, without touching the snapshot log.
func AcquireWatchLock(watchDir string) (*WatchLock, error) {
	dir := filepath.Join(watchDir, DirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, LockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		if errors.Is(err, ErrWatchLocked) {
			return nil, ErrWatchLocked
		}
		return nil, fmt.Errorf("获取 watch 锁失败: %w", err)
	}
	return &WatchLock{f: f}, nil
}

// Path returns the absolute path of the lock file for this acquisition.
func (l *WatchLock) Path() string {
	if l == nil || l.f == nil {
		return ""
	}
	return l.f.Name()
}

// Release unlocks and closes the lock file. It is safe to call on a nil lock
// and more than once.
func (l *WatchLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	unlockErr := unlockFile(f)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
