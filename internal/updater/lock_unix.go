//go:build unix

package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

func acquireDirLock(ctx context.Context, pluginDir string, blocking bool) (func(), bool, error) {
	if _, err := os.Stat(pluginDir); err != nil {
		if !blocking {
			return nil, false, nil
		}
		if mkErr := os.MkdirAll(pluginDir, 0o755); mkErr != nil {
			return nil, false, mkErr
		}
	}
	lockPath := filepath.Join(pluginDir, ".update.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		if !blocking {
			return nil, false, nil
		}
		return nil, false, err
	}

	fd := int(f.Fd())
	for {
		lockErr := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if lockErr == nil {
			var once sync.Once
			release := func() {
				once.Do(func() {
					_ = syscall.Flock(fd, syscall.LOCK_UN)
					_ = f.Close()
				})
			}
			return release, true, nil
		}
		if !blocking {
			_ = f.Close()
			return nil, false, nil
		}
		if !errors.Is(lockErr, syscall.EWOULDBLOCK) && !errors.Is(lockErr, syscall.EAGAIN) {
			_ = f.Close()
			return nil, false, lockErr
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, false, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}
