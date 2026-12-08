//go:build !windows && !unix

package updater

import "context"

func acquireDirLock(_ context.Context, _ string, _ bool) (func(), bool, error) {
	return func() {}, true, nil
}
