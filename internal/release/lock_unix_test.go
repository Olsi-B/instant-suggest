//go:build darwin || linux

package release

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestLockedDirectory checks that while another process holds the
// builds directory's lock, Publish and Prune change nothing and return
// ErrLocked, and that once it is released the lock file left behind
// does not block the next run.
func TestLockedDirectory(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	publish(t, writeFile(t, src, "3.jsonl", dated(3)), dir)
	publish(t, writeFile(t, src, "4.jsonl", dated(4)), dir)

	// A second descriptor on the lock file stands in for another
	// process: flock locks belong to the open file, not the process.
	path := filepath.Join(dir, lockFile)
	other, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v, want none", path, err)
	}
	t.Cleanup(func() {
		if err := other.Close(); err != nil {
			t.Errorf("Close(%q) error = %v, want none", path, err)
		}
	})
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("Flock(%q) error = %v, want none", path, err)
	}

	candidate := writeFile(t, src, "5.jsonl", dated(5))
	if _, err := Publish(t.Context(), candidate, dir); !errors.Is(err, ErrLocked) {
		t.Errorf("Publish while locked error = %v, want %v", err, ErrLocked)
	}
	if got := latest(t, dir); got != datedID(4) {
		t.Errorf("LATEST = %q after a locked Publish, want it left at %q", got, datedID(4))
	}
	assertNoTempFiles(t, dir)
	if removed, err := Prune(t.Context(), dir, 1); !errors.Is(err, ErrLocked) || len(removed) != 0 {
		t.Errorf("Prune while locked = %v, %v, want nothing removed and %v", removed, err, ErrLocked)
	}

	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("Flock(%q, LOCK_UN) error = %v, want none", path, err)
	}
	publish(t, candidate, dir)
	if got := latest(t, dir); got != datedID(5) {
		t.Errorf("LATEST = %q once unlocked, want %q", got, datedID(5))
	}
}

// TestLockExcludesOtherHolders checks that a second Lock on the same
// directory fails with ErrLocked until the first is released.
func TestLockExcludesOtherHolders(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	unlock, err := Lock(dir)
	if err != nil {
		t.Fatalf("Lock(%q) error = %v, want none", dir, err)
	}
	if _, err := Lock(dir); !errors.Is(err, ErrLocked) {
		t.Errorf("second Lock(%q) error = %v, want %v", dir, err, ErrLocked)
	}
	unlock()

	again, err := Lock(dir)
	if err != nil {
		t.Fatalf("Lock(%q) after unlock error = %v, want none", dir, err)
	}
	again()
}
