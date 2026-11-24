package rollup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"instant-suggest/internal/event"
)

var day1116 = time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)

// eventLine is one event as a capture file holds it.
func eventLine(ts, typ, q string) string {
	return fmt.Sprintf(`{"ts":%q,"type":%q,"q":%q}`, ts, typ, q)
}

// writeEvents puts lines in a file named name inside dir and returns
// its path.
func writeEvents(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
	}
	return path
}

// entries returns the names in dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()

	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v, want none", dir, err)
	}
	names := make([]string, len(des))
	for i, de := range des {
		names[i] = de.Name()
	}
	return names
}

func TestFromEvents(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	a := writeEvents(t, in, "a.jsonl",
		eventLine("2026-11-16T15:02:11Z", "search", "Car Rental"),
		eventLine("2026-11-16T15:02:14Z", "click", "car rental"),
		// Normalizes to the same query, so it counts toward the same row.
		eventLine("2026-11-16T15:03:00Z", "search", "  car rental "),
		eventLine("2026-11-16T16:00:00Z", "search", "car rental"),
		`{"ts":`,
		eventLine("2026-11-16T23:59:59.999Z", "search", "cardigan"),
	)
	b := writeEvents(t, in, "b.jsonl",
		// The day is UTC: this is the 15th.
		eventLine("2026-11-16T00:30:00+01:00", "search", "cardigan"),
		eventLine("2026-11-17T00:00:00Z", "search", "cardigan"),
		eventLine("2026-11-16T00:00:00Z", "click", "cat"),
		eventLine("2026-11-16T09:00:00Z", "impression", "cat"),
		`{"ts":"x"}`,
	)

	out := filepath.Join(t.TempDir(), "rollups")
	stats, err := FromEvents(t.Context(), []string{a, b}, out, EventOptions{Day: day1116})
	if err != nil {
		t.Fatalf("FromEvents error = %v, want none", err)
	}

	wantPath := filepath.Join(out, "2026-11-16.jsonl")
	want := EventStats{
		Path:     wantPath,
		Day:      day1116,
		Files:    2,
		Events:   6,
		OtherDay: 2,
		Invalid:  map[event.Reason]int64{event.ReasonSyntax: 1, event.ReasonType: 1, event.ReasonTime: 1},
		FirstInvalid: map[event.Reason]string{
			event.ReasonSyntax: a + ":5",
			event.ReasonType:   b + ":4",
			event.ReasonTime:   b + ":5",
		},
		Rows: 3,
	}
	if stats.Path != want.Path || !stats.Day.Equal(want.Day) || stats.Files != want.Files ||
		stats.Events != want.Events || stats.OtherDay != want.OtherDay || stats.Rows != want.Rows ||
		!maps.Equal(stats.Invalid, want.Invalid) || !maps.Equal(stats.FirstInvalid, want.FirstInvalid) {
		t.Errorf("FromEvents stats = %+v, want %+v", stats, want)
	}

	h, err := ReadHeader(wantPath)
	if err != nil {
		t.Fatalf("ReadHeader(%q) error = %v, want none", wantPath, err)
	}
	if !h.Day.Equal(day1116) {
		t.Errorf("ReadHeader(%q).Day = %v, want %v", wantPath, h.Day, day1116)
	}
	got, err := drain(wantPath)
	if err != nil {
		t.Fatalf("Rows(%q) error = %v, want none", wantPath, err)
	}
	wantRows := []Row{
		{Query: "car rental", Searches: 3, Clicks: 1},
		{Query: "cardigan", Searches: 1},
		{Query: "cat", Clicks: 1},
	}
	if !slices.Equal(got, wantRows) {
		t.Errorf("Rows(%q) = %+v, want %+v", wantPath, got, wantRows)
	}

	if names := entries(t, out); !slices.Equal(names, []string{"2026-11-16.jsonl"}) {
		t.Errorf("FromEvents left %q in %s, want only the rollup", names, out)
	}
}

// randomEvents writes n events spread over a few files, with queries
// drawn from a small pool so that they repeat, and returns
// the files and the rows a rollup of day1116 should hold.
func randomEvents(t *testing.T, n int) ([]string, []Row) {
	t.Helper()

	// math/rand is fine here: the events only need to vary, and a fixed
	// seed keeps the test deterministic.
	rng := rand.New(rand.NewPCG(1, 2))
	dir := t.TempDir()

	want := make(map[string]*Row)

	var files []string
	for f := range 3 {
		var b strings.Builder
		for range n / 3 {
			q := fmt.Sprintf("q%03d", rng.IntN(500))
			if rng.IntN(4) == 0 {
				q = strings.ToUpper(q)
			}
			typ := "search"
			if rng.IntN(3) == 0 {
				typ = "click"
			}
			// One in ten events is on the next day and must not count.
			ts := day1116.Add(time.Duration(rng.Int64N(int64(26 * time.Hour))))
			b.WriteString(eventLine(ts.Format(time.RFC3339Nano), typ, q) + "\n")
			if !ts.Before(day1116.AddDate(0, 0, 1)) {
				continue
			}

			norm := strings.ToLower(q)
			row := want[norm]
			if row == nil {
				row = &Row{Query: norm}
				want[norm] = row
			}
			if typ == "click" {
				row.Clicks++
			} else {
				row.Searches++
			}
		}
		files = append(files, writeEvents(t, dir, fmt.Sprintf("%d.jsonl", f), strings.TrimSuffix(b.String(), "\n")))
	}

	rows := make([]Row, 0, len(want))
	for _, q := range slices.Sorted(maps.Keys(want)) {
		rows = append(rows, *want[q])
	}
	return files, rows
}

func TestFromEventsSameForAnyPartitioning(t *testing.T) {
	t.Parallel()

	files, want := randomEvents(t, 30_000)

	var first []byte
	for _, opts := range []EventOptions{
		{Day: day1116, Partitions: 1, Workers: 1},
		{Day: day1116, Partitions: 3, Workers: 2},
		{Day: day1116, Partitions: 64, Workers: 1},
		{Day: day1116, Partitions: 64, Workers: 8},
		{Day: day1116, Partitions: maxPartitions},
	} {
		out := t.TempDir()
		if _, err := FromEvents(t.Context(), files, out, opts); err != nil {
			t.Fatalf("FromEvents(%+v) error = %v, want none", opts, err)
		}
		path := filepath.Join(out, "2026-11-16.jsonl")
		got, err := drain(path)
		if err != nil {
			t.Fatalf("Rows(%q) error = %v, want none", path, err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("FromEvents(%+v) wrote %d rows that differ from the %d expected", opts, len(got), len(want))
		}

		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v, want none", path, err)
		}
		if first == nil {
			first = body
		} else if !bytes.Equal(body, first) {
			t.Errorf("FromEvents(%+v) wrote a rollup that is not byte-identical to the first", opts)
		}
	}
}

func TestFromEventsErrors(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	good := writeEvents(t, in, "good.jsonl", eventLine("2026-11-16T15:02:11Z", "search", "car"))

	tests := map[string]struct {
		files   []string
		opts    EventOptions
		wantErr error // errAny means any error
	}{
		"no day":              {files: []string{good}, opts: EventOptions{}, wantErr: errAny},
		"negative partitions": {files: []string{good}, opts: EventOptions{Day: day1116, Partitions: -1}, wantErr: errAny},
		"too many partitions": {files: []string{good}, opts: EventOptions{Day: day1116, Partitions: maxPartitions + 1}, wantErr: errAny},
		"negative workers":    {files: []string{good}, opts: EventOptions{Day: day1116, Workers: -1}, wantErr: errAny},
		"missing file":        {files: []string{good, filepath.Join(in, "missing.jsonl")}, opts: EventOptions{Day: day1116}, wantErr: os.ErrNotExist},
		"missing spill dir": {
			files:   []string{good},
			opts:    EventOptions{Day: day1116, SpillDir: filepath.Join(in, "missing")},
			wantErr: os.ErrNotExist,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// A rollup already there must survive the failure.
			out := t.TempDir()
			existing := writeLines(t, `{"format":"rollup","version":1,"day":"2026-11-16"}`, `{"q":"kept","searches":1}`)
			path := filepath.Join(out, "2026-11-16.jsonl")
			if err := os.Rename(existing, path); err != nil {
				t.Fatalf("Rename(%q, %q) error = %v, want none", existing, path, err)
			}

			_, err := FromEvents(t.Context(), tc.files, out, tc.opts)
			checkErr(t, "FromEvents", err, tc.wantErr)

			got, err := drain(path)
			if err != nil {
				t.Fatalf("Rows(%q) after a failed FromEvents error = %v, want none", path, err)
			}
			if want := []Row{{Query: "kept", Searches: 1}}; !slices.Equal(got, want) {
				t.Errorf("Rows(%q) after a failed FromEvents = %+v, want the original %+v", path, got, want)
			}
			if names := entries(t, out); !slices.Equal(names, []string{"2026-11-16.jsonl"}) {
				t.Errorf("failed FromEvents left %q in %s, want only the original rollup", names, out)
			}
		})
	}
}

func TestFromEventsSpillDir(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	file := writeEvents(t, in, "e.jsonl", eventLine("2026-11-16T15:02:11Z", "search", "car"))
	spillDir := t.TempDir()
	out := t.TempDir()

	if _, err := FromEvents(t.Context(), []string{file}, out, EventOptions{Day: day1116, SpillDir: spillDir}); err != nil {
		t.Fatalf("FromEvents error = %v, want none", err)
	}
	if names := entries(t, spillDir); len(names) != 0 {
		t.Errorf("FromEvents left %q in the spill directory, want it empty", names)
	}
}

func TestFromEventsCancelled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	file := writeEvents(t, t.TempDir(), "e.jsonl", eventLine("2026-11-16T15:02:11Z", "search", "car"))
	out := t.TempDir()
	_, err := FromEvents(ctx, []string{file}, out, EventOptions{Day: day1116})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("FromEvents with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if names := entries(t, out); len(names) != 0 {
		t.Errorf("cancelled FromEvents left %q in %s, want nothing", names, out)
	}
}

func TestFromEventsReadsEachFileOnce(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	hour := filepath.Join(in, "23")
	if err := os.Mkdir(hour, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", hour, err)
	}
	lines := []string{
		eventLine("2026-11-16T23:01:00Z", "search", "car"),
		eventLine("2026-11-16T23:01:02Z", "click", "car"),
	}
	file := writeEvents(t, hour, "w1.jsonl", lines...)
	// Same bytes and size, but another file: its events are real and
	// count.
	writeEvents(t, hour, "w2.jsonl", lines...)
	link := filepath.Join(in, "link.jsonl")
	if err := os.Link(file, link); err != nil {
		t.Fatalf("Link(%q, %q) error = %v, want none", file, link, err)
	}

	// The day's directory and one of its hours overlap, as two -events
	// arguments would, and the file is also named by another spelling
	// and through a hard link.
	var files []string
	for _, path := range []string{in, hour} {
		found, err := event.Files(path)
		if err != nil {
			t.Fatalf("event.Files(%q) error = %v, want none", path, err)
		}
		files = append(files, found...)
	}
	files = append(files, filepath.Join(hour, ".", "w1.jsonl"), link, file)

	out := t.TempDir()
	stats, err := FromEvents(t.Context(), files, out, EventOptions{Day: day1116})
	if err != nil {
		t.Fatalf("FromEvents(%q) error = %v, want none", files, err)
	}
	if stats.Files != 2 || stats.Events != 4 {
		t.Errorf("FromEvents(%q) read %d files, %d events, want 2 files, 4 events", files, stats.Files, stats.Events)
	}
	got, err := drain(stats.Path)
	if err != nil {
		t.Fatalf("Rows(%q) error = %v, want none", stats.Path, err)
	}
	if want := []Row{{Query: "car", Searches: 2, Clicks: 2}}; !slices.Equal(got, want) {
		t.Errorf("Rows(%q) = %+v, want %+v", stats.Path, got, want)
	}
}

// TestFromEventsNoEvents checks that a day without a valid event, for
// want of files or of events on it, replaces the day's rollup with one
// of no rows rather than failing.
func TestFromEventsNoEvents(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	otherDay := writeEvents(t, in, "other.jsonl",
		eventLine("2026-11-15T15:02:11Z", "search", "car"),
		`not an event`,
	)

	tests := map[string]struct {
		files        []string
		wantFiles    int
		wantOtherDay int64
	}{
		"no files":             {files: nil},
		"no events on the day": {files: []string{otherDay}, wantFiles: 1, wantOtherDay: 1},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := t.TempDir()
			existing := writeLines(t, `{"format":"rollup","version":1,"day":"2026-11-16"}`, `{"q":"kept","searches":1}`)
			path := filepath.Join(out, "2026-11-16.jsonl")
			if err := os.Rename(existing, path); err != nil {
				t.Fatalf("Rename(%q, %q) error = %v, want none", existing, path, err)
			}

			stats, err := FromEvents(t.Context(), tc.files, out, EventOptions{Day: day1116})
			if err != nil {
				t.Fatalf("FromEvents(%q) error = %v, want none", tc.files, err)
			}
			if stats.Path != path || stats.Events != 0 || stats.Rows != 0 || stats.Files != tc.wantFiles || stats.OtherDay != tc.wantOtherDay {
				t.Errorf("FromEvents(%q) stats = %+v, want path %s, %d files, 0 events, 0 rows, %d on other days",
					tc.files, stats, path, tc.wantFiles, tc.wantOtherDay)
			}
			got, err := drain(path)
			if err != nil {
				t.Fatalf("Rows(%q) error = %v, want none", path, err)
			}
			if len(got) != 0 {
				t.Errorf("Rows(%q) = %+v, want none", path, got)
			}
		})
	}
}

func TestFromEventsCleanupFailure(t *testing.T) {
	t.Parallel()

	in := t.TempDir()
	good := writeEvents(t, in, "good.jsonl", eventLine("2026-11-16T15:02:11Z", "search", "car"))
	// A directory passes the up-front Stat but fails the read, after
	// the spill directory exists.
	unreadable := filepath.Join(in, "dir.jsonl")
	if err := os.Mkdir(unreadable, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", unreadable, err)
	}

	tests := map[string]struct {
		files    []string
		wantErr  error
		wantRows []Row
	}{
		"rollup written": {files: []string{good}, wantRows: []Row{{Query: "car", Searches: 1}}},
		"rollup failed":  {files: []string{unreadable}, wantErr: errAny, wantRows: []Row{{Query: "kept", Searches: 1}}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			out := t.TempDir()
			existing := writeLines(t, `{"format":"rollup","version":1,"day":"2026-11-16"}`, `{"q":"kept","searches":1}`)
			path := filepath.Join(out, "2026-11-16.jsonl")
			if err := os.Rename(existing, path); err != nil {
				t.Fatalf("Rename(%q, %q) error = %v, want none", existing, path, err)
			}

			// The spill directory really is removed, so the test leaves
			// nothing behind, but the removal is reported as failed.
			errRemove := errors.New("remove failed")
			removeAll := func(dir string) error {
				if err := os.RemoveAll(dir); err != nil {
					t.Errorf("RemoveAll(%q) error = %v, want none", dir, err)
				}
				return errRemove
			}

			stats, err := fromEvents(t.Context(), tc.files, out, EventOptions{Day: day1116}, removeAll)
			checkErr(t, "fromEvents", err, tc.wantErr)
			if !errors.Is(stats.CleanupErr, errRemove) {
				t.Errorf("fromEvents with a failing cleanup: CleanupErr = %v, want %v", stats.CleanupErr, errRemove)
			}
			got, err := drain(path)
			if err != nil {
				t.Fatalf("Rows(%q) error = %v, want none", path, err)
			}
			if !slices.Equal(got, tc.wantRows) {
				t.Errorf("Rows(%q) = %+v, want %+v", path, got, tc.wantRows)
			}
		})
	}
}

func TestFromEventsWorkers(t *testing.T) {
	t.Parallel()

	file := writeEvents(t, t.TempDir(), "e.jsonl", eventLine("2026-11-16T15:02:11Z", "search", "car"))

	tests := map[string]struct {
		opts EventOptions
		want int
	}{
		"default":                 {opts: EventOptions{Partitions: 4}, want: min(runtime.GOMAXPROCS(0), 4)},
		"fewer than partitions":   {opts: EventOptions{Partitions: 4, Workers: 2}, want: 2},
		"more than partitions":    {opts: EventOptions{Partitions: 4, Workers: 1 << 30}, want: 4},
		"default partition count": {opts: EventOptions{Workers: 1 << 30}, want: DefaultPartitions},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tc.opts.Day = day1116
			stats, err := FromEvents(t.Context(), []string{file}, t.TempDir(), tc.opts)
			if err != nil {
				t.Fatalf("FromEvents(%+v) error = %v, want none", tc.opts, err)
			}
			if stats.Workers != tc.want {
				t.Errorf("FromEvents(%+v) used %d workers, want %d", tc.opts, stats.Workers, tc.want)
			}
		})
	}
}

func TestAggregateAllReportsFailure(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	good := filepath.Join(dir, "good.spill")
	if err := os.WriteFile(good, appendSpill(nil, kindSearch, "car"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", good, err)
	}
	spills := []string{good, filepath.Join(dir, "missing.spill"), filepath.Join(dir, "missing2.spill")}

	_, err := aggregateAll(t.Context(), spills, 2)
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aggregateAll with a missing spill file error = %v, want %v", err, os.ErrNotExist)
	}
}

// writeRun puts rows in a run file in the test's temp directory, as
// writeRun would, and returns its path.
func writeRunFile(t *testing.T, data []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "p0000.spill.run")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
	}
	return path
}

func TestMergeRuns(t *testing.T) {
	t.Parallel()

	var a, b []byte
	for _, row := range []Row{{Query: "a", Searches: 1}, {Query: "c", Searches: 3, Clicks: 1}} {
		a = appendRun(a, row)
	}
	for _, row := range []Row{{Query: "b", Clicks: 2}, {Query: "d", Searches: math.MaxInt64}} {
		b = appendRun(b, row)
	}
	runs := []string{writeRunFile(t, a), writeRunFile(t, nil), writeRunFile(t, b)}

	var got []Row
	for row, err := range mergeRuns(runs) {
		if err != nil {
			t.Fatalf("mergeRuns(%q) error = %v, want none", runs, err)
		}
		got = append(got, row)
	}
	want := []Row{
		{Query: "a", Searches: 1},
		{Query: "b", Clicks: 2},
		{Query: "c", Searches: 3, Clicks: 1},
		{Query: "d", Searches: math.MaxInt64},
	}
	if !slices.Equal(got, want) {
		t.Errorf("mergeRuns(%q) = %+v, want %+v", runs, got, want)
	}
}

func TestMergeRunsReportsFailure(t *testing.T) {
	t.Parallel()

	good := writeRunFile(t, slices.Concat(appendRun(nil, Row{Query: "a", Searches: 1}), appendRun(nil, Row{Query: "c", Searches: 1})))
	whole := appendRun(appendRun(nil, Row{Query: "b", Searches: 1}), Row{Query: "d", Searches: 1})
	torn := writeRunFile(t, whole[:len(whole)-1])

	var got []Row
	var err error
	for row, rowErr := range mergeRuns([]string{good, torn}) {
		if rowErr != nil {
			err = rowErr
			break
		}
		got = append(got, row)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("mergeRuns over a torn run error = %v, want %v", err, io.ErrUnexpectedEOF)
	}
	// The torn record is read as the merge moves past "b", before "c"
	// would be yielded.
	if want := []Row{{Query: "a", Searches: 1}, {Query: "b", Searches: 1}}; !slices.Equal(got, want) {
		t.Errorf("mergeRuns yielded %+v before the failure, want %+v", got, want)
	}
}

func TestFromEventsRejectsUnsortedRun(t *testing.T) {
	t.Parallel()

	// mergeRuns trusts each run to be sorted; the rollup's validation is
	// the check, so a bad run fails the write rather than reaching disk.
	run := writeRunFile(t, slices.Concat(appendRun(nil, Row{Query: "c", Searches: 1}), appendRun(nil, Row{Query: "a", Searches: 1})))
	path := filepath.Join(t.TempDir(), "2026-11-16.jsonl")
	if _, err := write(t.Context(), path, day1116, mergeRuns([]string{run})); !errors.Is(err, errOutOfOrder) {
		t.Errorf("write over an unsorted run error = %v, want %v", err, errOutOfOrder)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat(%q) after a rejected write error = %v, want %v", path, err, os.ErrNotExist)
	}
}

func TestRunReaderCorrupt(t *testing.T) {
	t.Parallel()

	whole := appendRun(nil, Row{Query: "car", Searches: 300, Clicks: 2})
	tests := map[string]struct {
		data    []byte
		wantErr error
	}{
		"torn in the query":    {data: whole[:2], wantErr: io.ErrUnexpectedEOF},
		"torn before searches": {data: whole[:4], wantErr: io.ErrUnexpectedEOF},
		"torn in searches":     {data: whole[:5], wantErr: io.ErrUnexpectedEOF},
		"torn before clicks":   {data: whole[:6], wantErr: io.ErrUnexpectedEOF},
		"oversized field":      {data: []byte{0xff, 0xff, 0xff, 0x7f}, wantErr: errCorruptSpill},
		"count over int64": {
			data:    binary.AppendUvarint(append(binary.AppendUvarint(nil, 1), 'a'), math.MaxUint64),
			wantErr: errCorruptSpill,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := runReader{r: bufio.NewReader(bytes.NewReader(tc.data))}
			_, _, err := r.next()
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("next() on %x error = %v, want %v", tc.data, err, tc.wantErr)
			}
		})
	}
}

// FuzzRunRecord checks that a run record reads back as it was written,
// whatever its query and counts hold.
func FuzzRunRecord(f *testing.F) {
	f.Add("car rental", int64(41000), int64(9200))
	f.Add("", int64(0), int64(0))
	f.Add("\x00\xff", int64(math.MaxInt64), int64(1))

	f.Fuzz(func(t *testing.T, q string, searches, clicks int64) {
		if len(q) > maxSpillField || searches < 0 || clicks < 0 {
			return // never written: queries are bounded and counts count up from zero
		}
		want := Row{Query: q, Searches: searches, Clicks: clicks}
		data := appendRun(appendRun(nil, want), want)

		r := runReader{r: bufio.NewReader(bytes.NewReader(data))}
		for i := range 2 {
			got, ok, err := r.next()
			if err != nil || !ok {
				t.Fatalf("next() record %d = ok %t, error %v, want a record", i, ok, err)
			}
			if got != want {
				t.Fatalf("next() record %d = %+v, want %+v", i, got, want)
			}
		}
		if _, ok, err := r.next(); ok || err != nil {
			t.Fatalf("next() after the last record = ok %t, error %v, want a clean end", ok, err)
		}
	})
}

func TestEventOptionsValidate(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		opts    EventOptions
		wantErr bool
	}{
		"defaults":            {opts: EventOptions{Day: day1116}},
		"limits":              {opts: EventOptions{Day: day1116, Partitions: maxPartitions, Workers: 1 << 30}},
		"no day":              {opts: EventOptions{}, wantErr: true},
		"negative partitions": {opts: EventOptions{Day: day1116, Partitions: -1}, wantErr: true},
		"too many partitions": {opts: EventOptions{Day: day1116, Partitions: maxPartitions + 1}, wantErr: true},
		"negative workers":    {opts: EventOptions{Day: day1116, Workers: -1}, wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if err := tc.opts.Validate(); (err != nil) != tc.wantErr {
				t.Errorf("%+v.Validate() error = %v, want error %t", tc.opts, err, tc.wantErr)
			}
		})
	}
}

func TestSpillReaderCorrupt(t *testing.T) {
	t.Parallel()

	whole := appendSpill(nil, kindClick, "car")
	tests := map[string]struct {
		data    []byte
		wantErr error
	}{
		"torn before the query": {data: whole[:1], wantErr: io.ErrUnexpectedEOF},
		"torn in the query":     {data: whole[:3], wantErr: io.ErrUnexpectedEOF},
		"unknown kind":          {data: append([]byte{9}, whole[1:]...), wantErr: errCorruptSpill},
		"oversized field":       {data: append([]byte{byte(kindSearch)}, 0xff, 0xff, 0xff, 0x7f), wantErr: errCorruptSpill},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			r := spillReader{r: bufio.NewReader(bytes.NewReader(tc.data))}
			_, _, err := r.next()
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("next() on %x error = %v, want %v", tc.data, err, tc.wantErr)
			}
		})
	}
}

// FuzzSpillRecord checks that a record reads back as it was written,
// whatever its query holds.
func FuzzSpillRecord(f *testing.F) {
	f.Add(true, "car rental", "cardigan")
	f.Add(false, "", "")
	f.Add(true, "\x00\xff", strings.Repeat("s", 300))

	f.Fuzz(func(t *testing.T, click bool, first, second string) {
		if len(first) > maxSpillField || len(second) > maxSpillField {
			return // longer than any record spill writes, and refused as corrupt
		}
		k := kindSearch
		if click {
			k = kindClick
		}
		data := appendSpill(appendSpill(nil, k, first), kindSearch, second)

		r := spillReader{r: bufio.NewReader(bytes.NewReader(data))}
		for i, want := range []struct {
			k kind
			q string
		}{{k, first}, {kindSearch, second}} {
			gotK, ok, err := r.next()
			if err != nil || !ok {
				t.Fatalf("next() record %d = ok %t, error %v, want a record", i, ok, err)
			}
			if gotK != want.k || string(r.query) != want.q {
				t.Fatalf("next() record %d = (%d, %q), want (%d, %q)", i, gotK, r.query, want.k, want.q)
			}
		}
		if _, ok, err := r.next(); ok || err != nil {
			t.Fatalf("next() after the last record = ok %t, error %v, want a clean end", ok, err)
		}
	})
}
