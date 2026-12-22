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
	"instant-suggest/internal/rollup"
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

// rollupRun runs runRollup with args and returns its exit code and the
// one log record it wrote.
func rollupRun(t *testing.T, args ...string) (int, map[string]any) {
	t.Helper()

	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	code := runRollup(t.Context(), logger, args)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("runRollup(%q) logged %d lines, want 1:\n%s", args, len(lines), out.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("runRollup(%q) logged %q, not JSON: %v", args, lines[0], err)
	}
	return code, record
}

// writeEventFile writes lines to dir/name, creating its directories.
func writeEventFile(t *testing.T, dir, name string, lines ...string) {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v, want none", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
	}
}

func TestRunRollup(t *testing.T) {
	t.Parallel()

	events := t.TempDir()
	writeEventFile(t, events, "2026-11-16/15/host-1.jsonl",
		`{"ts":"2026-11-16T15:02:11Z","type":"search","q":"Car Rental"}`,
		`{"ts":"2026-11-16T15:02:14Z","type":"click","q":"car rental"}`,
		`{"ts":`,
	)
	writeEventFile(t, events, "2026-11-16/23/host-1.jsonl",
		`{"ts":"2026-11-16T23:59:59Z","type":"search","q":"cardigan"}`,
	)
	// Written just after midnight, but it happened on the 16th.
	writeEventFile(t, events, "2026-11-17/00/host-1.jsonl",
		`{"ts":"2026-11-16T23:59:59.9Z","type":"search","q":"cardigan"}`,
		`{"ts":"2026-11-17T00:00:01Z","type":"search","q":"cardigan"}`,
	)
	out := filepath.Join(t.TempDir(), "rollups")

	code, record := rollupRun(t,
		"-events", filepath.Join(events, "2026-11-16"),
		"-events", filepath.Join(events, "2026-11-17", "00"),
		"-day", "2026-11-16",
		"-out", out,
		"-partitions", "4",
	)
	if code != 0 {
		t.Fatalf("runRollup exit code = %d, want 0; logged %v", code, record)
	}
	if record["level"] != "WARN" {
		t.Errorf("runRollup logged at %v with an invalid line, want WARN", record["level"])
	}
	for key, want := range map[string]float64{"files": 3, "events": 4, "other_day": 1, "rows": 2} {
		if got := record[key]; got != want {
			t.Errorf("runRollup logged %s = %v, want %v", key, got, want)
		}
	}
	if !has(record, "invalid.syntax.count") || !has(record, "invalid.syntax.first") {
		t.Errorf("runRollup logged %v, want the syntax rejection counted with where it was first seen", record)
	}

	path := filepath.Join(out, "2026-11-16.jsonl")
	var got []rollup.Row
	for row, err := range rollup.Rows(path) {
		if err != nil {
			t.Fatalf("Rows(%q) error = %v, want none", path, err)
		}
		got = append(got, row)
	}
	want := []rollup.Row{
		{Query: "car rental", Searches: 1, Clicks: 1},
		{Query: "cardigan", Searches: 2},
	}
	if !slices.Equal(got, want) {
		t.Errorf("Rows(%q) = %+v, want %+v", path, got, want)
	}
}

func TestRunRollupCleanInputLogsInfo(t *testing.T) {
	t.Parallel()

	events := t.TempDir()
	writeEventFile(t, events, "e.jsonl", `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car"}`)

	code, record := rollupRun(t, "-events", events, "-day", "2026-11-16", "-out", t.TempDir())
	if code != 0 || record["level"] != "INFO" {
		t.Errorf("runRollup on clean events = exit %d, level %v, want 0 and INFO; logged %v", code, record["level"], record)
	}
	if has(record, "invalid") {
		t.Errorf("runRollup on clean events logged %v, want no invalid group", record)
	}
}

// TestRunRollupNoEvents checks that a day without valid events, in an
// empty directory or only on other days, writes an empty rollup and
// exits 0, with a warning naming the cause.
func TestRunRollupNoEvents(t *testing.T) {
	t.Parallel()

	otherDay := t.TempDir()
	writeEventFile(t, otherDay, "e.jsonl", `{"ts":"2026-11-15T15:02:11Z","type":"search","q":"car"}`)

	tests := map[string]struct {
		events    string
		wantFiles float64
	}{
		"empty directory": {events: t.TempDir()},
		"other day only":  {events: otherDay, wantFiles: 1},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := t.TempDir()
			args := []string{"-events", tc.events, "-day", "2026-11-16", "-out", out}
			code, record := rollupRun(t, args...)
			if code != 0 {
				t.Fatalf("runRollup(%q) exit code = %d, want 0; logged %v", args, code, record)
			}
			if want := "no valid events on the day; wrote an empty rollup"; record["level"] != "WARN" || record["msg"] != want {
				t.Errorf("runRollup(%q) logged %v %q, want WARN %q", args, record["level"], record["msg"], want)
			}
			if record["events"] != float64(0) || record["rows"] != float64(0) || record["files"] != tc.wantFiles {
				t.Errorf("runRollup(%q) logged %v, want 0 events, 0 rows, %v files", args, record, tc.wantFiles)
			}

			path := filepath.Join(out, "2026-11-16.jsonl")
			for row, err := range rollup.Rows(path) {
				if err != nil {
					t.Fatalf("Rows(%q) error = %v, want none", path, err)
				}
				t.Errorf("Rows(%q) holds %+v, want no rows", path, row)
			}
		})
	}
}

func TestRunRollupFailures(t *testing.T) {
	t.Parallel()

	events := t.TempDir()
	writeEventFile(t, events, "e.jsonl", `{"ts":"2026-11-15T15:02:11Z","type":"search","q":"car"}`)
	out := t.TempDir()

	tests := map[string]struct {
		args     []string
		wantCode int
	}{
		"no -events":      {args: []string{"-day", "2026-11-16", "-out", out}, wantCode: 2},
		"no -day":         {args: []string{"-events", events, "-out", out}, wantCode: 2},
		"no -out":         {args: []string{"-events", events, "-day", "2026-11-16"}, wantCode: 2},
		"malformed -day":  {args: []string{"-events", events, "-day", "16/11/2026", "-out", out}, wantCode: 2},
		"missing events":  {args: []string{"-events", filepath.Join(events, "missing"), "-day", "2026-11-16", "-out", out}, wantCode: 1},
		"bad -partitions": {args: []string{"-events", events, "-day", "2026-11-15", "-out", out, "-partitions", "-3"}, wantCode: 2},
		"bad -workers":    {args: []string{"-events", events, "-day", "2026-11-15", "-out", out, "-workers", "-1"}, wantCode: 2},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			code, record := rollupRun(t, tc.args...)
			if code != tc.wantCode {
				t.Errorf("runRollup(%q) exit code = %d, want %d; logged %v", tc.args, code, tc.wantCode, record)
			}
			if record["level"] != "ERROR" {
				t.Errorf("runRollup(%q) logged at %v, want ERROR", tc.args, record["level"])
			}
		})
	}
}

func TestRunImportRequiredFlags(t *testing.T) {
	t.Parallel()

	data := writeCorpus(t, t.TempDir(), "c.jsonl", 3)
	out := t.TempDir()

	tests := map[string]struct {
		args    []string
		wantMsg string
	}{
		"no -data": {args: []string{"-out", out}, wantMsg: "-data is required"},
		"no -out":  {args: []string{"-data", data}, wantMsg: "-out is required"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			code := runImport(t.Context(), logger, tc.args)

			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatalf("runImport(%q) logged %q, want one JSON record: %v", tc.args, logs.String(), err)
			}
			if code != 2 || record["msg"] != tc.wantMsg {
				t.Errorf("runImport(%q) = exit %d, msg %q, want 2 and %q", tc.args, code, record["msg"], tc.wantMsg)
			}
		})
	}
}

func TestRunPublish(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// before publishes a corpus of this many entries first; 0 means
		// none.
		before int
		// entries is the candidate's entry count; -1 makes it a file
		// that is not a corpus.
		entries  int
		wantCode int
		wantMsg  string
		// wantKeys must be in the log record, as dotted paths into its
		// groups.
		wantKeys []string
	}{
		"first publish": {
			entries: 10, wantCode: 0, wantMsg: "published build",
			wantKeys: []string{"build_id", "entries", "corpus", "elapsed"},
		},
		"empty corpus": {
			entries: 0, wantCode: 0, wantMsg: "published an empty build; it serves no completions",
			wantKeys: []string{"build_id", "entries"},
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
		"any change in entry count": {
			before: 10, entries: 30, wantCode: 0, wantMsg: "published build",
			wantKeys: []string{
				"build_id", "previous.build_id", "previous.entries", "previous.count_change",
				"previous.vanished",
			},
		},
		"rejected": {
			// Every query begins with q, so emptying the corpus loses it.
			before: 10, entries: 0, wantCode: 1, wantMsg: "build rejected; the published build is unchanged",
			wantKeys: []string{"build_id", "previous.build_id", "failures.vanished", "error"},
		},
		"invalid corpus": {
			entries: -1, wantCode: 1, wantMsg: "publishing build",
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
			var candidate string
			if tc.entries < 0 {
				candidate = filepath.Join(src, "next.jsonl")
				if err := os.WriteFile(candidate, []byte("not a corpus\n"), 0o600); err != nil {
					t.Fatalf("WriteFile(%q) error = %v, want none", candidate, err)
				}
			} else {
				candidate = writeCorpus(t, src, "next.jsonl", tc.entries)
			}

			args := []string{"-corpus", candidate, "-builds", builds}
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

	next := writeCorpus(t, src, "next.jsonl", 0)
	if code, record := publish(t, "-corpus", next, "-builds", builds); code != 1 {
		t.Fatalf("publishing an emptied corpus exited %d, want 1: %v", code, record)
	}
	if after := latestID(t, builds); after != before {
		t.Errorf("LATEST = %q after a rejection, want it left at %q", after, before)
	}
}

func TestRunPublishUsage(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		args     []string
		wantCode int
	}{
		"no flags":                  {wantCode: 2},
		"no -builds":                {args: []string{"-corpus", "x.jsonl"}, wantCode: 2},
		"no -corpus":                {args: []string{"-builds", "builds"}, wantCode: 2},
		"unknown flag":              {args: []string{"-nope"}, wantCode: 2},
		"stray argument":            {args: []string{"-corpus", "x", "-builds", "y", "extra"}, wantCode: 2},
		"removed -max-count-change": {args: []string{"-corpus", "x", "-builds", "y", "-max-count-change", "0.2"}, wantCode: 2},
		"removed -min-overlap":      {args: []string{"-corpus", "x", "-builds", "y", "-min-overlap", "0.1"}, wantCode: 2},
		"removed -depth":            {args: []string{"-corpus", "x", "-builds", "y", "-depth", "2"}, wantCode: 2},
		"removed -keep":             {args: []string{"-corpus", "x", "-builds", "y", "-keep", "3"}, wantCode: 2},
		"help":                      {args: []string{"-h"}, wantCode: 0},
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

// prune runs runPrune with args and returns its exit code and the one
// log record it wrote.
func prune(t *testing.T, args ...string) (int, map[string]any) {
	t.Helper()

	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	code := runPrune(t.Context(), logger, args)

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("runPrune(%q) logged %d lines, want 1:\n%s", args, len(lines), out.String())
	}
	var record map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &record); err != nil {
		t.Fatalf("runPrune(%q) logged %q, not JSON: %v", args, lines[0], err)
	}
	return code, record
}

// publishFive publishes five builds into a new builds directory, each
// within the gate's 20% of the last, and returns the directory.
func publishFive(t *testing.T) string {
	t.Helper()

	src, builds := t.TempDir(), t.TempDir()
	for n := 10; n < 15; n++ {
		args := []string{"-corpus", writeCorpus(t, src, fmt.Sprintf("%d.jsonl", n), n), "-builds", builds}
		if code, record := publish(t, args...); code != 0 {
			t.Fatalf("runPublish(%q) = %d, want 0: %v", args, code, record)
		}
	}
	return builds
}

// buildDirs returns the build directories in builds.
func buildDirs(t *testing.T, builds string) []string {
	t.Helper()

	entries, err := os.ReadDir(builds)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v, want none", builds, err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	return dirs
}

// TestRunPublishKeepsEveryBuild checks that publishing never removes a
// build: a deployment may still be pinned to any of them.
func TestRunPublishKeepsEveryBuild(t *testing.T) {
	t.Parallel()

	builds := publishFive(t)
	if left := buildDirs(t, builds); len(left) != 5 {
		t.Errorf("builds left after five publishes = %v, want all 5", left)
	}
}

func TestRunPrune(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		keep     string
		wantLeft int
	}{
		"default keeps three": {wantLeft: 3},
		"keep two":            {keep: "2", wantLeft: 2},
		"keep one":            {keep: "1", wantLeft: 1},
		"keep more than all":  {keep: "9", wantLeft: 5},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			builds := publishFive(t)
			published := latestID(t, builds)

			args := []string{"-builds", builds}
			if tc.keep != "" {
				args = append(args, "-keep", tc.keep)
			}
			code, record := prune(t, args...)
			if code != 0 || record["msg"] != "pruned builds" {
				t.Fatalf("runPrune(%q) = %d, %q, want 0, %q (log %v)", args, code, record["msg"], "pruned builds", record)
			}
			left := buildDirs(t, builds)
			if len(left) != tc.wantLeft {
				t.Errorf("builds left after runPrune(%q) = %v, want %d", args, left, tc.wantLeft)
			}
			if !slices.Contains(left, published) {
				t.Errorf("builds left after runPrune(%q) = %v, want the published %s among them", args, left, published)
			}
			pruned, ok := record["pruned"].([]any)
			if wantPruned := 5 - tc.wantLeft; wantPruned > 0 && (!ok || len(pruned) != wantPruned) {
				t.Errorf("runPrune(%q) logged pruned = %v, want %d ids", args, record["pruned"], wantPruned)
			}
			if latestID(t, builds) != published {
				t.Errorf("LATEST changed by runPrune(%q), want it left at %s", args, published)
			}
		})
	}
}

// TestRunPruneFailure checks that a prune that stops part-way exits 1
// and says so, leaving the published build alone.
func TestRunPruneFailure(t *testing.T) {
	t.Parallel()

	src, builds := t.TempDir(), t.TempDir()
	if code, record := publish(t, "-corpus", writeCorpus(t, src, "c.jsonl", 10), "-builds", builds); code != 0 {
		t.Fatalf("publishing a build exited %d, want 0: %v", code, record)
	}
	published := latestID(t, builds)
	// An older build whose corpus is a symlink to itself: Prune's Stat of
	// it fails with ELOOP, which is not a missing corpus, so Prune stops.
	broken := filepath.Join(builds, "20260801-000000000000")
	if err := os.Mkdir(broken, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", broken, err)
	}
	loop := filepath.Join(broken, release.CorpusFile)
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatalf("Symlink(%q) error = %v, want none", loop, err)
	}

	args := []string{"-builds", builds, "-keep", "1"}
	code, record := prune(t, args...)
	if code != 1 || record["msg"] != "pruning builds" {
		t.Errorf("runPrune(%q) = %d, %q, want 1, %q (log %v)", args, code, record["msg"], "pruning builds", record)
	}
	for _, key := range []string{"builds", "keep", "pruned", "error"} {
		if !has(record, key) {
			t.Errorf("runPrune(%q) log has no %q: %v", args, key, record)
		}
	}
	if got := latestID(t, builds); got != published {
		t.Errorf("LATEST = %q after a failed prune, want %q", got, published)
	}
}

func TestRunPruneUsage(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		args     []string
		wantCode int
	}{
		"no flags":       {wantCode: 2},
		"zero keep":      {args: []string{"-builds", "b", "-keep", "0"}, wantCode: 2},
		"negative keep":  {args: []string{"-builds", "b", "-keep", "-1"}, wantCode: 2},
		"unknown flag":   {args: []string{"-builds", "b", "-corpus", "c"}, wantCode: 2},
		"stray argument": {args: []string{"-builds", "b", "extra"}, wantCode: 2},
		"help":           {args: []string{"-h"}, wantCode: 0},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			logger := slog.New(slog.DiscardHandler)
			if code := runPrune(t.Context(), logger, tc.args); code != tc.wantCode {
				t.Errorf("runPrune(%q) = %d, want %d", tc.args, code, tc.wantCode)
			}
		})
	}
}

// TestRunPruneNothingPublished checks that prune refuses a builds
// directory without LATEST, since it cannot tell what is published.
func TestRunPruneNothingPublished(t *testing.T) {
	t.Parallel()

	args := []string{"-builds", t.TempDir()}
	if code, record := prune(t, args...); code != 1 {
		t.Errorf("runPrune(%q) = %d, want 1 (log %v)", args, code, record)
	}
}
