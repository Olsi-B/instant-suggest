package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"instant-suggest/internal/release"
)

const header = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z","decay_per_day":0.5}`

// corpus returns a corpus of n entries q00, q01, …, all scored 1.
func corpus(n int) string {
	var b strings.Builder
	b.WriteString(header + "\n")
	for i := range n {
		fmt.Fprintf(&b, `{"q":"q%02d","score":1}`+"\n", i)
	}
	return b.String()
}

// writeCorpus writes a corpus of n entries into dir and returns its path.
func writeCorpus(t *testing.T, dir, name string, n int) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(corpus(n)), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
	}
	return path
}

// publish runs runPublish with args and returns its exit code and the
// one log record it wrote.
func publish(t *testing.T, args ...string) (int, map[string]any) {
	t.Helper()

	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	code := runPublish(t.Context(), logger, args)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("runPublish(%q) logged %d lines, want 1:\n%s", args, len(lines), out.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("runPublish(%q) logged %q, not JSON: %v", args, lines[0], err)
	}
	return code, record
}

// has reports whether record holds the dotted key path, such as
// "failures.count" for a key inside the failures group.
func has(record map[string]any, path string) bool {
	var v any = record
	for key := range strings.SplitSeq(path, ".") {
		group, ok := v.(map[string]any)
		if !ok {
			return false
		}
		if v, ok = group[key]; !ok {
			return false
		}
	}
	return true
}

// latestID returns the build LATEST names in builds.
func latestID(t *testing.T, builds string) string {
	t.Helper()

	id, _, err := release.Latest(builds)
	if err != nil {
		t.Fatalf("Latest(%q) error = %v, want none", builds, err)
	}
	return id
}

func TestRunPublish(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// before publishes a corpus of this many entries first; 0 means
		// none.
		before  int
		entries int
		// extra are flags after -corpus and -builds.
		extra    []string
		wantCode int
		wantMsg  string
		// wantKeys must be in the log record, as dotted paths into its
		// groups.
		wantKeys []string
	}{
		"first publish": {
			entries: 10, wantCode: 0, wantMsg: "published build",
			wantKeys: []string{"build_id", "entries", "corpus", "elapsed", "pruned"},
		},
		"same corpus again": {
			before: 10, entries: 10, wantCode: 0, wantMsg: "build is already the published one",
			wantKeys: []string{"build_id"},
		},
		"passes the gate": {
			before: 10, entries: 11, wantCode: 0, wantMsg: "published build",
			wantKeys: []string{
				"build_id", "previous.build_id", "previous.entries", "previous.count_change",
				"previous.vanished",
			},
		},
		"rejected": {
			before: 10, entries: 20, wantCode: 1, wantMsg: "build rejected; the published build is unchanged",
			wantKeys: []string{"build_id", "previous.build_id", "failures.count", "error"},
		},
		"explicit zero count change rejects any change": {
			before: 10, entries: 11, extra: []string{"-max-count-change", "0"},
			wantCode: 1, wantMsg: "build rejected; the published build is unchanged",
			wantKeys: []string{"failures.count"},
		},
		"invalid thresholds": {
			entries: 10, extra: []string{"-max-count-change", "-1"},
			wantCode: 1, wantMsg: "publishing build",
			wantKeys: []string{"corpus", "error"},
		},
		"invalid corpus": {
			entries: 0, wantCode: 1, wantMsg: "publishing build",
			wantKeys: []string{"corpus", "error"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, builds := t.TempDir(), t.TempDir()
			if tc.before > 0 {
				prev := writeCorpus(t, src, "prev.jsonl", tc.before)
				if code, record := publish(t, "-corpus", prev, "-builds", builds); code != 0 {
					t.Fatalf("publishing the previous build exited %d, want 0: %v", code, record)
				}
			}
			candidate := writeCorpus(t, src, "next.jsonl", tc.entries)

			args := append([]string{"-corpus", candidate, "-builds", builds}, tc.extra...)
			code, record := publish(t, args...)
			if code != tc.wantCode {
				t.Errorf("runPublish(%q) = %d, want %d (log %v)", args, code, tc.wantCode, record)
			}
			if record["msg"] != tc.wantMsg {
				t.Errorf("runPublish(%q) logged %q, want %q", args, record["msg"], tc.wantMsg)
			}
			for _, key := range tc.wantKeys {
				if !has(record, key) {
					t.Errorf("runPublish(%q) log has no %q: %v", args, key, record)
				}
			}
		})
	}
}

func TestRunPublishRejectionKeepsLatest(t *testing.T) {
	t.Parallel()

	src, builds := t.TempDir(), t.TempDir()
	prev := writeCorpus(t, src, "prev.jsonl", 10)
	if code, record := publish(t, "-corpus", prev, "-builds", builds); code != 0 {
		t.Fatalf("publishing the previous build exited %d, want 0: %v", code, record)
	}
	before := latestID(t, builds)

	next := writeCorpus(t, src, "next.jsonl", 20)
	if code, record := publish(t, "-corpus", next, "-builds", builds); code != 1 {
		t.Fatalf("publishing a doubled corpus exited %d, want 1: %v", code, record)
	}
	if after := latestID(t, builds); after != before {
		t.Errorf("LATEST = %q after a rejection, want it left at %q", after, before)
	}
}

// TestRunPublishFailedPrune checks that when the publish succeeds but
// pruning fails, the run exits 1 and says so, and the new build stays
// published.
func TestRunPublishFailedPrune(t *testing.T) {
	t.Parallel()

	src, builds := t.TempDir(), t.TempDir()
	prev := writeCorpus(t, src, "prev.jsonl", 10)
	if code, record := publish(t, "-corpus", prev, "-builds", builds); code != 0 {
		t.Fatalf("publishing the previous build exited %d, want 0: %v", code, record)
	}
	// An older build whose corpus is a symlink to itself: Prune's Stat of
	// it fails with ELOOP, which is not a missing corpus, so Prune stops.
	// Publish never looks at other builds, so it is unaffected.
	broken := filepath.Join(builds, "20260801-000000000000")
	if err := os.Mkdir(broken, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", broken, err)
	}
	loop := filepath.Join(broken, release.CorpusFile)
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatalf("Symlink(%q) error = %v, want none", loop, err)
	}

	next := writeCorpus(t, src, "next.jsonl", 11)
	args := []string{"-corpus", next, "-builds", builds}
	code, record := publish(t, args...)
	if code != 1 {
		t.Errorf("runPublish(%q) = %d, want 1 (log %v)", args, code, record)
	}
	if want := "published build, but pruning old builds failed"; record["msg"] != want {
		t.Errorf("runPublish(%q) logged %q, want %q", args, record["msg"], want)
	}
	for _, key := range []string{"build_id", "previous.build_id", "pruned", "error"} {
		if !has(record, key) {
			t.Errorf("runPublish(%q) log has no %q: %v", args, key, record)
		}
	}
	if got, want := latestID(t, builds), record["build_id"]; got != want {
		t.Errorf("LATEST = %q after a failed prune, want the new build %v", got, want)
	}
}

func TestRunPublishUsage(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		args     []string
		wantCode int
	}{
		"no flags":                   {wantCode: 2},
		"no -builds":                 {args: []string{"-corpus", "x.jsonl"}, wantCode: 2},
		"no -corpus":                 {args: []string{"-builds", "builds"}, wantCode: 2},
		"unknown flag":               {args: []string{"-nope"}, wantCode: 2},
		"stray argument":             {args: []string{"-corpus", "x", "-builds", "y", "extra"}, wantCode: 2},
		"malformed max count change": {args: []string{"-max-count-change", "lots"}, wantCode: 2},
		"removed -min-overlap":       {args: []string{"-corpus", "x", "-builds", "y", "-min-overlap", "0.1"}, wantCode: 2},
		"removed -depth":             {args: []string{"-corpus", "x", "-builds", "y", "-depth", "2"}, wantCode: 2},
		"negative keep":              {args: []string{"-corpus", "x", "-builds", "y", "-keep", "-1"}, wantCode: 2},
		"help":                       {args: []string{"-h"}, wantCode: 0},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logger := slog.New(slog.DiscardHandler)
			if code := runPublish(t.Context(), logger, tc.args); code != tc.wantCode {
				t.Errorf("runPublish(%q) = %d, want %d", tc.args, code, tc.wantCode)
			}
		})
	}
}

func TestRunPublishPrunes(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		keep     string
		wantLeft int
	}{
		"default keeps three": {wantLeft: 3},
		"keep two":            {keep: "2", wantLeft: 2},
		"keep zero keeps all": {keep: "0", wantLeft: 5},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, builds := t.TempDir(), t.TempDir()
			var record map[string]any
			// 10 to 14 entries: five builds, each within 20% of the last.
			for n := 10; n < 15; n++ {
				args := []string{"-corpus", writeCorpus(t, src, fmt.Sprintf("%d.jsonl", n), n), "-builds", builds}
				if tc.keep != "" {
					args = append(args, "-keep", tc.keep)
				}
				var code int
				if code, record = publish(t, args...); code != 0 {
					t.Fatalf("runPublish(%q) = %d, want 0: %v", args, code, record)
				}
			}

			entries, err := os.ReadDir(builds)
			if err != nil {
				t.Fatalf("ReadDir(%q) error = %v, want none", builds, err)
			}
			var left []string
			for _, e := range entries {
				if e.IsDir() {
					left = append(left, e.Name())
				}
			}
			if len(left) != tc.wantLeft {
				t.Errorf("builds left = %v, want %d", left, tc.wantLeft)
			}
			id, _, err := release.Latest(builds)
			if err != nil {
				t.Fatalf("Latest(%q) error = %v, want none", builds, err)
			}
			if !slices.Contains(left, id) {
				t.Errorf("builds left = %v, want the published %s among them", left, id)
			}
			if _, ok := record["pruned"]; ok != (tc.keep != "0") {
				t.Errorf("last log record = %v, want a \"pruned\" key only when pruning is on", record)
			}
		})
	}
}
