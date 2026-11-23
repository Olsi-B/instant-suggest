// Package capture writes search and click events to the hourly JSONL
// files the offline popularity build reads:
//
//	<dir>/<YYYY-MM-DD>/<HH>/<name>-<n>.jsonl
//
// in UTC, one file per writer per hour, each line one event as
// event.AppendLine writes it. Events are offered without blocking and
// written by a single goroutine; an event offered while the queue is
// full is dropped and counted, because losing an event is acceptable
// and making a client wait for the disk is not.
//
// The hour being written is named *.jsonl.open, which nothing that
// reads events picks up, and is renamed to *.jsonl once its hour is
// over or the writer stops. A *.jsonl file is therefore whole: a rollup
// of a day can start once that day's last hour has its final name.
package capture

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"instant-suggest/internal/event"
	"instant-suggest/internal/jsonlfile"
)

const (
	// openExt marks the file of an hour still being written. It follows
	// jsonlfile.Ext, so the name no longer ends in it.
	openExt = ".open"

	// maxNameBytes bounds a writer name, which appears in every file name.
	maxNameBytes = 64

	// reportEvery is how often dropped events are logged, at most. A
	// line per drop would add load exactly when the writer is behind.
	reportEvery = time.Minute

	fileMode = 0o644
	dirMode  = 0o755
)

// ErrQueueFull is returned by Offer when the event was dropped because
// the writer has not caught up.
var ErrQueueFull = errors.New("event queue is full")

// ErrStopped is returned by Offer once Run has started stopping, when
// nothing will take the event from the queue.
var ErrStopped = errors.New("event writer is stopped")

// Options configures a Writer. Every field is required.
type Options struct {
	// Dir is the root the hourly directories are created under.
	Dir string
	// Name identifies this writer in its file names: ASCII letters,
	// digits, '.', '_' and '-', not starting with '.'. Writers sharing
	// Dir at the same time must have different names, or they write the
	// same files.
	Name string
	// Queue is how many events may wait for the writer.
	Queue int
	// FlushEvery is the longest an event is buffered in memory before it
	// is written to its file, and so roughly what a crash can lose.
	FlushEvery time.Duration
}

// validate reports every field of o that is unusable.
func (o Options) validate() error {
	var errs []error
	if o.Dir == "" {
		errs = append(errs, errors.New("directory is empty"))
	}
	if err := validateName(o.Name); err != nil {
		errs = append(errs, err)
	}
	if o.Queue < 1 {
		errs = append(errs, fmt.Errorf("queue size %d is not positive", o.Queue))
	}
	if o.FlushEvery <= 0 {
		errs = append(errs, fmt.Errorf("flush interval %v is not positive", o.FlushEvery))
	}
	return errors.Join(errs...)
}

func validateName(name string) error {
	switch {
	case name == "":
		return errors.New("writer name is empty")
	case len(name) > maxNameBytes:
		return fmt.Errorf("writer name is over %d bytes", maxNameBytes)
	case name[0] == '.':
		return fmt.Errorf("writer name %q starts with '.'", name)
	}
	for _, r := range name {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !ok {
			return fmt.Errorf("writer name %q holds %q; use letters, digits, '.', '_' and '-'", name, r)
		}
	}
	return nil
}

// Stats counts what a Writer has done since it was created.
type Stats struct {
	// Written is how many events are in files, flushed or not.
	Written int64
	// Dropped is how many events Offer turned away because the queue
	// was full.
	Dropped int64
}

// queued is an offered event. Its time is set when it is written.
type queued struct {
	typ   event.Type
	query string
}

// Writer queues events and writes them to hourly files. Offer and Stats
// are safe for concurrent use; Run is called once.
type Writer struct {
	opts   Options
	logger *slog.Logger
	queue  chan queued
	// now is the wall clock events are stamped and hours ended by.
	now func() time.Time

	// mu guards stopped. Offer holds it shared while it queues, so once
	// Run has set stopped under the exclusive lock nothing more reaches
	// the queue, and the drain that follows is complete.
	mu      sync.RWMutex
	stopped bool

	written atomic.Int64
	dropped atomic.Int64
}

// New returns a writer for opts. Nothing is written until Run.
func New(opts Options, logger *slog.Logger) (*Writer, error) {
	if err := opts.validate(); err != nil {
		return nil, fmt.Errorf("capture options: %w", err)
	}
	return &Writer{
		opts:   opts,
		logger: logger,
		queue:  make(chan queued, opts.Queue),
		now:    time.Now,
	}, nil
}

// Offer queues an event for writing and never blocks. The event's time
// is when the writer takes it from the queue, by the system clock in
// UTC, so a client cannot place events in another hour or day.
//
// It returns an error from event.ValidateType or event.ValidateQuery if
// the event is invalid, ErrQueueFull if the queue is full, and
// ErrStopped once Run is stopping or has returned; in each case the
// event is not written. Only ErrQueueFull counts in Stats.Dropped.
func (w *Writer) Offer(typ event.Type, query string) error {
	if err := event.ValidateType(typ); err != nil {
		return err
	}
	if err := event.ValidateQuery(query); err != nil {
		return err
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.stopped {
		return ErrStopped
	}
	select {
	case w.queue <- queued{typ: typ, query: query}:
		return nil
	default:
		w.dropped.Add(1)
		return ErrQueueFull
	}
}

// stop makes every later Offer return ErrStopped. It waits for the
// Offers in progress, so the queue holds everything that will be
// written once it returns.
func (w *Writer) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
}

// Stats returns the writer's counters.
func (w *Writer) Stats() Stats {
	return Stats{Written: w.written.Load(), Dropped: w.dropped.Load()}
}

// Run writes queued events until ctx is done, then writes the events
// still queued, finishes the open file and returns nil. It must be
// called once, and blocks until then.
//
// It starts by finishing any *.jsonl.open file this writer's name left
// under Dir, which is what a crash leaves; such a file may end in a
// partial line, which the decoder skips. An error writing or finishing
// a file stops Run, which returns it after finishing what it can of the
// open file; the events still queued then are lost. From the moment ctx
// is done or Run fails, Offer returns ErrStopped.
func (w *Writer) Run(ctx context.Context) (err error) {
	defer w.stop()
	if err := w.recoverOpen(); err != nil {
		return err
	}

	flush := time.NewTicker(w.opts.FlushEvery)
	defer flush.Stop()
	report := time.NewTicker(reportEvery)
	defer report.Stop()

	s := &session{w: w}
	defer func() {
		err = errors.Join(err, s.finish())
		w.reportDrops(&s.reported)
	}()

	for {
		select {
		case <-ctx.Done():
			// After stop nothing reaches the queue, so draining it
			// writes every event an Offer accepted. An HTTP handler
			// still running past the shutdown grace gets ErrStopped
			// instead of an acceptance nothing would honour.
			w.stop()
			for {
				select {
				case q := <-w.queue:
					if err := s.write(q); err != nil {
						return err
					}
				default:
					return nil
				}
			}
		case q := <-w.queue:
			if err := s.write(q); err != nil {
				return err
			}
		case <-flush.C:
			if err := s.flush(); err != nil {
				return err
			}
		case <-s.rollover():
			if err := s.endHour(); err != nil {
				return err
			}
		case <-report.C:
			w.reportDrops(&s.reported)
		}
	}
}

// reportDrops logs the events dropped since *reported, if any, and
// moves *reported up to the current count.
func (w *Writer) reportDrops(reported *int64) {
	total := w.dropped.Load()
	if total == *reported {
		return
	}
	w.logger.Warn("events dropped because the queue was full",
		slog.Int64("dropped", total-*reported),
		slog.Int64("dropped_total", total),
		slog.Int("queue", w.opts.Queue),
	)
	*reported = total
}

// session is the state of one Run: the hour file open, if any.
type session struct {
	w        *Writer
	file     *hourFile
	reported int64 // dropped count last logged
	line     []byte
}

// hourFile is the file events of one hour are being written to.
type hourFile struct {
	hour       time.Time // start of the hour, UTC
	openPath   string
	finalPath  string
	f          *os.File
	buf        *bufio.Writer
	events     int
	unflushed  bool
	rolloverAt *time.Timer
}

// rollover returns a channel that fires when the open file's hour is
// over, or nil when no file is open: a nil channel never fires, so
// select ignores it.
func (s *session) rollover() <-chan time.Time {
	if s.file == nil {
		return nil
	}
	return s.file.rolloverAt.C
}

// write stamps q with the current time and appends it to that hour's
// file, finishing the previous hour's first. Files follow the clock
// each event is stamped by, so if the clock steps back into an hour
// already finished, that hour gets a further file.
func (s *session) write(q queued) error {
	now := s.w.now().UTC()
	hour := now.Truncate(time.Hour)
	if s.file != nil && !s.file.hour.Equal(hour) {
		if err := s.finish(); err != nil {
			return err
		}
	}
	if s.file == nil {
		f, err := s.w.open(hour, now)
		if err != nil {
			return err
		}
		s.file = f
	}

	line, err := event.AppendLine(s.line[:0], event.Event{Time: now, Type: q.typ, Query: q.query})
	if err != nil {
		// Offer validated the type and query, and the clock is inside
		// the years RFC 3339 writes, so this is a broken invariant.
		return fmt.Errorf("encode event: %w", err)
	}
	s.line = line
	if _, err := s.file.buf.Write(line); err != nil {
		return fmt.Errorf("write %s: %w", s.file.openPath, err)
	}
	s.file.events++
	s.file.unflushed = true
	s.w.written.Add(1)
	return nil
}

// endHour finishes the open file if its hour is over by the wall clock.
// The rollover timer counts on the monotonic clock, so a wall clock
// slowed or set back since the file was opened fires it early; finishing
// then would give the next event, still in the same hour, a further
// file after the hour had its final name. The timer is set again for
// what is left of the hour instead.
func (s *session) endHour() error {
	now := s.w.now().UTC()
	end := s.file.hour.Add(time.Hour)
	if now.Before(end) {
		s.file.rolloverAt.Reset(end.Sub(now))
		return nil
	}
	return s.finish()
}

// flush writes the open file's buffered events to it. It does not sync:
// a process crash then loses nothing flushed, and only finishing a file
// pays for a sync.
func (s *session) flush() error {
	if s.file == nil || !s.file.unflushed {
		return nil
	}
	if err := s.file.buf.Flush(); err != nil {
		return fmt.Errorf("flush %s: %w", s.file.openPath, err)
	}
	s.file.unflushed = false
	return nil
}

// finish flushes, syncs and closes the open file, if any, and renames it
// to its final name. The file is forgotten even when that fails, so a
// failed finish is not retried with the same handle; its .open name is
// what the next Run recovers.
func (s *session) finish() error {
	h := s.file
	if h == nil {
		return nil
	}
	s.file = nil
	h.rolloverAt.Stop()

	err := h.buf.Flush()
	if err == nil {
		// A rename can reach the disk before the data it names does.
		err = h.f.Sync()
	}
	// A dropped Close on a writer is a lost write.
	if closeErr := h.f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("finish %s: %w", h.openPath, err)
	}
	if err := os.Rename(h.openPath, h.finalPath); err != nil {
		return fmt.Errorf("finish %s: %w", h.openPath, err)
	}
	if err := syncDir(filepath.Dir(h.finalPath)); err != nil {
		return fmt.Errorf("finish %s: %w", h.finalPath, err)
	}
	s.w.logger.Info("events file finished",
		slog.String("path", h.finalPath),
		slog.Int("events", h.events),
	)
	return nil
}

// open creates the file for hour, whose events start being written at
// now, under the next sequence number free in that hour's directory.
func (w *Writer) open(hour, now time.Time) (*hourFile, error) {
	dayDir := filepath.Join(w.opts.Dir, hour.Format(time.DateOnly))
	hourDir := filepath.Join(dayDir, hour.Format("15"))
	if err := os.MkdirAll(hourDir, dirMode); err != nil {
		return nil, fmt.Errorf("create events directory: %w", err)
	}
	// A new directory's entry lives in its parent, so the parents are
	// synced too, or a crash could lose the hour directory with the file
	// in it. Once an hour, so the cost does not matter.
	for _, dir := range []string{dayDir, w.opts.Dir} {
		if err := syncDir(dir); err != nil {
			return nil, err
		}
	}

	n, err := w.nextSeq(hourDir)
	if err != nil {
		return nil, err
	}
	base := w.opts.Name + "-" + strconv.Itoa(n) + jsonlfile.Ext
	h := &hourFile{
		hour:      hour,
		openPath:  filepath.Join(hourDir, base+openExt),
		finalPath: filepath.Join(hourDir, base),
	}
	// O_EXCL, so a writer started twice under one name fails here rather
	// than interleaving lines in the same file.
	f, err := os.OpenFile(h.openPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return nil, fmt.Errorf("create events file: %w", err)
	}
	h.f = f
	h.buf = bufio.NewWriter(f)
	h.rolloverAt = time.NewTimer(hour.Add(time.Hour).Sub(now))
	return h, nil
}

// nextSeq returns one more than the highest sequence number this
// writer has used in dir, finished or open, so a restart within an hour
// starts a new file instead of reopening one.
func (w *Writer) nextSeq(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("list events directory: %w", err)
	}
	highest := 0
	for _, e := range entries {
		if n, ok := w.seqOf(e.Name()); ok {
			highest = max(highest, n)
		}
	}
	return highest + 1, nil
}

// seqOf returns the sequence number of a file this writer names
// <name>-<n>.jsonl or <name>-<n>.jsonl.open, and false for any other.
func (w *Writer) seqOf(file string) (int, bool) {
	rest, ok := strings.CutPrefix(file, w.opts.Name+"-")
	if !ok {
		return 0, false
	}
	rest = strings.TrimSuffix(rest, openExt)
	rest, ok = strings.CutSuffix(rest, jsonlfile.Ext)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 || strconv.Itoa(n) != rest {
		return 0, false
	}
	return n, true
}

// recoverOpen gives every .open file of this writer under Dir its final
// name. Only this writer's files are touched: another writer sharing
// Dir may be writing its own right now.
//
// It does not stop for cancellation: it is one directory walk, and
// stopping partway would leave files for the next run to find anyway.
func (w *Writer) recoverOpen() error {
	if err := os.MkdirAll(w.opts.Dir, dirMode); err != nil {
		return fmt.Errorf("create events directory: %w", err)
	}
	return filepath.WalkDir(w.opts.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), openExt) {
			return nil
		}
		if _, ok := w.seqOf(d.Name()); !ok {
			return nil
		}
		final := strings.TrimSuffix(path, openExt)
		if err := os.Rename(path, final); err != nil {
			return fmt.Errorf("recover %s: %w", path, err)
		}
		if err := syncDir(filepath.Dir(path)); err != nil {
			return fmt.Errorf("recover %s: %w", path, err)
		}
		w.logger.Warn("finished an events file a previous run left open", slog.String("path", final))
		return nil
	})
}

// syncDir flushes dir's entries to disk, which is what makes a rename
// or a create in it survive a crash; syncing the file does not.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		// The sync error is the one to report; d was opened read-only.
		_ = d.Close()
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return d.Close()
}
