//go:build darwin || linux

package release

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Lock takes the builds directory's lock, or returns ErrLocked at once
// if another process holds it. The lock is flock(2) on dir/.lock, so
// the kernel drops it when the holder exits, crash or not, and a stale
// lock file never blocks the next run. unlock releases it.
//
// Publish and Prune take it themselves. Anything else that writes into
// a build's directory, such as a shard manifest, takes it too, so a
// Prune cannot remove the build part-way through the write.
func Lock(dir string) (unlock func(), err error) {
	path := filepath.Join(dir, lockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, publishedMode)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// The lock error is the one to report; nothing was written.
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", dir, ErrLocked)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		// Closing the descriptor is what releases the lock, and the
		// kernel releases it even if Close reports an error; the file
		// is never written, so nothing can be lost.
		_ = f.Close()
	}, nil
}
