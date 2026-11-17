package diag

import "syscall"

// maxRSSBytes converts ru_maxrss to bytes. Linux reports it in kibibytes.
func maxRSSBytes(ru *syscall.Rusage) uint64 {
	return uint64(ru.Maxrss) << 10
}
