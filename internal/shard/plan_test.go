package shard

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/release"
	"instant-suggest/internal/suggest"
)

const header = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`

// writeCorpus writes a popularity file of the given lines to name, a
// slash-separated name inside dir, and returns its path.
func writeCorpus(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) = %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

func entry(q string, score int) string {
	return `{"q":"` + q + `","score":` + itoa(score) + `,"days":{"2026-08-07":` + itoa(score) + `}}`
}

func itoa(n int) string {
	b, err := json.Marshal(n)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// corpusLines is a published corpus: a header, then normalized queries
// in ascending byte order, across every range of letters — both of
// punct's, so that shard has two spans.
var corpusLines = []string{
	header,
	entry("1password", 9),
	entry("car rental", 98213),
	entry("cardigan", 80000),
	entry("cards", 40000),
	entry("mango", 100),
	entry("smoke", 5000),
	entry("snow", 6000),
	entry("sofa", 7000),
	entry("zebra", 1),
	entry("éclair", 3),
}

const corpusName = "b1/popularity.jsonl"

func plan(t *testing.T, dir string, table Table) PlanResult {
	t.Helper()
	result, err := Plan(t.Context(), PlanOptions{Table: table, Dir: dir, Corpus: corpusName, OutDir: "b1/shards-v3", BuildID: "b1"})
	if err != nil {
		t.Fatalf("Plan() = %v, want no error", err)
	}
	return result
}

func TestPlan(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writeCorpus(t, dir, corpusName, corpusLines...)
	result := plan(t, dir, letters)

	if result.Entries != 10 || result.Manifest != "b1/shards-v3/manifest.json" {
		t.Errorf("Plan() = %d entries, manifest %q; want 10 and %q", result.Entries, result.Manifest, "b1/shards-v3/manifest.json")
	}
	wantPerShard := map[ID]int{"punct": 2, "am": 3, "ms": 1, "sa": 1, "sz": 3}
	for id, want := range wantPerShard {
		if got := result.PerShard[id]; got != want {
			t.Errorf("shard %s holds %d entries, want %d", id, got, want)
		}
	}

	fsys := os.DirFS(dir)
	m, err := ReadManifest(fsys, result.Manifest)
	if err != nil {
		t.Fatalf("ReadManifest(%s) = %v, want no error", result.Manifest, err)
	}
	if m.BuildID != "b1" || m.Version != letters.Version || m.GeneratedAt != "2026-08-07T00:00:00Z" || m.Corpus != corpusName {
		t.Errorf("manifest = %+v, want build b1, table version %d, generated 2026-08-07, corpus %s", m, letters.Version, corpusName)
	}
	if got := len(m.Parts["punct"].Spans); got != 2 {
		t.Errorf("punct has %d spans, want 2: one per range it owns", got)
	}

	// Each shard's spans hold exactly its entries, and a tree built from
	// them answers prefixes in its range as the whole corpus does.
	whole, err := suggest.NewFromSeq(popularity.All(path))
	if err != nil {
		t.Fatalf("indexing the whole corpus: %v", err)
	}
	for _, id := range letters.Shards() {
		if got, want := m.Parts[id].Entries, wantPerShard[id]; got != want {
			t.Errorf("manifest says shard %s holds %d entries, want %d", id, got, want)
		}

		var got []popularity.Entry
		for e, err := range letters.Assert(id, m.Entries(fsys, id)) {
			if err != nil {
				t.Fatalf("reading shard %s: %v", id, err)
			}
			got = append(got, e)
		}
		var want []popularity.Entry
		for e, err := range popularity.All(path) {
			if err != nil {
				t.Fatalf("reading corpus: %v", err)
			}
			if letters.ShardFor(e.Query) == id {
				want = append(want, e)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("shard %s reads %v, want %v", id, got, want)
		}

		part, err := suggest.NewFromSeq(m.Entries(fsys, id))
		if err != nil {
			t.Fatalf("indexing shard %s: %v", id, err)
		}
		for _, prefix := range []string{"car", "card", "cardigan", "sm", "sn", "so", "ma", "1", "z", "é"} {
			if letters.ShardFor(prefix) != id || len(prefix) < letters.Depth() {
				continue
			}
			got, want := part.TopK(t.Context(), prefix, suggest.MaxK), whole.TopK(t.Context(), prefix, suggest.MaxK)
			if !slices.Equal(got, want) {
				t.Errorf("shard %s TopK(%q) = %v, whole corpus gives %v", id, prefix, got, want)
			}
		}
	}

	// The short-prefix table answers what spans shards, from the whole
	// corpus.
	short, err := ReadShortPrefix(fsys, m.ShortPrefix)
	if err != nil {
		t.Fatalf("ReadShortPrefix(%s) = %v, want no error", m.ShortPrefix, err)
	}
	if got, want := short.Depth(), letters.Depth(); got != want {
		t.Errorf("short-prefix depth = %d, want the table's %d", got, want)
	}
	for _, prefix := range []string{"", "s", "c", "sn", "1"} {
		got, ok := short.TopK(prefix, suggest.MaxK)
		if !ok {
			t.Fatalf("short-prefix table does not cover %q", prefix)
		}
		if want := whole.TopK(t.Context(), prefix, suggest.MaxK); !slices.Equal(got, want) {
			t.Errorf("short-prefix TopK(%q) = %v, whole corpus gives %v", prefix, got, want)
		}
	}

	// Planning again rewrites the same bytes, and leaves no temp files.
	before := readFile(t, filepath.Join(dir, "b1", "shards-v3", ManifestFile))
	plan(t, dir, letters)
	if after := readFile(t, filepath.Join(dir, "b1", "shards-v3", ManifestFile)); after != before {
		t.Errorf("a second Plan wrote a different manifest:\n%s\nwant\n%s", after, before)
	}
	names, err := os.ReadDir(filepath.Join(dir, "b1", "shards-v3"))
	if err != nil {
		t.Fatalf("ReadDir = %v", err)
	}
	if len(names) != 2 {
		t.Errorf("output directory holds %v, want only the manifest and the short-prefix table", names)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) = %v", path, err)
	}
	return string(data)
}

func TestPlanCRLFAndBlankLines(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	body := header + "\r\n\r\n" + entry("car", 2) + "\r\n" + entry("mango", 1) + "\r\n\r\n" + entry("snow", 3)
	path := filepath.Join(dir, "b1", "popularity.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll = %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile = %v", err)
	}
	result := plan(t, dir, letters)

	fsys := os.DirFS(dir)
	m, err := ReadManifest(fsys, result.Manifest)
	if err != nil {
		t.Fatalf("ReadManifest = %v", err)
	}
	for id, want := range map[ID][]string{"am": {"car"}, "ms": {"mango"}, "sz": {"snow"}} {
		var got []string
		for e, err := range m.Entries(fsys, id) {
			if err != nil {
				t.Fatalf("reading shard %s: %v", id, err)
			}
			got = append(got, e.Query)
		}
		if !slices.Equal(got, want) {
			t.Errorf("shard %s reads %q, want %q", id, got, want)
		}
	}
}

func TestPlanErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		change  func(o *PlanOptions)
		wantErr error
		wantMsg string
	}{
		"invalid table":          {change: func(o *PlanOptions) { o.Table = Table{} }, wantMsg: "boundary table"},
		"no builds directory":    {change: func(o *PlanOptions) { o.Dir = "" }, wantMsg: "no builds directory"},
		"corpus outside the dir": {change: func(o *PlanOptions) { o.Corpus = "../b1/popularity.jsonl" }, wantMsg: "not a name inside"},
		"absolute output dir":    {change: func(o *PlanOptions) { o.OutDir = "/tmp/out" }, wantMsg: "not a name inside"},
		"no build id":            {change: func(o *PlanOptions) { o.BuildID = "" }, wantMsg: "no build id"},
		"negative depth":         {change: func(o *PlanOptions) { o.Depth = -1 }, wantMsg: "depth -1 is negative"},
		"missing corpus":         {change: func(o *PlanOptions) { o.Corpus = "b2/popularity.jsonl" }, wantErr: os.ErrNotExist},
		// The rules are release.Validator's, tested there; these check
		// that Plan applies them and says where.
		"no header":             {lines: []string{entry("car", 1)}, wantMsg: "b1/popularity.jsonl:1: corpus has no popularity header"},
		"empty corpus":          {lines: []string{""}, wantMsg: "b1/popularity.jsonl: corpus has no popularity header"},
		"out of order":          {lines: []string{header, entry("dog", 1), entry("cat", 1)}, wantMsg: "b1/popularity.jsonl:3: query does not sort after"},
		"duplicate":             {lines: []string{header, entry("cat", 1), entry("cat", 2)}, wantMsg: "b1/popularity.jsonl:3: query does not sort after"},
		"not normalized":        {lines: []string{header, entry("Cat", 1)}, wantMsg: "b1/popularity.jsonl:2: query is not in normalized form"},
		"bad score":             {lines: []string{header, `{"q":"cat","score":-1}`}, wantMsg: "b1/popularity.jsonl:2: score is not a finite non-negative number"},
		"entry without a query": {lines: []string{header, `{"score":1}`}, wantMsg: `b1/popularity.jsonl:2: entry has no "q" field`},
		"invalid json":          {lines: []string{header, `{"q":`}, wantMsg: "b1/popularity.jsonl:2:"},
		"line too long":         {lines: []string{header, entry(strings.Repeat("a", release.MaxLine), 1)}, wantMsg: "line longer than"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			lines := tc.lines
			if lines == nil {
				lines = corpusLines
			}
			writeCorpus(t, dir, corpusName, lines...)
			opts := PlanOptions{Table: letters, Dir: dir, Corpus: corpusName, OutDir: "b1/shards-v3", BuildID: "b1"}
			if tc.change != nil {
				tc.change(&opts)
			}

			_, err := Plan(t.Context(), opts)
			if err == nil {
				t.Fatalf("Plan() = nil error, want one")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Errorf("Plan() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantMsg != "" && !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("Plan() error = %v, want one containing %q", err, tc.wantMsg)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "b1", "shards-v3", ManifestFile)); statErr == nil {
				t.Errorf("a failed Plan wrote %s", ManifestFile)
			}
		})
	}
}

func TestPlanDir(t *testing.T) {
	t.Parallel()

	whole := Table{Version: 7, Ranges: []Assignment{{Range{"", ""}, "all"}}}
	tests := map[string]struct {
		table Table
		depth int
		want  string
	}{
		"default is the table's depth":        {table: letters, want: "shards-v3-d2"},
		"single range defaults to depth one":  {table: whole, want: "shards-v7-d1"},
		"explicit depth":                      {table: letters, depth: 4, want: "shards-v3-d4"},
		"explicit depth equal to the default": {table: letters, depth: 2, want: "shards-v3-d2"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := PlanDir(tc.table, tc.depth); got != tc.want {
				t.Errorf("PlanDir(table v%d, %d) = %q, want %q", tc.table.Version, tc.depth, got, tc.want)
			}
		})
	}
}

// TestPlanDirKeepsDepthsApart checks that replanning one build and
// table at another depth, under PlanDir's names, leaves the first
// plan's short-prefix table as it was.
func TestPlanDirKeepsDepthsApart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCorpus(t, dir, corpusName, corpusLines...)
	planAt := func(depth int) PlanResult {
		t.Helper()
		result, err := Plan(t.Context(), PlanOptions{
			Table: letters, Dir: dir, Corpus: corpusName,
			OutDir: "b1/" + PlanDir(letters, depth), BuildID: "b1", Depth: depth,
		})
		if err != nil {
			t.Fatalf("Plan(depth %d) = %v, want no error", depth, err)
		}
		return result
	}

	first := planAt(0)
	shortPath := filepath.Join(dir, "b1", PlanDir(letters, 0), ShortPrefixFile)
	before := readFile(t, shortPath)
	second := planAt(4)

	if first.Manifest == second.Manifest {
		t.Errorf("plans at depths 2 and 4 share the manifest %q, want one each", first.Manifest)
	}
	if after := readFile(t, shortPath); after != before {
		t.Errorf("replanning at depth 4 changed the depth-2 short-prefix table")
	}
	fsys := os.DirFS(dir)
	for _, r := range []PlanResult{first, second} {
		m, err := ReadManifest(fsys, r.Manifest)
		if err != nil {
			t.Fatalf("ReadManifest(%q) = %v, want no error", r.Manifest, err)
		}
		short, err := ReadShortPrefix(fsys, m.ShortPrefix)
		if err != nil {
			t.Fatalf("ReadShortPrefix(%q) = %v, want no error", m.ShortPrefix, err)
		}
		if want := "b1/shards-v3-d" + itoa(short.Depth()) + "/" + ManifestFile; r.Manifest != want {
			t.Errorf("manifest %q holds a depth-%d short-prefix table, want it named %q", r.Manifest, short.Depth(), want)
		}
	}
}

// TestPlanEmptyCorpus checks that a published corpus of no entries
// plans to shards of no spans, which load as empty.
func TestPlanEmptyCorpus(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCorpus(t, dir, corpusName, header)
	result := plan(t, dir, letters)
	if result.Entries != 0 {
		t.Errorf("Plan() of an empty corpus = %d entries, want 0", result.Entries)
	}

	fsys := os.DirFS(dir)
	m, err := ReadManifest(fsys, result.Manifest)
	if err != nil {
		t.Fatalf("ReadManifest(%q) = %v, want no error", result.Manifest, err)
	}
	for _, id := range letters.Shards() {
		if part := m.Parts[id]; part.Entries != 0 || len(part.Spans) != 0 {
			t.Errorf("shard %s of an empty corpus = %+v, want no entries or spans", id, part)
		}
		for e, err := range m.Entries(fsys, id) {
			t.Errorf("shard %s of an empty corpus yielded %+v, %v; want nothing", id, e, err)
		}
	}
}

func TestPlanTableChanged(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	writeCorpus(t, dir, corpusName, corpusLines...)
	plan(t, dir, letters)
	before := readFile(t, filepath.Join(dir, "b1", "shards-v3", ManifestFile))

	moved := letters
	moved.Ranges = slices.Clone(letters.Ranges)
	moved.Ranges[3].Hi, moved.Ranges[4].Lo = "so", "so"
	bumped := letters
	bumped.Version++

	for name, table := range map[string]Table{"same version, new cut": moved, "new version, same directory": bumped} {
		_, err := Plan(t.Context(), PlanOptions{Table: table, Dir: dir, Corpus: corpusName, OutDir: "b1/shards-v3", BuildID: "b1"})
		if !errors.Is(err, ErrTableChanged) {
			t.Errorf("%s: Plan() error = %v, want %v", name, err, ErrTableChanged)
		}
	}
	if after := readFile(t, filepath.Join(dir, "b1", "shards-v3", ManifestFile)); after != before {
		t.Errorf("a refused Plan changed the manifest")
	}
}

func TestPlanCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lines := make([]string, 0, cancelEvery+2)
	lines = append(lines, header)
	for i := range cancelEvery + 1 {
		lines = append(lines, entry("q"+strings.Repeat("0", 6-len(itoa(i)))+itoa(i), i))
	}
	writeCorpus(t, dir, corpusName, lines...)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := Plan(ctx, PlanOptions{Table: letters, Dir: dir, Corpus: corpusName, OutDir: "b1/shards-v3", BuildID: "b1"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Plan() with a cancelled context = %v, want %v", err, context.Canceled)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "b1", "shards-v3", ManifestFile)); statErr == nil {
		t.Errorf("a cancelled Plan wrote %s", ManifestFile)
	}
}
