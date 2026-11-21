package rollup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

const headerLine = `{"format":"rollup","version":1,"day":"2026-08-07"}`

var day0807 = time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)

// writeLines puts lines in a file in the test's temp directory and
// returns its path.
func writeLines(t *testing.T, lines ...string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "rollup.jsonl")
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

// drain collects what Rows yields before its first error, and that
// error.
func drain(path string) ([]Row, error) {
	var got []Row
	for row, err := range Rows(path) {
		if err != nil {
			return got, err
		}
		got = append(got, row)
	}
	return got, nil
}

func TestRows(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		want    []Row
		wantErr error // nil means no error; errAny means any error
	}{
		"header then sorted rows": {
			lines: []string{headerLine, `{"q":"car","searches":3}`, `{"q":"car rental","searches":2,"clicks":1}`},
			want:  []Row{{Query: "car", Searches: 3}, {Query: "car rental", Searches: 2, Clicks: 1}},
		},
		"blank lines are skipped": {
			lines: []string{"", headerLine, "", `{"q":"car","searches":3}`, "  "},
			want:  []Row{{Query: "car", Searches: 3}},
		},
		"header alone holds no rows": {
			lines: []string{headerLine},
			want:  nil,
		},
		"empty file has no header": {
			lines:   nil,
			wantErr: errNoHeader,
		},
		"rows without a header": {
			lines:   []string{`{"q":"car","searches":3}`},
			wantErr: errNoHeader,
		},
		"popularity header is not a rollup header": {
			lines:   []string{`{"format":"popularity","version":1,"day":"2026-08-07"}`},
			wantErr: errNoHeader,
		},
		"unknown version": {
			lines:   []string{`{"format":"rollup","version":2,"day":"2026-08-07"}`},
			wantErr: errVersion,
		},
		"malformed day": {
			lines:   []string{`{"format":"rollup","version":1,"day":"07/08/2026"}`},
			wantErr: errAny,
		},
		"rows out of order stop at the bad row": {
			lines:   []string{headerLine, `{"q":"cat","searches":1}`, `{"q":"car","searches":1}`},
			want:    []Row{{Query: "cat", Searches: 1}},
			wantErr: errOutOfOrder,
		},
		"duplicate query": {
			lines:   []string{headerLine, `{"q":"car","searches":1}`, `{"q":"car","searches":1}`},
			want:    []Row{{Query: "car", Searches: 1}},
			wantErr: errOutOfOrder,
		},
		"query not normalized": {
			lines:   []string{headerLine, `{"q":"Car","searches":1}`},
			wantErr: errNotNormalized,
		},
		"query with surrounding space": {
			lines:   []string{headerLine, `{"q":" car","searches":1}`},
			wantErr: errNotNormalized,
		},
		"row without a query": {
			lines:   []string{headerLine, `{"searches":1}`},
			wantErr: errNoQuery,
		},
		"negative searches": {
			lines:   []string{headerLine, `{"q":"car","searches":-1}`},
			wantErr: errNegative,
		},
		"negative clicks": {
			lines:   []string{headerLine, `{"q":"car","searches":1,"clicks":-1}`},
			wantErr: errNegative,
		},
		"malformed row": {
			lines:   []string{headerLine, `{"q":`},
			wantErr: errAny,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeLines(t, tc.lines...)
			got, err := drain(path)
			checkErr(t, "Rows", err, tc.wantErr)
			if !slices.Equal(got, tc.want) {
				t.Errorf("Rows(%q) yielded %+v, want %+v", path, got, tc.want)
			}
		})
	}
}

// errAny stands for "some error" where the exact cause belongs to
// another package, such as a JSON or time parse failure.
var errAny = errors.New("any error")

// checkErr fails the test unless err matches want: nil for none, errAny
// for any, otherwise errors.Is.
func checkErr(t *testing.T, call string, err, want error) {
	t.Helper()

	anyErr := errors.Is(want, errAny)
	switch {
	case want == nil && err != nil:
		t.Fatalf("%s error = %v, want none", call, err)
	case anyErr && err == nil:
		t.Fatalf("%s error = nil, want an error", call)
	case want != nil && !anyErr && !errors.Is(err, want):
		t.Fatalf("%s error = %v, want %v", call, err, want)
	}
}

func TestRowsStopsWhenConsumerStops(t *testing.T) {
	t.Parallel()

	path := writeLines(t, headerLine, `{"q":"a","searches":1}`, `{"q":"b","searches":1}`, `{"q":"c","searches":1}`)
	n := 0
	for _, err := range Rows(path) {
		if err != nil {
			t.Fatalf("Rows(%q) error = %v, want none", path, err)
		}
		n++
		if n == 2 {
			break
		}
	}
	if n != 2 {
		t.Errorf("Rows(%q) yielded %d rows before the break, want 2", path, n)
	}
}

func TestRowsMissingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "missing.jsonl")
	_, err := drain(path)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Rows(%q) error = %v, want %v", path, err, os.ErrNotExist)
	}
}

func TestReadHeader(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		want    Header
		wantErr error
	}{
		"header first":         {lines: []string{headerLine, `{"q":"car","searches":1}`}, want: Header{Day: day0807}},
		"after blank lines":    {lines: []string{"", headerLine}, want: Header{Day: day0807}},
		"empty file":           {lines: nil, wantErr: errNoHeader},
		"opens with a row":     {lines: []string{`{"q":"car","searches":1}`}, wantErr: errNoHeader},
		"unsupported version":  {lines: []string{`{"format":"rollup","version":9,"day":"2026-08-07"}`}, wantErr: errVersion},
		"malformed header day": {lines: []string{`{"format":"rollup","version":1,"day":""}`}, wantErr: errAny},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			path := writeLines(t, tc.lines...)
			got, err := ReadHeader(path)
			checkErr(t, "ReadHeader", err, tc.wantErr)
			if !got.Day.Equal(tc.want.Day) {
				t.Errorf("ReadHeader(%q).Day = %v, want %v", path, got.Day, tc.want.Day)
			}
		})
	}
}

func TestWriteRoundTrip(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "2026-08-07.jsonl")
	rows := []Row{
		{Query: "car", Searches: 3},
		{Query: "car rental", Searches: 2, Clicks: 1},
		{Query: "cardigan", Clicks: 4},
	}

	n, err := Write(t.Context(), path, day0807, slices.Values(rows))
	if err != nil {
		t.Fatalf("Write(%q) error = %v, want none", path, err)
	}
	if n != len(rows) {
		t.Errorf("Write(%q) = %d rows, want %d", path, n, len(rows))
	}

	h, err := ReadHeader(path)
	if err != nil {
		t.Fatalf("ReadHeader(%q) error = %v, want none", path, err)
	}
	if !h.Day.Equal(day0807) {
		t.Errorf("ReadHeader(%q).Day = %v, want %v", path, h.Day, day0807)
	}
	got, err := drain(path)
	if err != nil {
		t.Fatalf("Rows(%q) error = %v, want none", path, err)
	}
	if !slices.Equal(got, rows) {
		t.Errorf("Rows(%q) = %+v, want %+v", path, got, rows)
	}
}

func TestWriteRecordsDayInItsOwnLocation(t *testing.T) {
	t.Parallel()

	// Late evening of the 7th west of UTC is already the 8th in UTC;
	// the date the caller means is the 7th.
	day := time.Date(2026, 8, 7, 23, 0, 0, 0, time.FixedZone("UTC-7", -7*60*60))
	path := filepath.Join(t.TempDir(), "r.jsonl")
	if _, err := Write(t.Context(), path, day, slices.Values([]Row(nil))); err != nil {
		t.Fatalf("Write(%q) error = %v, want none", path, err)
	}
	h, err := ReadHeader(path)
	if err != nil {
		t.Fatalf("ReadHeader(%q) error = %v, want none", path, err)
	}
	if !h.Day.Equal(day0807) {
		t.Errorf("ReadHeader(%q).Day = %v, want %v", path, h.Day, day0807)
	}
}

func TestWriteRejectsInvalidRows(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		rows    []Row
		wantErr error
	}{
		"out of order":   {rows: []Row{{Query: "cat", Searches: 1}, {Query: "car", Searches: 1}}, wantErr: errOutOfOrder},
		"duplicate":      {rows: []Row{{Query: "car", Searches: 1}, {Query: "car", Searches: 2}}, wantErr: errOutOfOrder},
		"not normalized": {rows: []Row{{Query: "Car", Searches: 1}}, wantErr: errNotNormalized},
		"empty query":    {rows: []Row{{Searches: 1}}, wantErr: errNoQuery},
		"negative count": {rows: []Row{{Query: "car", Searches: -1}}, wantErr: errNegative},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A rollup already at path must survive the failed write.
			path := writeLines(t, headerLine, `{"q":"kept","searches":1}`)
			_, err := Write(t.Context(), path, day0807, slices.Values(tc.rows))
			checkErr(t, "Write", err, tc.wantErr)

			got, err := drain(path)
			if err != nil {
				t.Fatalf("Rows(%q) after a failed Write error = %v, want none", path, err)
			}
			if want := []Row{{Query: "kept", Searches: 1}}; !slices.Equal(got, want) {
				t.Errorf("Rows(%q) after a failed Write = %+v, want the original %+v", path, got, want)
			}
			dir := filepath.Dir(path)
			if names := entries(t, dir); !slices.Equal(names, []string{filepath.Base(path)}) {
				t.Errorf("failed Write left %q in %s, want only the original rollup", names, dir)
			}
		})
	}
}

func TestWriteConcurrent(t *testing.T) {
	t.Parallel()

	// Writes of the same rollup that overlap, as a scheduled run and a
	// rerun would, must each leave a whole rollup: whichever renames last
	// is what is there, never a mix of the two.
	const writers, rows = 4, 20_000
	sets := make([][]Row, writers)
	for w := range sets {
		for i := range rows {
			sets[w] = append(sets[w], Row{Query: fmt.Sprintf("q%06d", i), Searches: int64(w + 1)})
		}
	}

	path := filepath.Join(t.TempDir(), "2026-08-07.jsonl")
	start := make(chan struct{})
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			<-start
			_, errs[w] = Write(t.Context(), path, day0807, slices.Values(sets[w]))
		})
	}
	close(start)
	wg.Wait()

	for w, err := range errs {
		if err != nil {
			t.Errorf("concurrent Write %d of %q error = %v, want none", w, path, err)
		}
	}
	got, err := drain(path)
	if err != nil {
		t.Fatalf("Rows(%q) after concurrent writes error = %v, want none", path, err)
	}
	if !slices.ContainsFunc(sets, func(set []Row) bool { return slices.Equal(got, set) }) {
		t.Errorf("Rows(%q) after concurrent writes is %d rows matching none of the %d written", path, len(got), writers)
	}
	if names := entries(t, filepath.Dir(path)); !slices.Equal(names, []string{filepath.Base(path)}) {
		t.Errorf("concurrent Writes left %q, want only the rollup", names)
	}
}

func TestWriteSourceFailure(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("run unreadable")
	rows := func(yield func(Row, error) bool) {
		if yield(Row{Query: "car", Searches: 1}, nil) {
			yield(Row{}, wantErr)
		}
	}

	// A rollup already at path must survive a source that breaks
	// partway: renaming the rows read so far over it would lose a day.
	path := writeLines(t, headerLine, `{"q":"kept","searches":1}`)
	if _, err := write(t.Context(), path, day0807, rows); !errors.Is(err, wantErr) {
		t.Fatalf("write with a failing source error = %v, want %v", err, wantErr)
	}
	got, err := drain(path)
	if err != nil {
		t.Fatalf("Rows(%q) after a failed write error = %v, want none", path, err)
	}
	if want := []Row{{Query: "kept", Searches: 1}}; !slices.Equal(got, want) {
		t.Errorf("Rows(%q) after a failed write = %+v, want the original %+v", path, got, want)
	}
}

func TestWriteCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	path := filepath.Join(t.TempDir(), "r.jsonl")
	_, err := Write(ctx, path, day0807, slices.Values([]Row{{Query: "car", Searches: 1}}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Write with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%q) error = %v, want no rollup written", path, err)
	}
}

// FuzzRows checks that no input makes the reader panic, and that
// whatever it does yield holds the invariants the build relies on.
func FuzzRows(f *testing.F) {
	f.Add([]byte(headerLine + "\n" + `{"q":"car","searches":3}` + "\n" + `{"q":"cat","searches":1,"clicks":2}` + "\n"))
	f.Add([]byte(headerLine + "\n" + `{"q":"cat","searches":1}` + "\n" + `{"q":"car","searches":1}` + "\n"))
	f.Add([]byte(`{"q":"car","searches":3}`))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "fuzz.jsonl")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
		}

		var v validator
		for row, err := range Rows(path) {
			if err != nil {
				return
			}
			if err := v.check(row); err != nil {
				t.Fatalf("Rows yielded %+v, which breaks the format: %v", row, err)
			}
		}
	})
}
