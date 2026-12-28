//go:build !linux

package bundle

import "sync"

// Verification and key generation are portable. Live installs require Linux.
func space(string, int64) error { return ErrPreflight }
func syncDir(string) error      { return nil }

var localLock sync.Mutex

func lock(string) (func(), error) {
	if !localLock.TryLock() {
		return nil, ErrReconcile
	}
	return localLock.Unlock, nil
}
