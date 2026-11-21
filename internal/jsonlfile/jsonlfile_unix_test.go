//go:build darwin || linux

package jsonlfile

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// symlink makes link point at target, failing the test if it cannot.
func symlink(t *testing.T, target, link string) {
	t.Helper()

	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink(%q, %q) error = %v, want none", target, link, err)
	}
}

func TestSymlinks(t *testing.T) {
	t.Parallel()

	elsewhere := t.TempDir()
	makeTree(t, elsewhere, "real.jsonl", "hour/w.jsonl")

	dir := t.TempDir()
	makeTree(t, dir, "a.jsonl", "sub/")
	// Followed: a link to a regular file is that file.
	symlink(t, filepath.Join(elsewhere, "real.jsonl"), filepath.Join(dir, "linked.jsonl"))
	// Skipped: a link to a directory, even one named like a file, is
	// neither returned (it cannot be read as one) nor walked.
	symlink(t, filepath.Join(elsewhere, "hour"), filepath.Join(dir, "dir.jsonl"))
	symlink(t, filepath.Join(elsewhere, "hour"), filepath.Join(dir, "sub", "hour"))
	// A link to the directory itself would loop if links were walked.
	symlink(t, dir, filepath.Join(dir, "sub", "loop"))

	wantIn := []string{filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "linked.jsonl")}
	for name, find := range map[string]func(string) ([]string, error){"In": In, "Under": Under} {
		got, err := find(dir)
		if err != nil {
			t.Fatalf("%s(%q) error = %v, want none", name, dir, err)
		}
		if !slices.Equal(got, wantIn) {
			t.Errorf("%s(%q) = %q, want %q", name, dir, got, wantIn)
		}
	}

	// The path given is followed when it is a link to a directory.
	root := filepath.Join(t.TempDir(), "events")
	symlink(t, elsewhere, root)
	got, err := Under(root)
	if err != nil {
		t.Fatalf("Under(%q) error = %v, want none", root, err)
	}
	if want := []string{filepath.Join(root, "hour", "w.jsonl"), filepath.Join(root, "real.jsonl")}; !slices.Equal(got, want) {
		t.Errorf("Under(%q) = %q, want %q", root, got, want)
	}
}

func TestDanglingSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	makeTree(t, dir, "a.jsonl")
	symlink(t, filepath.Join(dir, "gone.jsonl"), filepath.Join(dir, "dangling.jsonl"))

	if got, err := In(dir); err == nil {
		t.Errorf("In(%q) = %q, want an error for the dangling link", dir, got)
	}
}
