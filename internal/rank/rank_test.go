package rank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/rollup"
)

// date returns midnight UTC on the given day of August 2026, the month
// every fixture here lives in.
func date(d int) time.Time {
	return time.Date(2026, 8, d, 0, 0, 0, 0, time.UTC)
}

// writeRollup writes rows as the rollup for day into dir and returns
// its path.
func writeRollup(t *testing.T, dir string, day time.Time, rows ...rollup.Row) string {
	t.Helper()

	path := filepath.Join(dir, day.Format(time.DateOnly)+".jsonl")
	if _, err := rollup.Write(t.Context(), path, day, slices.Values(rows)); err != nil {
		t.Fatalf("rollup.Write(%q) error = %v, want none", path, err)
	}
	return path
}

// corpusLine is an entry as Build writes it, decoded with its days.
type corpusLine struct {
	Query string             `json:"q"`
	Score float64            `json:"score"`
	Days  map[string]float64 `json:"days"`
}

// readCorpus returns the header and entries of a corpus Build wrote.
func readCorpus(t *testing.T, path string) (popularity.Header, []corpusLine) {
	t.Helper()

	header, err := popularity.ReadHeader(path)
	if err != nil {
		t.Fatalf("popularity.ReadHeader(%q) error = %v, want none", path, err)
	}
	var entries []corpusLine
	for line, err := range popularity.Lines(path) {
		if err != nil {
			t.Fatalf("popularity.Lines(%q) error = %v, want none", path, err)
		}
		var e corpusLine
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("Unmarshal(%q) error = %v, want none", line, err)
		}
		if e.Query == "" {
			continue // the header
		}
		entries = append(entries, e)
	}
	return header, entries
}

func TestBuildScoresByDecayedActivity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// Cardigan's three days at 0.5 per day, newest first, score
	// 52000 + 31000·0.5 + 18000·0.25 = 72000.
	rollups := []string{
		writeRollup(t, dir, date(5), rollup.Row{Query: "cardigan", Searches: 18000}),
		writeRollup(t, dir, date(6),
			rollup.Row{Query: "car rental", Searches: 30000},
			rollup.Row{Query: "cardigan", Searches: 31000},
		),
		writeRollup(t, dir, date(7),
			rollup.Row{Query: "car rental", Searches: 41000},
			rollup.Row{Query: "cardigan", Searches: 52000},
		),
	}

	out := filepath.Join(dir, "build", "popularity.jsonl")
	result, err := Build(t.Context(), out, Options{Rollups: rollups})
	if err != nil {
		t.Fatalf("Build error = %v, want none", err)
	}

	header, entries := readCorpus(t, out)
	wantHeader := popularity.Header{
		Format:      "popularity",
		Version:     1,
		K:           10,
		GeneratedAt: "2026-08-07T00:00:00Z",
		DecayPerDay: 0.5,
	}
	if header != wantHeader {
		t.Errorf("header = %+v, want %+v", header, wantHeader)
	}

	want := []corpusLine{
		{Query: "car rental", Score: 56000, Days: map[string]float64{"2026-08-06": 30000, "2026-08-07": 41000}},
		{Query: "cardigan", Score: 72000, Days: map[string]float64{"2026-08-05": 18000, "2026-08-06": 31000, "2026-08-07": 52000}},
	}
	assertEntries(t, entries, want)

	if !result.AsOf.Equal(date(7)) {
		t.Errorf("Result.AsOf = %v, want %v (the newest rollup's day)", result.AsOf, date(7))
	}
	if wantDays := []time.Time{date(5), date(6), date(7)}; !slices.EqualFunc(result.Days, wantDays, time.Time.Equal) {
		t.Errorf("Result.Days = %v, want %v", result.Days, wantDays)
	}
	if result.Entries != 2 || result.Dropped != 0 || len(result.Skipped) != 0 {
		t.Errorf("Result = {Entries:%d Dropped:%d Skipped:%v}, want {Entries:2 Dropped:0 Skipped:[]}",
			result.Entries, result.Dropped, result.Skipped)
	}
}

// assertEntries compares entries field by field, scores to within a
// rounding error.
func assertEntries(t *testing.T, got, want []corpusLine) {
	t.Helper()

	if len(got) != len(want) {
		t.Fatalf("corpus holds %d entries %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Query != w.Query || math.Abs(g.Score-w.Score) > 1e-9*math.Max(1, w.Score) || !mapsEqual(g.Days, w.Days) {
			t.Errorf("entry %d = %+v, want %+v", i, g, w)
		}
	}
}

func mapsEqual(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func TestBuildOptions(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		opts        Options // Rollups is filled in by the test
		want        []corpusLine
		wantAsOf    time.Time
		wantSkipped int
		wantDropped int
	}{
		"window leaves out older days": {
			opts:        Options{Window: 2},
			want:        []corpusLine{{Query: "car", Score: 8 + 4*0.5, Days: map[string]float64{"2026-08-06": 4, "2026-08-07": 8}}},
			wantAsOf:    date(7),
			wantSkipped: 1,
			wantDropped: 1, // "cat" has only clicks
		},
		"as-of in the past skips later rollups and ages the rest from it": {
			opts:        Options{AsOf: date(6)},
			want:        []corpusLine{{Query: "car", Score: 4 + 2*0.5, Days: map[string]float64{"2026-08-05": 2, "2026-08-06": 4}}},
			wantAsOf:    date(6),
			wantSkipped: 1, // the 7th, and with it "cat"
		},
		"as-of is reduced to its calendar date": {
			opts:        Options{AsOf: time.Date(2026, 8, 6, 23, 59, 0, 0, time.FixedZone("UTC-7", -7*60*60))},
			want:        []corpusLine{{Query: "car", Score: 4 + 2*0.5, Days: map[string]float64{"2026-08-05": 2, "2026-08-06": 4}}},
			wantAsOf:    date(6),
			wantSkipped: 1, // the 7th, and with it "cat"
		},
		"no decay sums the days": {
			opts:        Options{DecayPerDay: 1},
			want:        []corpusLine{{Query: "car", Score: 2 + 4 + 8, Days: map[string]float64{"2026-08-05": 2, "2026-08-06": 4, "2026-08-07": 8}}},
			wantAsOf:    date(7),
			wantDropped: 1,
		},
		"click weight counts clicks as activity": {
			opts: Options{ClickWeight: 0.5},
			want: []corpusLine{
				{Query: "car", Score: 8 + 4*0.5 + 2*0.25, Days: map[string]float64{"2026-08-05": 2, "2026-08-06": 4, "2026-08-07": 8}},
				{Query: "cat", Score: 3 * 0.5, Days: map[string]float64{"2026-08-07": 3 * 0.5}},
			},
			wantAsOf: date(7),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			tc.opts.Rollups = []string{
				writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 8}, rollup.Row{Query: "cat", Clicks: 3}),
				writeRollup(t, dir, date(5), rollup.Row{Query: "car", Searches: 2}),
				writeRollup(t, dir, date(6), rollup.Row{Query: "car", Searches: 4}),
			}

			out := filepath.Join(dir, "popularity.jsonl")
			result, err := Build(t.Context(), out, tc.opts)
			if err != nil {
				t.Fatalf("Build(%+v) error = %v, want none", tc.opts, err)
			}
			_, entries := readCorpus(t, out)
			assertEntries(t, entries, tc.want)

			if !result.AsOf.Equal(tc.wantAsOf) {
				t.Errorf("Result.AsOf = %v, want %v", result.AsOf, tc.wantAsOf)
			}
			if len(result.Skipped) != tc.wantSkipped || result.Dropped != tc.wantDropped {
				t.Errorf("Result = {Skipped:%v Dropped:%d}, want %d skipped and %d dropped",
					result.Skipped, result.Dropped, tc.wantSkipped, tc.wantDropped)
			}
		})
	}
}

func TestBuildIsReproducible(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	var rollups []string
	for d := 1; d <= 7; d++ {
		rollups = append(rollups, writeRollup(t, dir, date(d),
			rollup.Row{Query: "alpha", Searches: int64(d * 3)},
			rollup.Row{Query: "beta", Searches: int64(10 - d), Clicks: int64(d)},
		))
	}
	opts := Options{Rollups: rollups, DecayPerDay: 0.9, ClickWeight: 0.3}

	first := filepath.Join(dir, "first.jsonl")
	if _, err := Build(t.Context(), first, opts); err != nil {
		t.Fatalf("Build(%q) error = %v, want none", first, err)
	}
	// Same rollups listed in another order.
	slices.Reverse(opts.Rollups)
	second := filepath.Join(dir, "second.jsonl")
	if _, err := Build(t.Context(), second, opts); err != nil {
		t.Fatalf("Build(%q) error = %v, want none", second, err)
	}

	a, err := os.ReadFile(first)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v, want none", first, err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v, want none", second, err)
	}
	if !bytes.Equal(a, b) {
		t.Errorf("two builds of the same rollups differ:\n%s\nvs\n%s", a, b)
	}
}

// TestBuildEmptyRollups checks that rollups of no rows build a corpus of
// no entries, with the usual header, rather than failing.
func TestBuildEmptyRollups(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rollups := []string{writeRollup(t, dir, date(6)), writeRollup(t, dir, date(7))}
	out := filepath.Join(t.TempDir(), "popularity.jsonl")

	result, err := Build(t.Context(), out, Options{Rollups: rollups})
	if err != nil {
		t.Fatalf("Build of empty rollups error = %v, want none", err)
	}
	if result.Entries != 0 {
		t.Errorf("Build of empty rollups = %+v, want 0 entries", result)
	}
	header, entries := readCorpus(t, out)
	if header.GeneratedAt != "2026-08-07T00:00:00Z" {
		t.Errorf("header generated_at = %q, want the newest rollup's day", header.GeneratedAt)
	}
	if len(entries) != 0 {
		t.Errorf("corpus entries = %+v, want none", entries)
	}
}

func TestBuildErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		opts    func(dir string) Options
		wantErr error // nil means any error
	}{
		"no rollups": {
			opts: func(string) Options { return Options{} },
		},
		"negative window": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, Window: -1} },
		},
		"decay above one": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, DecayPerDay: 1.5} },
		},
		"negative decay": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, DecayPerDay: -0.5} },
		},
		"NaN decay": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, DecayPerDay: math.NaN()} },
		},
		"negative click weight": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, ClickWeight: -1} },
		},
		"infinite click weight": {
			opts: func(dir string) Options { return Options{Rollups: []string{"x"}, ClickWeight: math.Inf(1)} },
		},
		"missing rollup": {
			opts: func(dir string) Options {
				return Options{Rollups: []string{filepath.Join(dir, "missing.jsonl")}}
			},
			wantErr: os.ErrNotExist,
		},
		"two rollups for one day": {
			opts: func(dir string) Options {
				a := writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 1})
				b := filepath.Join(dir, "copy.jsonl")
				if _, err := rollup.Write(t.Context(), b, date(7), slices.Values([]rollup.Row{{Query: "car", Searches: 1}})); err != nil {
					t.Fatalf("rollup.Write(%q) error = %v, want none", b, err)
				}
				return Options{Rollups: []string{a, b}}
			},
			wantErr: errDuplicateDay,
		},
		"as-of after the newest rollup": {
			// The 8th's rollup has not arrived: building anyway would
			// rank as the 7th did, under the 8th's date.
			opts: func(dir string) Options {
				return Options{
					Rollups: []string{
						writeRollup(t, dir, date(6), rollup.Row{Query: "car", Searches: 1}),
						writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 1}),
					},
					AsOf: date(8),
				}
			},
			wantErr: errNoAsOfRollup,
		},
		"as-of between rollups": {
			opts: func(dir string) Options {
				return Options{
					Rollups: []string{
						writeRollup(t, dir, date(5), rollup.Row{Query: "car", Searches: 1}),
						writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 1}),
					},
					AsOf: date(6),
				}
			},
			wantErr: errNoAsOfRollup,
		},
		"every rollup outside the window": {
			opts: func(dir string) Options {
				return Options{
					Rollups: []string{writeRollup(t, dir, date(1), rollup.Row{Query: "car", Searches: 1})},
					AsOf:    date(20),
				}
			},
			wantErr: errNoAsOfRollup,
		},
		"every rollup after as-of": {
			opts: func(dir string) Options {
				return Options{
					Rollups: []string{writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 1})},
					AsOf:    date(6),
				}
			},
			wantErr: errNoAsOfRollup,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			out := filepath.Join(dir, "popularity.jsonl")
			_, err := Build(t.Context(), out, tc.opts(dir))
			if err == nil {
				t.Fatal("Build error = nil, want an error")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("Build error = %v, want %v", err, tc.wantErr)
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("Stat(%q) error = %v, want no corpus written", out, err)
			}
		})
	}
}

func TestBuildKeepsPreviousCorpusOnFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	good := writeRollup(t, dir, date(6), rollup.Row{Query: "car", Searches: 1})
	// A header that reads fine and rows that break part-way through, so
	// the failure comes after the output has been started.
	bad := filepath.Join(dir, "bad.jsonl")
	body := `{"format":"rollup","version":1,"day":"2026-08-07"}` + "\n" +
		`{"q":"car","searches":1}` + "\n" +
		`{"q":"bar","searches":1}` + "\n"
	if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", bad, err)
	}

	out := filepath.Join(dir, "popularity.jsonl")
	previous := []byte("previous build\n")
	if err := os.WriteFile(out, previous, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", out, err)
	}

	if _, err := Build(t.Context(), out, Options{Rollups: []string{good, bad}}); err == nil {
		t.Fatal("Build over an out-of-order rollup error = nil, want an error")
	}

	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v, want none", out, err)
	}
	if !bytes.Equal(got, previous) {
		t.Errorf("corpus after a failed Build = %q, want the previous %q", got, previous)
	}
	if _, err := os.Stat(out + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%q) error = %v, want the temp file removed", out+".tmp", err)
	}
}

func TestBuildCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rollups := []string{writeRollup(t, dir, date(7), rollup.Row{Query: "car", Searches: 1})}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	out := filepath.Join(dir, "popularity.jsonl")
	if _, err := Build(ctx, out, Options{Rollups: rollups}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Build with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%q) error = %v, want no corpus written", out, err)
	}
}

func TestBuildOutputIsServable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	rollups := []string{writeRollup(t, dir, date(7),
		rollup.Row{Query: "car", Searches: 5},
		rollup.Row{Query: "cat", Searches: 9},
	)}
	out := filepath.Join(dir, "popularity.jsonl")
	if _, err := Build(t.Context(), out, Options{Rollups: rollups}); err != nil {
		t.Fatalf("Build error = %v, want none", err)
	}

	// The reader the server indexes with must accept the output as is.
	var got []popularity.Entry
	for e, err := range popularity.All(out) {
		if err != nil {
			t.Fatalf("popularity.All(%q) error = %v, want none", out, err)
		}
		got = append(got, e)
	}
	want := []popularity.Entry{{Query: "car", Score: 5}, {Query: "cat", Score: 9}}
	if !slices.Equal(got, want) {
		t.Errorf("popularity.All(%q) = %+v, want %+v", out, got, want)
	}
}
