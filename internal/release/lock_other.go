//go:build !darwin && !linux

package release

import (
	"errors"
	"fmt"
)

// Lock refuses to run: the builds directory is locked with flock(2),
// which this platform does not have, and publishing without the lock
// would let two runs race to replace LATEST.
func Lock(dir string) (unlock func(), err error) {
	return nil, fmt.Errorf("lock %s: %w", dir, errors.ErrUnsupported)
}
