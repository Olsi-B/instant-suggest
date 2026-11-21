//go:build darwin || linux

package release

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestPublishReportsFailedCleanup checks that when the copy fails and
// removing its temp file fails too, Publish returns both errors.
//
// The candidate is a FIFO so the test controls when the copy fails. A
// write larger than any pipe buffer returns only once the reader has
// drained most of it, so by then copyIn has created its temp file. The
// builds directory is then swapped for a regular file, which makes the
// Remove fail with ENOTDIR (unlike a chmod, which root ignores), and an
// out-of-order entry fails the copy.
func TestPublishReportsFailedCleanup(t *testing.T) {
	t.Parallel()

	src, root := t.TempDir(), t.TempDir()
	dir := filepath.Join(root, "builds")
	fifo := filepath.Join(src, "candidate.jsonl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo(%q) error = %v, want none", fifo, err)
	}

	var valid strings.Builder
	valid.WriteString(header + "\n")
	for i := range 100_000 { // ~2.7 MB, far past a 64 KiB pipe buffer
		fmt.Fprintf(&valid, `{"q":"q%08d","score":1}`+"\n", i)
	}

	writeErr := make(chan error, 1)
	go func() {
		writeErr <- feedThenBreak(fifo, dir, valid.String())
	}()

	_, err := Publish(t.Context(), fifo, dir, DefaultThresholds())
	if werr := <-writeErr; werr != nil {
		t.Fatalf("feeding the FIFO: %v", werr)
	}
	if !errors.Is(err, errOutOfOrder) {
		t.Errorf("Publish error = %v, want it to include %v", err, errOutOfOrder)
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("Publish error = %v, want it to include the failed Remove (%v)", err, syscall.ENOTDIR)
	}
}

// feedThenBreak writes valid into the FIFO, makes dir unusable for
// Remove, then writes an entry that fails the copy and closes the FIFO.
func feedThenBreak(fifo, dir, valid string) (err error) {
	// Blocks until Publish opens the FIFO for reading.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := w.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	if _, err := w.WriteString(valid); err != nil {
		return fmt.Errorf("write valid entries: %w", err)
	}
	if err := os.Rename(dir, dir+".moved"); err != nil {
		return err
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		return err
	}
	if _, err := w.WriteString(`{"q":"a","score":1}` + "\n"); err != nil {
		return fmt.Errorf("write out-of-order entry: %w", err)
	}
	return nil
}

// TestPublishFailedDiscardLeavesLatest checks that when the candidate is
// a build already on disk and removing its copy fails, Publish returns
// that error and LATEST stays where it was, instead of moving LATEST and
// then reporting the publish as failed.
//
// The copy is made unremovable while it is being written: the temp file
// is moved aside (the copy keeps writing through its open descriptor)
// and a non-empty directory takes its name, so Remove fails with
// ENOTEMPTY.
func TestPublishFailedDiscardLeavesLatest(t *testing.T) {
	t.Parallel()

	var big strings.Builder
	big.WriteString(header + "\n")
	for i := range 100_000 { // ~2.7 MB, far past a 64 KiB pipe buffer
		fmt.Fprintf(&big, `{"q":"q%08d","score":1}`+"\n", i)
	}
	body := big.String()
	// Same count, one query different: passes the default gate both ways.
	other := strings.Replace(body, `{"q":"q00099999","score":1}`, `{"q":"q00099999x","score":1}`, 1)

	tests := map[string]struct {
		// before publishes these, in order, ahead of the candidate.
		before []string
	}{
		// LATEST already names the candidate's build.
		"unchanged": {before: []string{body}},
		// The candidate's build is on disk but LATEST names another.
		"rollback": {before: []string{body, other}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, root := t.TempDir(), t.TempDir()
			dir := filepath.Join(root, "builds")
			for i, b := range tc.before {
				publish(t, writeFile(t, src, fmt.Sprintf("before%d.jsonl", i), b), dir, DefaultThresholds())
			}
			wantLatest := latest(t, dir)

			fifo := filepath.Join(src, "candidate.jsonl")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("Mkfifo(%q) error = %v, want none", fifo, err)
			}
			writeErr := make(chan error, 1)
			go func() {
				writeErr <- feedThenBlockRemove(fifo, dir, root, body)
			}()

			r, err := Publish(t.Context(), fifo, dir, DefaultThresholds())
			if werr := <-writeErr; werr != nil {
				t.Fatalf("feeding the FIFO: %v", werr)
			}
			if !errors.Is(err, syscall.ENOTEMPTY) {
				t.Errorf("Publish error = %v, want the failed Remove (%v)", err, syscall.ENOTEMPTY)
			}
			if r.Published {
				t.Errorf("Publish = %+v with error %v, want Published false", r, err)
			}
			if got := latest(t, dir); got != wantLatest {
				t.Errorf("LATEST = %q after a failed discard, want it left at %q", got, wantLatest)
			}
		})
	}
}

// feedThenBlockRemove writes body into the FIFO but its last line, puts
// a non-empty directory where Publish's temp copy was, then writes the
// last line and closes the FIFO.
func feedThenBlockRemove(fifo, dir, root, body string) (err error) {
	cut := strings.LastIndex(strings.TrimSuffix(body, "\n"), "\n") + 1

	// Blocks until Publish opens the FIFO for reading.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := w.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	if _, err := w.WriteString(body[:cut]); err != nil {
		return fmt.Errorf("write all but the last line: %w", err)
	}
	// The write returning means the reader has drained most of it, so
	// copyIn has created its temp file by now.
	matches, err := filepath.Glob(filepath.Join(dir, ".incoming-*.tmp"))
	if err != nil {
		return err
	}
	if len(matches) != 1 {
		return fmt.Errorf("found temp copies %v, want exactly one", matches)
	}
	incoming := matches[0]
	if err := os.Rename(incoming, filepath.Join(root, "moved.tmp")); err != nil {
		return err
	}
	if err := os.Mkdir(incoming, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(incoming, "keep"), nil, 0o600); err != nil {
		return err
	}
	if _, err := w.WriteString(body[cut:]); err != nil {
		return fmt.Errorf("write the last line: %w", err)
	}
	return nil
}
