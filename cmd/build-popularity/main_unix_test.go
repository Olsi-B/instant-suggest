//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestRunPublishLocked checks that a publish against a builds directory
// another run holds exits 1 with the locked message and changes nothing.
func TestRunPublishLocked(t *testing.T) {
	t.Parallel()

	src, builds := t.TempDir(), t.TempDir()
	prev := writeCorpus(t, src, "prev.jsonl", 10)
	if code, record := publish(t, "-corpus", prev, "-builds", builds); code != 0 {
		t.Fatalf("publishing the previous build exited %d, want 0: %v", code, record)
	}
	before := latestID(t, builds)

	// A second descriptor on the lock file stands in for another run:
	// flock locks belong to the open file, not the process.
	path := filepath.Join(builds, ".lock")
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

	args := []string{"-corpus", writeCorpus(t, src, "next.jsonl", 11), "-builds", builds}
	code, record := publish(t, args...)
	if code != 1 {
		t.Errorf("runPublish(%q) while locked = %d, want 1 (log %v)", args, code, record)
	}
	if want := "another publish is running against -builds; nothing was changed"; record["msg"] != want {
		t.Errorf("runPublish(%q) while locked logged %q, want %q", args, record["msg"], want)
	}
	for _, key := range []string{"builds", "corpus", "error"} {
		if !has(record, key) {
			t.Errorf("runPublish(%q) while locked log has no %q: %v", args, key, record)
		}
	}
	if after := latestID(t, builds); after != before {
		t.Errorf("LATEST = %q after a locked publish, want it left at %q", after, before)
	}
}

// TestRunPruneLocked checks that a prune against a builds directory
// another run holds exits 1 with the locked message and removes nothing.
func TestRunPruneLocked(t *testing.T) {
	t.Parallel()

	builds := publishFive(t)
	path := filepath.Join(builds, ".lock")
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

	args := []string{"-builds", builds, "-keep", "1"}
	code, record := prune(t, args...)
	if want := "a publish or prune is running against -builds; nothing was removed"; code != 1 || record["msg"] != want {
		t.Errorf("runPrune(%q) while locked = %d, %q, want 1, %q (log %v)", args, code, record["msg"], want, record)
	}
	if left := buildDirs(t, builds); len(left) != 5 {
		t.Errorf("builds left after a locked prune = %v, want all 5", left)
	}
}
