//go:build windows

package updater

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/windows"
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

	h := windows.Handle(f.Fd())
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY)
	for {
		var ov windows.Overlapped
		lockErr := windows.LockFileEx(h, flags, 0, 1, 0, &ov)
		if lockErr == nil {
			var once sync.Once
			release := func() {
				once.Do(func() {
					var uov windows.Overlapped
					_ = windows.UnlockFileEx(h, 0, 1, 0, &uov)
					_ = f.Close()
				})
			}
			return release, true, nil
		}
		if !blocking {
			_ = f.Close()
			return nil, false, nil
		}
		if !errors.Is(lockErr, windows.ERROR_LOCK_VIOLATION) {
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
