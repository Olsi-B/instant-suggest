//go:build unix && !linux

package diag

import "syscall"

// maxRSSBytes converts ru_maxrss to bytes. The BSDs, and so darwin,
// report it in bytes already.
func maxRSSBytes(ru *syscall.Rusage) uint64 {
	return uint64(ru.Maxrss)
}
