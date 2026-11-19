package rollup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const corpusHeader = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z","decay_per_day":0.5}`

// writeCorpus puts lines in a file named name inside dir and returns
// its path.
func writeCorpus(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	var body []byte
	for _, line := range lines {
		body = append(body, line...)
		body = append(body, '\n')
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) = %v, want no error", path, err)
	}
	return path
}

func TestFromCorpus(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	a := writeCorpus(t, dir, "a.jsonl",
		corpusHeader,
		`{"q":"cardigan","score":74110,"days":{"2026-08-07":52000,"2026-08-06":31000,"2026-08-05":18000}}`,
		`{"q":"Car Rental","score":1,"days":{"2026-08-07":40}}`,
	)
	b := writeCorpus(t, dir, "b.jsonl",
		corpusHeader,
		// Normalizes to the same query as "Car Rental" in a.jsonl, so
		// the two are counted together.
		`{"q":"car rental ","score":1,"days":{"2026-08-07":2,"2026-08-05":7}}`,
		// Its query is another day's key, so the line passes the
		// filter for that day; it must still not count toward it.
		`{"q":"2026-08-06","score":1,"days":{"2026-08-05":5}}`,
	)

	out := filepath.Join(dir, "rollups")
	got, err := FromCorpus(t.Context(), []string{a, b}, out)
	if err != nil {
		t.Fatalf("FromCorpus error = %v, want none", err)
	}

	want := map[string][]Row{
		"2026-08-05": {
			{Query: "2026-08-06", Searches: 5},
			{Query: "car rental", Searches: 7},
			{Query: "cardigan", Searches: 18000},
		},
		"2026-08-06": {
			{Query: "cardigan", Searches: 31000},
		},
		"2026-08-07": {
			{Query: "car rental", Searches: 42},
			{Query: "cardigan", Searches: 52000},
		},
	}

	if len(got) != len(want) {
		t.Fatalf("FromCorpus wrote %d rollups, want %d: %+v", len(got), len(want), got)
	}
	for i, imp := range got {
		key := imp.Day.Format(time.DateOnly)
		if i > 0 && !got[i-1].Day.Before(imp.Day) {
			t.Errorf("FromCorpus returned %s after %s, want ascending days", key, got[i-1].Day.Format(time.DateOnly))
		}
		if wantPath := filepath.Join(out, key+".jsonl"); imp.Path != wantPath {
			t.Errorf("rollup for %s at %q, want %q", key, imp.Path, wantPath)
		}

		h, err := ReadHeader(imp.Path)
		if err != nil {
			t.Fatalf("ReadHeader(%q) error = %v, want none", imp.Path, err)
		}
		if !h.Day.Equal(imp.Day) {
			t.Errorf("ReadHeader(%q).Day = %v, want %v", imp.Path, h.Day, imp.Day)
		}

		rows, err := drain(imp.Path)
		if err != nil {
			t.Fatalf("Rows(%q) error = %v, want none", imp.Path, err)
		}
		if !slices.Equal(rows, want[key]) {
			t.Errorf("rollup for %s = %+v, want %+v", key, rows, want[key])
		}
		if imp.Rows != len(want[key]) {
			t.Errorf("FromCorpus reported %d rows for %s, want %d", imp.Rows, key, len(want[key]))
		}
	}
}

func TestFromCorpusErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		wantErr error
	}{
		"entry without days": {
			lines:   []string{corpusHeader, `{"q":"car","score":1}`},
			wantErr: errNoDays,
		},
		"entry without a query": {
			lines:   []string{corpusHeader, `{"score":1,"days":{"2026-08-07":1}}`},
			wantErr: errNoQuery,
		},
		"negative count": {
			lines:   []string{corpusHeader, `{"q":"car","days":{"2026-08-07":1}}`, `{"q":"cat","days":{"2026-08-07":-1}}`},
			wantErr: errNegative,
		},
		"day that is not a date": {
			lines:   []string{corpusHeader, `{"q":"car","days":{"yesterday":1}}`},
			wantErr: errAny,
		},
		"query blank once normalized": {
			lines:   []string{corpusHeader, `{"q":"   ","days":{"2026-08-07":1}}`},
			wantErr: errAny,
		},
		"counts that overflow when summed": {
			lines: []string{
				corpusHeader,
				`{"q":"car","days":{"2026-08-07":9223372036854775807}}`,
				`{"q":"CAR","days":{"2026-08-07":1}}`,
			},
			wantErr: errOverflow,
		},
		"malformed line": {
			lines:   []string{corpusHeader, `{"q":`},
			wantErr: errAny,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			path := writeCorpus(t, dir, "c.jsonl", tc.lines...)
			_, err := FromCorpus(t.Context(), []string{path}, filepath.Join(dir, "out"))
			checkErr(t, "FromCorpus", err, tc.wantErr)
		})
	}
}

func TestFromCorpusNoCorpora(t *testing.T) {
	t.Parallel()

	if _, err := FromCorpus(t.Context(), nil, t.TempDir()); err == nil {
		t.Error("FromCorpus(nil corpora) error = nil, want an error")
	}
}

func TestFromCorpusCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := writeCorpus(t, dir, "c.jsonl", corpusHeader, `{"q":"car","days":{"2026-08-07":1}}`)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	out := filepath.Join(dir, "out")
	if _, err := FromCorpus(ctx, []string{path}, out); !errors.Is(err, context.Canceled) {
		t.Fatalf("FromCorpus with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%q) error = %v, want nothing written", out, err)
	}
}
