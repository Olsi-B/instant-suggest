package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"instant-suggest/internal/rollup"
)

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

func TestRunRollupFailures(t *testing.T) {
	t.Parallel()

	events := t.TempDir()
	writeEventFile(t, events, "e.jsonl", `{"ts":"2026-11-15T15:02:11Z","type":"search","q":"car"}`)
	out := t.TempDir()

	tests := map[string]struct {
		args     []string
		wantCode int
	}{
		"no -events":           {args: []string{"-day", "2026-11-16", "-out", out}, wantCode: 2},
		"no -day":              {args: []string{"-events", events, "-out", out}, wantCode: 2},
		"no -out":              {args: []string{"-events", events, "-day", "2026-11-16"}, wantCode: 2},
		"malformed -day":       {args: []string{"-events", events, "-day", "16/11/2026", "-out", out}, wantCode: 2},
		"missing events":       {args: []string{"-events", filepath.Join(events, "missing"), "-day", "2026-11-16", "-out", out}, wantCode: 1},
		"no events on the day": {args: []string{"-events", events, "-day", "2026-11-16", "-out", out}, wantCode: 1},
		"bad -partitions":      {args: []string{"-events", events, "-day", "2026-11-15", "-out", out, "-partitions", "-3"}, wantCode: 2},
		"bad -workers":         {args: []string{"-events", events, "-day", "2026-11-15", "-out", out, "-workers", "-1"}, wantCode: 2},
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
