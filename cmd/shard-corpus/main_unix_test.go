//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"instant-suggest/internal/release"
)

// TestRunLocked checks that run fails with release.ErrLocked, and writes
// nothing, while a publish or prune holds the builds directory.
func TestRunLocked(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	id := publish(t, dir, `{"q":"car","score":5}`)

	// A second descriptor on the lock file stands in for another run:
	// flock locks belong to the open file, not the process.
	path := filepath.Join(dir, ".lock")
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

	if _, _, err := run(t.Context(), dir, "", table, 0); !errors.Is(err, release.ErrLocked) {
		t.Fatalf("run while locked error = %v, want %v", err, release.ErrLocked)
	}
	entries, err := os.ReadDir(filepath.Join(dir, id))
	if err != nil {
		t.Fatalf("ReadDir error = %v, want none", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("run while locked left %s in the build, want nothing planned", e.Name())
		}
	}
}
