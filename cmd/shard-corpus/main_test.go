package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"instant-suggest/internal/release"
	"instant-suggest/internal/shard"
)

// table splits the key space in two at "m", so its depth is 1.
var table = shard.Table{
	Version: 4,
	Ranges: []shard.Assignment{
		{Range: shard.Range{Lo: "", Hi: "m"}, Shard: "lo"},
		{Range: shard.Range{Lo: "m", Hi: ""}, Shard: "hi"},
	},
}

// publish publishes a corpus of the given entry lines, already sorted,
// into the builds directory dir and returns its id.
func publish(t *testing.T, dir string, entries ...string) string {
	t.Helper()

	lines := append([]string{`{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`}, entries...)
	src := filepath.Join(t.TempDir(), "popularity.jsonl")
	if err := os.WriteFile(src, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", src, err)
	}
	report, err := release.Publish(t.Context(), src, dir)
	if err != nil {
		t.Fatalf("Publish(%q) error = %v, want none (report %+v)", src, err, report)
	}
	return report.BuildID
}

func TestRun(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// older plans the first of two published builds by its id;
		// otherwise the build id is left empty, meaning LATEST.
		older     bool
		depth     int
		wantDepth int
	}{
		"published build, table depth": {wantDepth: 1},
		"published build, -depth 3":    {depth: 3, wantDepth: 3},
		"older build by id":            {older: true, wantDepth: 1},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			first := publish(t, dir, `{"q":"car","score":5}`, `{"q":"zebra","score":1}`)
			latest := publish(t, dir, `{"q":"car","score":5}`, `{"q":"mango","score":2}`, `{"q":"zebra","score":1}`)
			id, wantID, wantEntries := "", latest, 3
			if tc.older {
				id, wantID, wantEntries = first, first, 2
			}

			gotID, result, err := run(t.Context(), dir, id, table, tc.depth)
			if err != nil {
				t.Fatalf("run(%q, depth %d) error = %v, want none", id, tc.depth, err)
			}
			if gotID != wantID || result.Entries != wantEntries {
				t.Errorf("run(%q, depth %d) = %s with %d entries, want %s with %d", id, tc.depth, gotID, result.Entries, wantID, wantEntries)
			}

			wantName := wantID + "/shards-v4-d" + strconv.Itoa(tc.wantDepth) + "/" + shard.ManifestFile
			if result.Manifest != wantName {
				t.Errorf("run(%q, depth %d) manifest = %q, want %q", id, tc.depth, result.Manifest, wantName)
			}
			name, err := manifestName(dir, id, table, tc.depth)
			if err != nil || name != result.Manifest {
				t.Errorf("manifestName(%q, depth %d) = %q, %v; want %q, the name run wrote", id, tc.depth, name, err, result.Manifest)
			}

			fsys := os.DirFS(dir)
			m, err := shard.ReadManifest(fsys, result.Manifest)
			if err != nil {
				t.Fatalf("ReadManifest(%q) error = %v, want none", result.Manifest, err)
			}
			short, err := shard.ReadShortPrefix(fsys, m.ShortPrefix)
			if err != nil {
				t.Fatalf("ReadShortPrefix(%q) error = %v, want none", m.ShortPrefix, err)
			}
			if m.BuildID != wantID || short.Depth() != tc.wantDepth {
				t.Errorf("planned manifest = build %s, short-prefix depth %d; want %s, %d", m.BuildID, short.Depth(), wantID, tc.wantDepth)
			}
		})
	}
}

// TestRunEmptyBuild checks that a published build of no entries plans,
// so it can be served, with every shard empty.
func TestRunEmptyBuild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	id := publish(t, dir)

	_, result, err := run(t.Context(), dir, "", table, 0)
	if err != nil {
		t.Fatalf("run on an empty build error = %v, want none", err)
	}
	if result.Entries != 0 || result.PerShard["lo"] != 0 || result.PerShard["hi"] != 0 {
		t.Errorf("run on an empty build = %+v, want no entries anywhere", result)
	}
	if want := id + "/shards-v4-d1/" + shard.ManifestFile; result.Manifest != want {
		t.Errorf("run on an empty build manifest = %q, want %q", result.Manifest, want)
	}
}

func TestRunErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		publish bool
		id      string
		depth   int
		wantErr error  // checked with errors.Is when set
		wantMsg string // checked as a substring when set
	}{
		"nothing published": {wantErr: fs.ErrNotExist, wantMsg: "read the published build"},
		"malformed id":      {publish: true, id: "../x", wantMsg: "malformed build id"},
		"unpublished id":    {publish: true, id: "20260808-0123456789ab", wantErr: fs.ErrNotExist},
		"negative depth":    {publish: true, depth: -1, wantMsg: "negative"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tc.publish {
				publish(t, dir, `{"q":"car","score":5}`)
			}
			_, _, err := run(t.Context(), dir, tc.id, table, tc.depth)
			checkErr(t, "run", err, tc.wantErr, tc.wantMsg)
		})
	}
}

func TestManifestNameErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		publish bool
		id      string
		wantErr error
		wantMsg string
	}{
		"nothing published": {wantErr: fs.ErrNotExist, wantMsg: "read the published build"},
		"malformed id":      {publish: true, id: "../x", wantMsg: "malformed build id"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tc.publish {
				publish(t, dir, `{"q":"car","score":5}`)
			}
			_, err := manifestName(dir, tc.id, table, 0)
			checkErr(t, "manifestName", err, tc.wantErr, tc.wantMsg)
		})
	}
}

// TestManifestNameWritesNothing checks that naming a plan neither plans
// it nor takes the lock: a name can be printed while a publish runs.
func TestManifestNameWritesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	id := publish(t, dir, `{"q":"car","score":5}`)

	name, err := manifestName(dir, "", table, 2)
	if err != nil {
		t.Fatalf("manifestName error = %v, want none", err)
	}
	if want := id + "/shards-v4-d2/" + shard.ManifestFile; name != want {
		t.Errorf("manifestName(depth 2) = %q, want %q", name, want)
	}
	if _, err := os.Stat(filepath.Join(dir, id, "shards-v4-d2")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(plan directory) after manifestName error = %v, want %v", err, fs.ErrNotExist)
	}
}

// checkErr fails the test unless err is wantErr (when set) and contains
// wantMsg (when set).
func checkErr(t *testing.T, call string, err, wantErr error, wantMsg string) {
	t.Helper()

	if err == nil {
		t.Fatalf("%s error = nil, want an error", call)
	}
	if wantErr != nil && !errors.Is(err, wantErr) {
		t.Errorf("%s error = %v, want %v", call, err, wantErr)
	}
	if wantMsg != "" && !strings.Contains(err.Error(), wantMsg) {
		t.Errorf("%s error = %v, want one containing %q", call, err, wantMsg)
	}
}
