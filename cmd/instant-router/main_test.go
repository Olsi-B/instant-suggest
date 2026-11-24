package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"instant-suggest/internal/shard"
)

const buildID = "20260807-0123456789ab"

// table splits the key space in two at "m".
var table = shard.Table{
	Version: 1,
	Ranges: []shard.Assignment{
		{Range: shard.Range{Lo: "", Hi: "m"}, Shard: "lo"},
		{Range: shard.Range{Lo: "m", Hi: ""}, Shard: "hi"},
	},
}

// builds writes a builds directory holding one build of a corpus of the
// given entry lines, already sorted, planned along table, and returns
// the directory and the manifest's name in it.
func builds(t *testing.T, entries ...string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	lines := append([]string{`{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`}, entries...)
	if err := os.MkdirAll(filepath.Join(dir, buildID), 0o755); err != nil {
		t.Fatalf("MkdirAll error = %v, want none", err)
	}
	corpus := filepath.Join(dir, buildID, "popularity.jsonl")
	if err := os.WriteFile(corpus, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", corpus, err)
	}
	result, err := shard.Plan(t.Context(), shard.PlanOptions{
		Table:   table,
		Dir:     dir,
		Corpus:  buildID + "/popularity.jsonl",
		OutDir:  buildID + "/" + shard.PlanDir(table, 0),
		BuildID: buildID,
	})
	if err != nil {
		t.Fatalf("Plan() error = %v, want none", err)
	}
	return dir, result.Manifest
}

func TestReadBuild(t *testing.T) {
	t.Parallel()

	dir, manifest := builds(t, `{"q":"car","score":5}`, `{"q":"zebra","score":1}`)

	m, short, err := readBuild(dir, manifest)
	if err != nil {
		t.Fatalf("readBuild(%q, %q) error = %v, want none", dir, manifest, err)
	}
	if m.BuildID != buildID || m.Version != table.Version {
		t.Errorf("readBuild manifest = build %s, table v%d; want %s, v%d", m.BuildID, m.Version, buildID, table.Version)
	}
	if got, want := short.Depth(), max(table.Depth(), 1); got != want {
		t.Errorf("readBuild short-prefix depth = %d, want %d", got, want)
	}
}

func TestReadBuildErrors(t *testing.T) {
	t.Parallel()

	dir, manifest := builds(t, `{"q":"car","score":5}`)

	// A plan whose short-prefix table has gone missing since.
	noShort, noShortManifest := builds(t, `{"q":"car","score":5}`)
	shortPath := filepath.Join(noShort, buildID, shard.PlanDir(table, 0), shard.ShortPrefixFile)
	if err := os.Remove(shortPath); err != nil {
		t.Fatalf("Remove(%q) error = %v, want none", shortPath, err)
	}

	tests := map[string]struct {
		dir, name string
		wantErr   string
	}{
		"missing builds directory": {dir: filepath.Join(dir, "missing"), name: manifest, wantErr: "open builds directory"},
		"missing manifest":         {dir: dir, name: buildID + "/nope.json", wantErr: "read manifest"},
		"manifest outside builds":  {dir: dir, name: "../" + manifest, wantErr: "read manifest"},
		"missing short-prefix":     {dir: noShort, name: noShortManifest, wantErr: "read short-prefix table"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, _, err := readBuild(tc.dir, tc.name)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("readBuild(%q, %q) error = %v, want one containing %q", tc.dir, tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestLogRouting(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		entries     []string
		wantLevel   string
		wantMsg     string
		wantEntries float64
	}{
		"build with entries": {
			entries:   []string{`{"q":"car","score":5}`, `{"q":"zebra","score":1}`},
			wantLevel: "INFO", wantMsg: "routing", wantEntries: 2,
		},
		"empty build": {
			wantLevel: "WARN", wantMsg: "routing an empty build; every request gets no completions",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir, manifest := builds(t, tc.entries...)
			m, short, err := readBuild(dir, manifest)
			if err != nil {
				t.Fatalf("readBuild(%q, %q) error = %v, want none", dir, manifest, err)
			}

			var out bytes.Buffer
			logRouting(slog.New(slog.NewJSONHandler(&out, nil)), m, short)
			var record map[string]any
			if err := json.Unmarshal(out.Bytes(), &record); err != nil {
				t.Fatalf("logRouting logged %q, not one JSON record: %v", out.String(), err)
			}
			if record["level"] != tc.wantLevel || record["msg"] != tc.wantMsg || record["entries"] != tc.wantEntries {
				t.Errorf("logRouting logged %v, want %s %q with %v entries", record, tc.wantLevel, tc.wantMsg, tc.wantEntries)
			}
		})
	}
}
