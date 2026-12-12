//go:build !unix && !windows

package filelock

import "os"

const (
	PublishLockFileName = "PUBLISH.lock"
	BuildLockFileName   = ".build.lock"
)

type Lock struct{}

func LockBlocking(string) (*Lock, error) { return &Lock{}, nil }

func TryLockIfExists(path string) (*Lock, bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &Lock{}, true, nil
}

func (*Lock) Unlock() error { return nil }
