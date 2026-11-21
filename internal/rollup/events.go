package rollup

import (
	"bufio"
	"container/heap"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"iter"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"

	"instant-suggest/internal/event"
	"instant-suggest/internal/suggest"
)

const (
	// DefaultPartitions is how many spill files FromEvents splits a day
	// into when EventOptions leaves it unset.
	DefaultPartitions = 64

	// maxPartitions bounds EventOptions.Partitions: every partition is
	// an open file during the spill and again during the merge.
	maxPartitions = 4096

	// spillBuffer is the write buffer of each spill file, and the read
	// buffer of the one being aggregated. Partitions × spillBuffer is
	// held throughout the spill.
	spillBuffer = 64 << 10

	// mergeBuffer is the read buffer of each run during the merge, which
	// has every run open at once: up to maxPartitions × mergeBuffer.
	mergeBuffer = 4 << 10

	// maxSpillField bounds a length read back from a spill file. Spill
	// files are this package's own, so a longer one means corruption,
	// not input to accept.
	maxSpillField = 64 << 10
)

// kind is an event's type as a spill record stores it.
type kind byte

const (
	kindSearch kind = iota + 1
	kindClick
)

var (
	errNoEvents     = errors.New("no valid events on the day")
	errCorruptSpill = errors.New("corrupt spill file")
)

// EventOptions configures FromEvents. Day is required; every other
// field has a usable zero value.
type EventOptions struct {
	// Day is the UTC day whose events are rolled up. Only its calendar
	// date, in its own location, is used. Events at other times are
	// counted and skipped, so a file holding events either side of
	// midnight can be passed to the rollup of both days.
	Day time.Time

	// Partitions is how many spill files the events are hashed into by
	// query. Memory is bounded by the largest partition's distinct
	// queries, times Workers, so a day too large for memory needs more
	// partitions. Zero means DefaultPartitions.
	Partitions int

	// Workers is how many partitions are aggregated at once. Zero means
	// GOMAXPROCS. Either way it is capped at Partitions, since a worker
	// takes a whole partition and any more would have nothing to do.
	Workers int

	// SpillDir is the directory, which must exist, that the spill files
	// are written under; they take about as much space as the events'
	// queries. Empty means the rollup's own directory.
	SpillDir string
}

// Validate reports what is wrong with o, if anything: no Day,
// Partitions negative or over the maximum, or Workers negative. It
// checks nothing on disk. FromEvents checks the same before reading
// anything; calling Validate first is how a caller tells options that
// can never work apart from a rollup that failed.
func (o EventOptions) Validate() error {
	var errs []error
	if o.Day.IsZero() {
		errs = append(errs, errors.New("no day to roll up"))
	}
	if o.Partitions < 0 || o.Partitions > maxPartitions {
		errs = append(errs, fmt.Errorf("partitions %d is not in [0, %d]", o.Partitions, maxPartitions))
	}
	if o.Workers < 0 {
		errs = append(errs, fmt.Errorf("workers %d is negative", o.Workers))
	}
	return errors.Join(errs...)
}

// EventStats reports what FromEvents read and wrote.
type EventStats struct {
	// Path is the rollup written.
	Path string
	// Day is the day rolled up, as midnight UTC.
	Day time.Time
	// Files is how many event files were read, each counted once
	// however many times it was named.
	Files int
	// Workers is how many partitions were aggregated at once.
	Workers int
	// Events is how many valid events on Day were counted.
	Events int64
	// OtherDay is how many valid events fell outside Day.
	OtherDay int64
	// Invalid counts the lines rejected, by reason.
	Invalid map[event.Reason]int64
	// FirstInvalid is where each reason was first seen, as path:line.
	FirstInvalid map[event.Reason]string
	// Rows is how many queries the rollup holds.
	Rows int
	// CleanupErr is why the spill directory could not be removed, or nil.
	// It is set whether or not the rollup was written and never changes
	// that outcome; what it names under the spill directory is scratch
	// and safe to delete.
	CleanupErr error
}

// addInvalid records one rejected line of the file at path.
func (s *EventStats) addInvalid(path string, e *event.InvalidError) {
	if s.Invalid == nil {
		s.Invalid = make(map[event.Reason]int64)
		s.FirstInvalid = make(map[event.Reason]string)
	}
	if s.Invalid[e.Reason] == 0 {
		s.FirstInvalid[e.Reason] = fmt.Sprintf("%s:%d", path, e.Line)
	}
	s.Invalid[e.Reason]++
}

// FromEvents rolls up the events in files that happened on opts.Day
// into the rollup for that day, written into dir as <day>.jsonl.
//
// A file named more than once in files, by the same path, another
// spelling of it or a link to it, is read once, so overlapping inputs
// such as a day's directory and one of its hours do not count the same
// events twice.
//
// A row counts a normalized query's searches and clicks. Lines that
// are not valid
// events are counted by reason in the returned stats and skipped; a
// failure to read a file is an error. A day with no valid events is an
// error too, since an empty rollup almost always means the wrong files
// or the wrong day.
//
// The input does not have to fit in memory. Events are first spilled,
// hash-partitioned by query, into opts.Partitions files; each partition
// is then aggregated on its own into a sorted run, up to opts.Workers
// at a time; and the runs, whose queries are disjoint, are merged into
// the rollup holding one row of each. The output is the same whatever
// the partitioning.
//
// The rollup is written as Write writes it, so one that fails or is
// cancelled leaves whatever was there before, and every error but
// ErrUnsynced means the rollup at stats.Path is unchanged. The
// spill files are removed on every return; a failure to remove them is
// stats.CleanupErr, not the error.
func FromEvents(ctx context.Context, files []string, dir string, opts EventOptions) (EventStats, error) {
	return fromEvents(ctx, files, dir, opts, os.RemoveAll)
}

// fromEvents is FromEvents with the spill directory removed by
// removeAll, which a test replaces to make the cleanup fail.
func fromEvents(ctx context.Context, files []string, dir string, opts EventOptions, removeAll func(string) error) (stats EventStats, err error) {
	if len(files) == 0 {
		return EventStats{}, errors.New("no event files to roll up")
	}
	if err := opts.Validate(); err != nil {
		return EventStats{}, err
	}
	if opts.Partitions == 0 {
		opts.Partitions = DefaultPartitions
	}
	if opts.Workers == 0 {
		opts.Workers = runtime.GOMAXPROCS(0)
	}
	opts.Workers = min(opts.Workers, opts.Partitions)

	files, err = distinct(files)
	if err != nil {
		return EventStats{}, err
	}

	y, m, d := opts.Day.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	stats = EventStats{
		Path:    filepath.Join(dir, day.Format(time.DateOnly)+".jsonl"),
		Day:     day,
		Files:   len(files),
		Workers: opts.Workers,
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return stats, err
	}
	spillRoot := opts.SpillDir
	if spillRoot == "" {
		spillRoot = dir
	}
	// The leading dot keeps the spill directory out of a listing of the
	// rollups beside it.
	tmp, err := os.MkdirTemp(spillRoot, ".spill-"+day.Format(time.DateOnly)+"-")
	if err != nil {
		return stats, err
	}
	// The spill files are scratch. By the time they are removed the
	// rollup has been renamed into place or left alone, so a failure here
	// must not be reported as the rollup's.
	defer func() { stats.CleanupErr = removeAll(tmp) }()

	spills, err := spill(ctx, files, tmp, day, opts.Partitions, &stats)
	if err != nil {
		return stats, fmt.Errorf("spill events: %w", err)
	}
	if stats.Events == 0 {
		return stats, fmt.Errorf("%w %s (%d files, %d on other days)", errNoEvents, day.Format(time.DateOnly), stats.Files, stats.OtherDay)
	}

	runs, err := aggregateAll(ctx, spills, opts.Workers)
	if err != nil {
		return stats, fmt.Errorf("aggregate events: %w", err)
	}

	stats.Rows, err = write(ctx, stats.Path, day, mergeRuns(runs))
	return stats, err
}

// distinct returns files without those that name a file already in it,
// keeping the first name of each, in order. Two names are the same file
// if os.SameFile says so, which also catches another spelling of the
// path and a link to it.
func distinct(files []string) ([]string, error) {
	// Only files of equal size can be the same, so bucketing by size
	// keeps the comparisons near linear however many files a day has.
	seen := make(map[int64][]os.FileInfo, len(files))
	out := make([]string, 0, len(files))
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		bucket := seen[info.Size()]
		if slices.ContainsFunc(bucket, func(fi os.FileInfo) bool { return os.SameFile(fi, info) }) {
			continue
		}
		seen[info.Size()] = append(bucket, info)
		out = append(out, path)
	}
	return out, nil
}

// spill appends every valid event in files that happened on the day
// starting at day to the spill file of its query's partition, under
// dir, and returns the spill files' paths, one per partition.
func spill(ctx context.Context, files []string, dir string, day time.Time, partitions int, stats *EventStats) (paths []string, err error) {
	paths = make([]string, partitions)
	writers := make([]*bufio.Writer, partitions)
	opened := make([]*os.File, 0, partitions)
	// A dropped Close on a writer is a lost write, so its error is
	// reported unless something earlier already failed.
	defer func() {
		for _, f := range opened {
			if closeErr := f.Close(); closeErr != nil && err == nil {
				err = closeErr
			}
		}
	}()
	for p := range partitions {
		paths[p] = filepath.Join(dir, fmt.Sprintf("p%04d.spill", p))
		f, err := os.Create(paths[p])
		if err != nil {
			return nil, err
		}
		opened = append(opened, f)
		writers[p] = bufio.NewWriterSize(f, spillBuffer)
	}

	// Which partition a query lands in only has to agree within this
	// call: every partition is sorted before the merge, so the output
	// does not depend on the seed.
	seed := maphash.MakeSeed()
	end := day.AddDate(0, 0, 1)
	var rec []byte
	for _, path := range files {
		err := eachEvent(ctx, path, stats, func(ev event.Event) error {
			if ev.Time.Before(day) || !ev.Time.Before(end) {
				stats.OtherDay++
				return nil
			}
			q := suggest.Normalize(ev.Query)
			w := writers[maphash.String(seed, q)%uint64(partitions)]
			rec = appendSpill(rec[:0], kindOf(ev.Type), q)
			if _, err := w.Write(rec); err != nil {
				return err
			}
			stats.Events++
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	for _, w := range writers {
		if err := w.Flush(); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// eachEvent calls fn with every valid event in the file at path,
// recording the lines that are not one in stats.
func eachEvent(ctx context.Context, path string, stats *EventStats, fn func(event.Event) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	d := event.NewDecoder(f)
	for n := 0; ; n++ {
		if n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		ev, err := d.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if invalid, ok := errors.AsType[*event.InvalidError](err); ok {
			stats.addInvalid(path, invalid)
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := fn(ev); err != nil {
			return err
		}
	}
}

// kindOf is t as a spill record stores it.
func kindOf(t event.Type) kind {
	if t == event.Click {
		return kindClick
	}
	return kindSearch
}

// appendSpill appends one spill record to b: the kind, then the query
// prefixed with its length as a uvarint.
func appendSpill(b []byte, k kind, query string) []byte {
	b = append(b, byte(k))
	b = binary.AppendUvarint(b, uint64(len(query)))
	return append(b, query...)
}

// spillReader reads back the records appendSpill wrote.
type spillReader struct {
	r *bufio.Reader
	// query holds the last record's query, overwritten by the next call
	// to next.
	query []byte
}

// next reads one record, returning false at a clean end of input.
func (s *spillReader) next() (k kind, ok bool, err error) {
	b, err := s.r.ReadByte()
	if errors.Is(err, io.EOF) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	k = kind(b)
	if k != kindSearch && k != kindClick {
		return 0, false, fmt.Errorf("%w: unknown kind %d", errCorruptSpill, b)
	}
	if s.query, err = readField(s.r, s.query); err != nil {
		return 0, false, err
	}
	return k, true, nil
}

// readField reads one length-prefixed field from r into buf's storage.
// It is called once a record has begun, so running out is a torn record.
func readField(r *bufio.Reader, buf []byte) ([]byte, error) {
	n, err := binary.ReadUvarint(r)
	if err != nil {
		// The record has begun, so running out here is a torn record.
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return buf, err
	}
	if n > maxSpillField {
		return buf, fmt.Errorf("%w: field of %d bytes", errCorruptSpill, n)
	}
	buf = slices.Grow(buf[:0], int(n))[:n]
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return buf, err
	}
	return buf, nil
}

// aggregateAll aggregates each spill file into a sorted run beside it,
// workers at a time, and returns the runs' paths. The first failure
// cancels the partitions not yet done and is the error returned.
//
// That is errgroup.WithContext with SetLimit, written out by hand
// because the module depends on nothing outside the standard library
// and golang.org/x/sync would be its first dependency for ~30 lines.
func aggregateAll(ctx context.Context, spills []string, workers int) ([]string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	runs := make([]string, len(spills))
	for p, path := range spills {
		runs[p] = path + ".run"
	}

	// The sender owns jobs and closes it; every worker stops when it is
	// closed or the context is cancelled, and Wait below outlives them
	// all.
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for p := range jobs {
				if err := aggregate(ctx, spills[p], runs[p]); err != nil {
					// Only the first cause sticks; a worker stopped by it
					// reports cancellation, which is no news.
					cancel(err)
					return
				}
			}
		})
	}
send:
	for p := range spills {
		select {
		case jobs <- p:
		case <-ctx.Done():
			break send
		}
	}
	close(jobs)
	wg.Wait()

	// nil unless a partition failed or the caller cancelled.
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return runs, nil
}

// tally is one query's activity within a partition.
type tally struct {
	searches, clicks int64
}

// aggregate counts the records in the spill file at path into one row
// per query, writes them sorted to a run at runPath, and removes the
// spill file, which nothing reads again.
func aggregate(ctx context.Context, path, runPath string) error {
	tallies, err := count(ctx, path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := writeRun(ctx, runPath, tallies); err != nil {
		return fmt.Errorf("write run %s: %w", runPath, err)
	}
	return nil
}

// writeRun writes tallies to a run at path, one record per query in
// ascending order. A run is scratch that mergeRuns reads once, so it is
// neither validated nor synced: the rollup it is merged into is both,
// and that validation is what would catch a run out of order.
func writeRun(ctx context.Context, path string, tallies map[string]*tally) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// A dropped Close on a writer is a lost write, so its error is
	// reported unless something earlier already failed.
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	w := bufio.NewWriterSize(f, spillBuffer)
	var rec []byte
	for i, q := range slices.Sorted(maps.Keys(tallies)) {
		if i%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		t := tallies[q]
		rec = appendRun(rec[:0], Row{Query: q, Searches: t.searches, Clicks: t.clicks})
		if _, err := w.Write(rec); err != nil {
			return err
		}
	}
	return w.Flush()
}

// appendRun appends one run record to b: the query prefixed with its
// length, then the searches and the clicks, all as uvarints. Counts in
// a run come from counting up from zero, so they are never negative.
func appendRun(b []byte, row Row) []byte {
	b = binary.AppendUvarint(b, uint64(len(row.Query)))
	b = append(b, row.Query...)
	b = binary.AppendUvarint(b, uint64(row.Searches))
	return binary.AppendUvarint(b, uint64(row.Clicks))
}

// runReader reads back the records appendRun wrote.
type runReader struct {
	r *bufio.Reader
	// query is the storage the next query is read into before it is
	// copied into the row.
	query []byte
}

// next reads one row, returning false at a clean end of input.
func (s *runReader) next() (Row, bool, error) {
	if _, err := s.r.Peek(1); errors.Is(err, io.EOF) {
		return Row{}, false, nil
	} else if err != nil {
		return Row{}, false, err
	}
	var err error
	if s.query, err = readField(s.r, s.query); err != nil {
		return Row{}, false, err
	}
	searches, err := readCount(s.r)
	if err != nil {
		return Row{}, false, err
	}
	clicks, err := readCount(s.r)
	if err != nil {
		return Row{}, false, err
	}
	return Row{Query: string(s.query), Searches: searches, Clicks: clicks}, true, nil
}

// readCount reads one count of a record that has begun.
func readCount(r *bufio.Reader) (int64, error) {
	n, err := binary.ReadUvarint(r)
	if errors.Is(err, io.EOF) {
		return 0, io.ErrUnexpectedEOF
	}
	if err != nil {
		return 0, err
	}
	if n > math.MaxInt64 {
		return 0, fmt.Errorf("%w: count %d", errCorruptSpill, n)
	}
	return int64(n), nil
}

// count reads the spill file at path into a tally per query, holding
// one entry per distinct query.
func count(ctx context.Context, path string) (map[string]*tally, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	tallies := make(map[string]*tally)
	r := spillReader{r: bufio.NewReaderSize(f, spillBuffer)}
	for n := 0; ; n++ {
		if n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		k, ok, err := r.next()
		if err != nil {
			return nil, err
		}
		if !ok {
			return tallies, nil
		}

		// Indexing with string(r.query) does not allocate; only a query
		// seen for the first time is copied, to become its key.
		t := tallies[string(r.query)]
		if t == nil {
			t = &tally{}
			tallies[string(r.query)] = t
		}
		if k == kindClick {
			t.clicks++
		} else {
			t.searches++
		}
	}
}

// runCursor is one run's position in the merge.
type runCursor struct {
	path string
	r    runReader
	row  Row
}

// advance moves c to its run's next row, returning false at the end of
// the run.
func (c *runCursor) advance() (bool, error) {
	row, ok, err := c.r.next()
	if err != nil {
		return false, fmt.Errorf("%s: %w", c.path, err)
	}
	c.row = row
	return ok, nil
}

// runHeap orders cursors by the query each holds. Runs come from
// disjoint partitions, so no two cursors ever hold the same query.
type runHeap []*runCursor

func (h runHeap) Len() int           { return len(h) }
func (h runHeap) Less(i, j int) bool { return h[i].row.Query < h[j].row.Query }
func (h runHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }

// Push adds a cursor; container/heap calls it, nothing else does.
func (h *runHeap) Push(x any) { *h = append(*h, x.(*runCursor)) }

// Pop removes the last cursor; container/heap calls it, nothing else
// does.
func (h *runHeap) Pop() any {
	old := *h
	c := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return c
}

// mergeRuns returns the rows of every run in ascending query order,
// holding one row of each. The runs are opened when iteration starts
// and closed when it ends; the first read failure is yielded and ends
// the iteration. Each run is taken to be sorted, as writeRun leaves it:
// the merge does not check, and the rollup's own validation does.
func mergeRuns(runs []string) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		h := make(runHeap, 0, len(runs))
		for _, path := range runs {
			f, err := os.Open(path)
			if err != nil {
				yield(Row{}, err)
				return
			}
			// Opened read-only, so a failed Close loses nothing.
			defer func() { _ = f.Close() }()

			c := &runCursor{path: path, r: runReader{r: bufio.NewReaderSize(f, mergeBuffer)}}
			ok, err := c.advance()
			if err != nil {
				yield(Row{}, err)
				return
			}
			if ok {
				h = append(h, c)
			}
		}
		heap.Init(&h)

		for h.Len() > 0 {
			c := h[0]
			if !yield(c.row, nil) {
				return
			}
			ok, err := c.advance()
			if err != nil {
				yield(Row{}, err)
				return
			}
			if ok {
				heap.Fix(&h, 0)
			} else {
				heap.Pop(&h)
			}
		}
	}
}
