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
	"instant-suggest/internal/suggest"
)

const header = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z"}`

// writeCorpus writes a popularity file of the given lines under dir.
func writeCorpus(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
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

// corpusLines is the corpus the split tests share: entries across every
// range of letters, a duplicate across files, and one with raw case.
var corpusLines = [][]string{
	{header, entry("car rental", 98213), entry("cardigan", 74110), entry("Smoke", 5000), entry("snow", 6000), entry("mango", 100)},
	{header, entry("cards", 40000), entry("sofa", 7000), entry("1password", 9), entry("zebra", 1), entry("cardigan", 80000), entry("éclair", 3)},
}

func TestSplit(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	inputs := []string{
		writeCorpus(t, dir, "a.jsonl", corpusLines[0]...),
		writeCorpus(t, dir, "b.jsonl", corpusLines[1]...),
	}
	out := filepath.Join(dir, "out")

	result, err := Split(t.Context(), SplitOptions{Table: letters, Inputs: inputs, OutDir: out, BuildID: "b1"})
	if err != nil {
		t.Fatalf("Split() = %v, want no error", err)
	}
	if result.Entries != 11 {
		t.Errorf("Split routed %d entries, want 11", result.Entries)
	}
	wantPerShard := map[ID]int{"punct": 2, "am": 4, "ms": 1, "sa": 1, "sz": 3}
	for id, want := range wantPerShard {
		if got := result.PerShard[id]; got != want {
			t.Errorf("shard %s received %d entries, want %d", id, got, want)
		}
	}

	m, err := ReadManifest(result.Manifest)
	if err != nil {
		t.Fatalf("ReadManifest(%s) = %v, want no error", result.Manifest, err)
	}
	if m.BuildID != "b1" || m.Version != letters.Version || m.GeneratedAt != "2026-08-07T00:00:00Z" {
		t.Errorf("manifest = %+v, want build b1, table version %d, generated 2026-08-07", m, letters.Version)
	}

	// Every shard's files are exactly its range, and a tree built from
	// them answers prefixes in that range as the whole corpus does.
	whole, err := suggest.NewFromSeq(popularity.AllFiles(inputs...))
	if err != nil {
		t.Fatalf("indexing the whole corpus: %v", err)
	}
	for _, id := range letters.Shards() {
		files, err := m.ShardFiles(id)
		if err != nil {
			t.Fatalf("ShardFiles(%s) = %v, want no error", id, err)
		}
		if got, want := m.Corpora[id].Entries, wantPerShard[id]; got != want {
			t.Errorf("manifest says shard %s holds %d entries, want %d", id, got, want)
		}
		h, err := popularity.ReadHeader(files[0])
		if err != nil || h.Format != "popularity" {
			t.Errorf("shard %s file header = %+v, %v; want the corpus header", id, h, err)
		}

		for entry, err := range popularity.AllFiles(files...) {
			if err != nil {
				t.Fatalf("reading shard %s: %v", id, err)
			}
			if got := letters.ShardFor(suggest.Normalize(entry.Query)); got != id {
				t.Errorf("shard %s file holds %q, which belongs to %s", id, entry.Query, got)
			}
		}

		part, err := suggest.NewFromSeq(popularity.AllFiles(files...))
		if err != nil {
			t.Fatalf("indexing shard %s: %v", id, err)
		}
		for _, prefix := range []string{"car", "card", "cardigan", "sm", "sn", "so", "ma", "1", "z", "é"} {
			if letters.ShardFor(suggest.Normalize(prefix)) != id || len(prefix) < letters.Depth() {
				continue
			}
			got, want := part.TopK(t.Context(), prefix, suggest.MaxK), whole.TopK(t.Context(), prefix, suggest.MaxK)
			if !slices.Equal(got, want) {
				t.Errorf("shard %s TopK(%q) = %v, whole corpus gives %v", id, prefix, got, want)
			}
		}
	}

	// The short-prefix table answers what spans shards, from the whole
	// corpus, and the duplicate keeps the higher score as the tree does.
	short, err := ReadShortPrefix(m.ShortPrefixPath())
	if err != nil {
		t.Fatalf("ReadShortPrefix() = %v, want no error", err)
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
	if _, ok := short.TopK("car", suggest.MaxK); ok {
		t.Errorf("short-prefix table claims to cover %q, longer than its depth", "car")
	}

	// A line is copied through intact, extra fields included.
	amFiles, err := m.ShardFiles("am")
	if err != nil {
		t.Fatalf("ShardFiles(am) = %v", err)
	}
	raw, err := os.ReadFile(amFiles[0])
	if err != nil {
		t.Fatalf("reading %s: %v", amFiles[0], err)
	}
	if !strings.Contains(string(raw), entry("car rental", 98213)) {
		t.Errorf("shard am file does not carry the original line for %q:\n%s", "car rental", raw)
	}
}

func TestSplitErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	good := writeCorpus(t, dir, "good.jsonl", header, entry("car", 1))
	noHeader := writeCorpus(t, dir, "noheader.jsonl", entry("car", 1))
	badLine := writeCorpus(t, dir, "bad.jsonl", header, `{"score":1}`)
	invalid := writeCorpus(t, dir, "invalid.jsonl", header, `{"q":`)

	base := SplitOptions{Table: letters, Inputs: []string{good}, BuildID: "b"}

	tests := map[string]struct {
		change  func(o *SplitOptions)
		wantErr string
	}{
		"invalid table":       {change: func(o *SplitOptions) { o.Table = Table{} }, wantErr: "boundary table"},
		"no inputs":           {change: func(o *SplitOptions) { o.Inputs = nil }, wantErr: "no input"},
		"no output directory": {change: func(o *SplitOptions) { o.OutDir = "" }, wantErr: "no output"},
		"no build id":         {change: func(o *SplitOptions) { o.BuildID = "" }, wantErr: "no build id"},
		"corpus without header": {
			change:  func(o *SplitOptions) { o.Inputs = []string{noHeader} },
			wantErr: "no header",
		},
		"entry without a query": {
			change:  func(o *SplitOptions) { o.Inputs = []string{badLine} },
			wantErr: `bad.jsonl:2: entry has no "q" field`,
		},
		"invalid json line": {
			change:  func(o *SplitOptions) { o.Inputs = []string{invalid} },
			wantErr: "invalid.jsonl:2:",
		},
		"missing input": {
			change:  func(o *SplitOptions) { o.Inputs = []string{filepath.Join(dir, "missing.jsonl")} },
			wantErr: "missing.jsonl",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			opts := base
			opts.OutDir = t.TempDir()
			tc.change(&opts)
			_, err := Split(t.Context(), opts)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Split() error = %v, want one containing %q", err, tc.wantErr)
			}
			if _, statErr := os.Stat(filepath.Join(opts.OutDir, ManifestFile)); statErr == nil {
				t.Errorf("a failed Split wrote %s", ManifestFile)
			}
		})
	}
}

func TestSplitCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lines := make([]string, 0, cancelEvery+2)
	lines = append(lines, header)
	for i := range cancelEvery + 1 {
		lines = append(lines, entry("q"+itoa(i), i))
	}
	input := writeCorpus(t, dir, "big.jsonl", lines...)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	out := filepath.Join(dir, "out")
	_, err := Split(ctx, SplitOptions{Table: letters, Inputs: []string{input}, OutDir: out, BuildID: "b"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Split() with a cancelled context = %v, want %v", err, context.Canceled)
	}
	if _, statErr := os.Stat(filepath.Join(out, ManifestFile)); statErr == nil {
		t.Errorf("a cancelled Split wrote %s", ManifestFile)
	}
}

func TestShortPrefix(t *testing.T) {
	t.Parallel()

	p := NewShortPrefix(2, 2)
	for _, e := range []struct {
		key   string
		score float64
	}{
		{"car", 3}, {"cat", 5}, {"cab", 1}, {"dog", 4}, {"é", 2}, {"cat", 6},
	} {
		p.Add(e.key, e.score)
	}

	tests := map[string]struct {
		prefix string
		k      int
		want   []suggest.Completion
		wantOK bool
	}{
		"empty prefix ranks everything":   {prefix: "", k: 2, want: []suggest.Completion{{Query: "cat", Score: 6}, {Query: "dog", Score: 4}}, wantOK: true},
		"one byte":                        {prefix: "c", k: 2, want: []suggest.Completion{{Query: "cat", Score: 6}, {Query: "car", Score: 3}}, wantOK: true},
		"two bytes":                       {prefix: "ca", k: 1, want: []suggest.Completion{{Query: "cat", Score: 6}}, wantOK: true},
		"multi-byte character at depth":   {prefix: "é", k: 2, want: []suggest.Completion{{Query: "é", Score: 2}}, wantOK: true},
		"covered prefix with no hits":     {prefix: "x", k: 2, want: nil, wantOK: true},
		"cut inside a character is unset": {prefix: "\xc3", k: 2, want: nil, wantOK: true},
		"beyond depth":                    {prefix: "cat", k: 2, want: nil, wantOK: false},
		"non-positive k":                  {prefix: "c", k: 0, want: nil, wantOK: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := p.TopK(tc.prefix, tc.k)
			if ok != tc.wantOK || !slices.Equal(got, tc.want) {
				t.Errorf("TopK(%q, %d) = %v, %v; want %v, %v", tc.prefix, tc.k, got, ok, tc.want, tc.wantOK)
			}
		})
	}

	t.Run("result is the caller's", func(t *testing.T) {
		t.Parallel()
		got, _ := p.TopK("c", 2)
		got[0].Query = "changed"
		again, _ := p.TopK("c", 2)
		if again[0].Query != "cat" {
			t.Errorf("mutating a TopK result changed the table: %v", again)
		}
	})
}

func TestShortPrefixJSONRoundTrip(t *testing.T) {
	t.Parallel()

	p := NewShortPrefix(1, 3)
	p.Add("car", 3)
	p.Add("cat", 5)
	p.Add("dog", 4)

	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	var back ShortPrefix
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("Unmarshal(%s) = %v", data, err)
	}
	for _, prefix := range []string{"", "c", "d"} {
		got, _ := back.TopK(prefix, 3)
		want, _ := p.TopK(prefix, 3)
		if !slices.Equal(got, want) {
			t.Errorf("after round trip TopK(%q) = %v, want %v", prefix, got, want)
		}
	}

	// A hand-edited file is re-ranked and bounded rather than trusted.
	edited := `{"depth":1,"k":1,"prefixes":{"c":[{"query":"car","score":3},{"query":"cat","score":5}]}}`
	var from ShortPrefix
	if err := json.Unmarshal([]byte(edited), &from); err != nil {
		t.Fatalf("Unmarshal(edited) = %v", err)
	}
	if got, _ := from.TopK("c", 5); !slices.Equal(got, []suggest.Completion{{Query: "cat", Score: 5}}) {
		t.Errorf("edited table TopK(\"c\") = %v, want the single best entry", got)
	}

	for name, bad := range map[string]string{
		"prefix longer than depth": `{"depth":1,"k":1,"prefixes":{"ca":[]}}`,
		"k below one":              `{"depth":1,"k":0,"prefixes":{}}`,
		"not json":                 `{`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var sp ShortPrefix
			if err := json.Unmarshal([]byte(bad), &sp); err == nil {
				t.Errorf("Unmarshal(%s) = nil error, want one", bad)
			}
		})
	}
}

func TestReadManifestErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
		return path
	}
	table := `"table_version":1,"ranges":[{"lo":"","hi":"","shard":"all"}]`

	tests := map[string]string{
		"missing file":        filepath.Join(dir, "missing.json"),
		"invalid json":        write("bad.json", `{`),
		"no build id":         write("nobuild.json", `{`+table+`,"shards":{"all":{"files":["all/p.jsonl"]}},"short_prefix":"s.json"}`),
		"shard without files": write("nofiles.json", `{"build_id":"b",`+table+`,"shards":{},"short_prefix":"s.json"}`),
		"no short prefix":     write("noshort.json", `{"build_id":"b",`+table+`,"shards":{"all":{"files":["all/p.jsonl"]}}}`),
		"invalid table":       write("badtable.json", `{"build_id":"b","table_version":0,"ranges":[],"shards":{},"short_prefix":"s.json"}`),
	}
	for name, path := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ReadManifest(path); err == nil {
				t.Errorf("ReadManifest(%s) = nil error, want one", path)
			}
		})
	}

	t.Run("paths resolve against the manifest", func(t *testing.T) {
		t.Parallel()
		path := write("ok.json", `{"build_id":"b",`+table+`,"shards":{"all":{"files":["all/p.jsonl"]}},"short_prefix":"s.json"}`)
		m, err := ReadManifest(path)
		if err != nil {
			t.Fatalf("ReadManifest(ok) = %v", err)
		}
		files, err := m.ShardFiles("all")
		if err != nil || !slices.Equal(files, []string{filepath.Join(dir, "all", "p.jsonl")}) {
			t.Errorf("ShardFiles(all) = %v, %v; want the path under %s", files, err, dir)
		}
		if got, want := m.ShortPrefixPath(), filepath.Join(dir, "s.json"); got != want {
			t.Errorf("ShortPrefixPath() = %q, want %q", got, want)
		}
		if _, err := m.ShardFiles("other"); err == nil {
			t.Errorf("ShardFiles(other) = nil error, want one for a shard not in the table")
		}
	})
}
