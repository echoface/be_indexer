//go:build windows

package filelock

import (
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

const (
	PublishLockFileName = "PUBLISH.lock"
	BuildLockFileName   = ".build.lock"
)

// Lock holds an advisory OS file lock. Unlock is idempotent.
type Lock struct {
	f    *os.File
	once sync.Once
}

// LockBlocking creates/opens path and acquires an exclusive file lock.
func LockBlocking(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{f: f}, nil
}

// TryLockIfExists attempts a non-blocking exclusive lock on path if it exists.
func TryLockIfExists(path string) (*Lock, bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(
		windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &ol,
	)
	if err != nil {
		_ = f.Close()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, false, nil
		}
		return nil, false, err
	}
	return &Lock{f: f}, true, nil
}

// Unlock releases the lock and closes its descriptor.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	var unlockErr error
	l.once.Do(func() {
		if l.f != nil {
			var ol windows.Overlapped
			uerr := windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &ol)
			cerr := l.f.Close()
			l.f = nil
			if uerr != nil {
				unlockErr = uerr
			} else {
				unlockErr = cerr
			}
		}
	})
	return unlockErr
}
