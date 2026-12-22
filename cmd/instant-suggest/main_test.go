package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"instant-suggest/internal/shard"
)

func TestSourceFlagsCheck(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		flags   sourceFlags
		wantErr string
	}{
		"no source":               {wantErr: "nothing to serve"},
		"local data":              {flags: sourceFlags{data: pathList{"corpora"}}},
		"whole build":             {flags: sourceFlags{builds: "b", build: "id"}},
		"one shard":               {flags: sourceFlags{builds: "b", manifest: "m", shard: "s0"}},
		"build without builds":    {flags: sourceFlags{build: "id"}, wantErr: "need -builds"},
		"manifest without builds": {flags: sourceFlags{manifest: "m", shard: "s0"}, wantErr: "need -builds"},
		"data with builds":        {flags: sourceFlags{data: pathList{"corpora"}, builds: "b", build: "id"}, wantErr: "cannot be given together"},
		"manifest without shard":  {flags: sourceFlags{builds: "b", manifest: "m"}, wantErr: "must be given together"},
		"shard without manifest":  {flags: sourceFlags{builds: "b", build: "id", shard: "s0"}, wantErr: "must be given together"},
		"build and manifest":      {flags: sourceFlags{builds: "b", build: "id", manifest: "m", shard: "s0"}, wantErr: "names its build"},
		"builds naming no build":  {flags: sourceFlags{builds: "b"}, wantErr: "needs -build"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			err := tc.flags.check()
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("check(%+v) = %v, want no error", tc.flags, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("check(%+v) = %v, want an error containing %q", tc.flags, err, tc.wantErr)
			}
		})
	}
}

const buildID = "20260807-0123456789ab"

// table splits the key space in two at "m".
var table = shard.Table{
	Version: 1,
	Ranges: []shard.Assignment{
		{Range: shard.Range{Lo: "", Hi: "m"}, Shard: "lo"},
		{Range: shard.Range{Lo: "m", Hi: ""}, Shard: "hi"},
	},
}

// publishedBuilds writes a builds directory holding one build of a
// sorted corpus, planned along table, and returns the directory and the
// manifest's name in it.
func publishedBuilds(t *testing.T) (string, string) {
	t.Helper()

	return builds(t,
		`{"q":"car","score":5}`,
		`{"q":"cat","score":7}`,
		`{"q":"mango","score":3}`,
		`{"q":"zebra","score":1}`,
	)
}

// builds writes a builds directory holding one build of a corpus of the
// given entry lines, already sorted, planned along table, and returns
// the directory and the manifest's name in it.
func builds(t *testing.T, entries ...string) (string, string) {
	t.Helper()

	dir := t.TempDir()
	lines := append([]string{`{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`}, entries...)
	corpus := strings.Join(lines, "\n") + "\n"
	if err := os.MkdirAll(filepath.Join(dir, buildID), 0o755); err != nil {
		t.Fatalf("MkdirAll = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, buildID, "popularity.jsonl"), []byte(corpus), 0o644); err != nil {
		t.Fatalf("WriteFile = %v", err)
	}
	result, err := shard.Plan(t.Context(), shard.PlanOptions{
		Table:   table,
		Dir:     dir,
		Corpus:  buildID + "/popularity.jsonl",
		OutDir:  buildID + "/" + shard.PlanDir(table, 0),
		BuildID: buildID,
	})
	if err != nil {
		t.Fatalf("Plan() = %v", err)
	}
	return dir, result.Manifest
}

func TestLoadIndexFromBuilds(t *testing.T) {
	t.Parallel()

	dir, manifest := publishedBuilds(t)

	tests := map[string]struct {
		flags     sourceFlags
		wantCount int
		wantShard string
	}{
		"whole build": {flags: sourceFlags{builds: dir, build: buildID}, wantCount: 4},
		"shard lo":    {flags: sourceFlags{builds: dir, manifest: manifest, shard: "lo"}, wantCount: 2, wantShard: "lo"},
		"shard hi":    {flags: sourceFlags{builds: dir, manifest: manifest, shard: "hi"}, wantCount: 2, wantShard: "hi"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			loaded, err := loadIndex(tc.flags)
			if err != nil {
				t.Fatalf("loadIndex(%+v) = %v, want no error", tc.flags, err)
			}
			if got := loaded.suggester.Len(); got != tc.wantCount {
				t.Errorf("loadIndex(%+v) indexed %d queries, want %d", tc.flags, got, tc.wantCount)
			}
			if loaded.identity.BuildID != buildID || loaded.identity.Shard != tc.wantShard {
				t.Errorf("loadIndex(%+v) identity = %+v, want build %s, shard %q", tc.flags, loaded.identity, buildID, tc.wantShard)
			}
			if loaded.header.GeneratedAt != "2026-08-07T00:00:00Z" {
				t.Errorf("loadIndex(%+v) header = %+v, want the corpus's", tc.flags, loaded.header)
			}
		})
	}
}

func TestLoadIndexFromBuildsErrors(t *testing.T) {
	t.Parallel()

	dir, manifest := publishedBuilds(t)

	// A manifest whose shards' spans are swapped must fail the load on
	// the first entry, not serve the other shard's range.
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(manifest)))
	if err != nil {
		t.Fatalf("ReadFile = %v", err)
	}
	var m shard.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("Unmarshal = %v", err)
	}
	m.Parts["lo"], m.Parts["hi"] = m.Parts["hi"], m.Parts["lo"]
	swapped, err := json.Marshal(&m)
	if err != nil {
		t.Fatalf("Marshal = %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, buildID, "swapped.json"), swapped, 0o644); err != nil {
		t.Fatalf("WriteFile = %v", err)
	}

	tests := map[string]struct {
		flags   sourceFlags
		wantErr string
	}{
		"missing builds directory": {flags: sourceFlags{builds: filepath.Join(dir, "missing"), build: buildID}, wantErr: "open builds directory"},
		"malformed build id":       {flags: sourceFlags{builds: dir, build: "../" + buildID}, wantErr: "malformed build id"},
		"unpublished build":        {flags: sourceFlags{builds: dir, build: "20260808-0123456789ab"}, wantErr: "no such file"},
		"missing manifest":         {flags: sourceFlags{builds: dir, manifest: "nope.json", shard: "lo"}, wantErr: "read manifest"},
		"manifest outside builds":  {flags: sourceFlags{builds: dir, manifest: "../manifest.json", shard: "lo"}, wantErr: "read manifest"},
		"shard not in the table":   {flags: sourceFlags{builds: dir, manifest: manifest, shard: "mid"}, wantErr: "not in table version 1"},
		"spans of another shard":   {flags: sourceFlags{builds: dir, manifest: buildID + "/swapped.json", shard: "lo"}, wantErr: "belongs to shard hi"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := loadIndex(tc.flags)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("loadIndex(%+v) = %v, want an error containing %q", tc.flags, err, tc.wantErr)
			}
			var oor *shard.OutOfRangeError
			if name == "spans of another shard" && !errors.As(err, &oor) {
				t.Errorf("loadIndex(%+v) = %v, want a *shard.OutOfRangeError", tc.flags, err)
			}
		})
	}
}

// TestLoadIndexEmptyBuild checks that a build of no entries loads, whole
// or as a shard, into an index of no queries rather than failing, and
// that the load is logged at Warn.
func TestLoadIndexEmptyBuild(t *testing.T) {
	t.Parallel()

	dir, manifest := builds(t)

	tests := map[string]sourceFlags{
		"whole build": {builds: dir, build: buildID},
		"shard lo":    {builds: dir, manifest: manifest, shard: "lo"},
		"shard hi":    {builds: dir, manifest: manifest, shard: "hi"},
	}

	for name, flags := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			loaded, err := loadIndex(flags)
			if err != nil {
				t.Fatalf("loadIndex(%+v) = %v, want no error", flags, err)
			}
			if got := loaded.suggester.Len(); got != 0 {
				t.Errorf("loadIndex(%+v) indexed %d queries, want 0", flags, got)
			}
			if got := loaded.suggester.TopK(t.Context(), "c", 10); len(got) != 0 {
				t.Errorf("TopK(%q) on an empty build = %v, want nothing", "c", got)
			}

			record := logLoadedRecord(t, loaded)
			if want := "indexed no queries; every request gets no completions"; record["level"] != "WARN" || record["msg"] != want {
				t.Errorf("logLoaded(empty build) logged %v %q, want WARN %q", record["level"], record["msg"], want)
			}
		})
	}
}

func TestLogLoadedNonEmpty(t *testing.T) {
	t.Parallel()

	dir, _ := publishedBuilds(t)
	flags := sourceFlags{builds: dir, build: buildID}
	loaded, err := loadIndex(flags)
	if err != nil {
		t.Fatalf("loadIndex(%+v) = %v, want no error", flags, err)
	}
	record := logLoadedRecord(t, loaded)
	if record["level"] != "INFO" || record["msg"] != "indexed queries" || record["count"] != float64(4) {
		t.Errorf("logLoaded(4 queries) logged %v, want INFO %q with count 4", record, "indexed queries")
	}
}

// logLoadedRecord runs logLoaded and returns the one record it wrote.
func logLoadedRecord(t *testing.T, loaded *loadedIndex) map[string]any {
	t.Helper()

	var out bytes.Buffer
	logLoaded(slog.New(slog.NewJSONHandler(&out, nil)), loaded)
	var record map[string]any
	if err := json.Unmarshal(out.Bytes(), &record); err != nil {
		t.Fatalf("logLoaded logged %q, not one JSON record: %v", out.String(), err)
	}
	return record
}
