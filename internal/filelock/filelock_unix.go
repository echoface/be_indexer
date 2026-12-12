//go:build unix

package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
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

// LockBlocking creates/opens path and acquires an exclusive advisory lock,
// retrying on EINTR.
func LockBlocking(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err == nil {
			return &Lock{f: f}, nil
		}
		if !errors.Is(err, unix.EINTR) {
			_ = f.Close()
			return nil, err
		}
	}
}

// TryLockIfExists attempts a non-blocking exclusive lock on path if it exists.
// Missing lock files return (nil, true, nil); active lock contention returns
// (nil, false, nil).
func TryLockIfExists(path string) (*Lock, bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &Lock{f: f}, true, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			_ = f.Close()
			return nil, false, nil
		}
		_ = f.Close()
		return nil, false, err
	}
}

// Unlock releases the lock and closes its descriptor. Safe to call repeatedly.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	var unlockErr error
	l.once.Do(func() {
		if l.f != nil {
			uerr := unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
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
