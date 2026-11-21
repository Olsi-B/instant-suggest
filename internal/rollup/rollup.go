// Package rollup reads and writes rollup files: one day of search and
// click activity, aggregated to a count per normalized query.
//
// A rollup is what the offline build works from. Activity is aggregated
// into a rollup once; every popularity build after that reads rollups,
// never the activity they were made from. Rows are strictly ascending by
// query, which is what lets a build merge any number of rollups in one
// streaming pass, holding a single row of each.
//
// The file is JSONL: a header line, then one row per line.
//
//	{"format":"rollup","version":1,"day":"2026-08-07"}
//	{"q":"car rental","searches":41000,"clicks":9200}
//	{"q":"cardigan","searches":52000}
package rollup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"time"

	"instant-suggest/internal/suggest"
)

const (
	formatName    = "rollup"
	formatVersion = 1

	// writeBuffer is how much output is batched before it reaches the
	// file, so a rollup of millions of short rows is not a write each.
	writeBuffer = 1 << 20

	// rollupMode is what a written rollup is readable with. CreateTemp
	// makes files owner-only, which would hide a rollup from a build
	// running as another user.
	rollupMode = 0o644

	// cancelEvery is how many rows pass between checks for
	// cancellation: often enough to stop promptly, rare enough not to
	// show up next to the work.
	cancelEvery = 4096
)

// ErrUnsynced is returned by Write and FromEvents when the rollup was
// renamed into place but the directory holding it could not be synced,
// so the new rollup is what readers see now but may not survive a crash.
// Writing it again is safe.
var ErrUnsynced = errors.New("rollup replaced but its directory not synced")

var (
	errNoHeader      = errors.New("no rollup header")
	errVersion       = errors.New("unsupported rollup version")
	errNoQuery       = errors.New(`row has no "q" field`)
	errNotNormalized = errors.New("query is not in normalized form")
	errOutOfOrder    = errors.New("query does not sort after the one before it")
	errNegative      = errors.New("negative count")
)

// Header is what a rollup records about itself.
type Header struct {
	// Day is the day the rollup's activity happened on, as midnight UTC.
	Day time.Time
}

// wireHeader is the header line as it appears in the file.
type wireHeader struct {
	Format  string `json:"format"`
	Version int    `json:"version"`
	Day     string `json:"day"`
}

// Row is one query's activity over a rollup's day.
type Row struct {
	// Query is in the form suggest.Normalize gives it, so a query
	// typed in different cases is counted once.
	Query    string `json:"q"`
	Searches int64  `json:"searches"`
	Clicks   int64  `json:"clicks,omitempty"`
}

// parseHeader decodes a header line and checks that it describes a
// rollup this package can read.
func parseHeader(line []byte) (Header, error) {
	var h wireHeader
	if err := json.Unmarshal(line, &h); err != nil {
		return Header{}, err
	}
	if h.Format != formatName {
		return Header{}, fmt.Errorf("%w: format is %q, want %q", errNoHeader, h.Format, formatName)
	}
	if h.Version != formatVersion {
		return Header{}, fmt.Errorf("%w %d, want %d", errVersion, h.Version, formatVersion)
	}
	// time.Parse without a zone in the layout yields UTC.
	day, err := time.Parse(time.DateOnly, h.Day)
	if err != nil {
		return Header{}, fmt.Errorf("header day %q: %w", h.Day, err)
	}
	return Header{Day: day}, nil
}

// validator holds what checking a row needs to know about the rows
// before it. The reader and the writer share it, so a file Write
// accepts is exactly a file Rows reads back.
type validator struct {
	prev    string
	started bool
}

// check reports why row cannot follow the rows checked before it, if
// it cannot, and otherwise records it as the latest.
func (v *validator) check(row Row) error {
	switch {
	case row.Query == "":
		return errNoQuery
	case row.Query != suggest.Normalize(row.Query):
		return fmt.Errorf("%w: %q", errNotNormalized, row.Query)
	case v.started && row.Query <= v.prev:
		return fmt.Errorf("%w: %q after %q", errOutOfOrder, row.Query, v.prev)
	case row.Searches < 0 || row.Clicks < 0:
		return fmt.Errorf("%w for %q", errNegative, row.Query)
	}
	v.prev, v.started = row.Query, true
	return nil
}

// ReadHeader returns the header of the rollup at path. A file whose
// first non-blank line is not a rollup header is an error.
func ReadHeader(path string) (Header, error) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		h, err := parseHeader(line)
		if err != nil {
			return Header{}, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		return h, nil
	}
	if err := scanner.Err(); err != nil {
		return Header{}, fmt.Errorf("%s: %w", path, err)
	}
	return Header{}, fmt.Errorf("%s: %w", path, errNoHeader)
}

// Rows returns an iterator over the rows of the rollup at path,
// decoding one line at a time. The file is opened when iteration starts
// and closed when it ends, including on an early break.
//
// Every row is checked as it is read: the header must come first, and
// queries must be normalized and strictly ascending, with no negative
// count. The first failure is yielded with a zero Row and ends the
// iteration, so a consumer sees every row up to the bad line and
// nothing after it.
func Rows(path string) iter.Seq2[Row, error] {
	return func(yield func(Row, error) bool) {
		f, err := os.Open(path)
		if err != nil {
			yield(Row{}, err)
			return
		}
		// Opened read-only, so a failed Close loses nothing.
		defer func() { _ = f.Close() }()

		scanner := bufio.NewScanner(f)
		lineNo := 0
		headerSeen := false
		var v validator

		for scanner.Scan() {
			lineNo++
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}

			if !headerSeen {
				if _, err := parseHeader(line); err != nil {
					yield(Row{}, fmt.Errorf("%s:%d: %w", path, lineNo, err))
					return
				}
				headerSeen = true
				continue
			}

			var row Row
			if err := json.Unmarshal(line, &row); err != nil {
				yield(Row{}, fmt.Errorf("%s:%d: %w", path, lineNo, err))
				return
			}
			if err := v.check(row); err != nil {
				yield(Row{}, fmt.Errorf("%s:%d: %w", path, lineNo, err))
				return
			}
			if !yield(row, nil) {
				return
			}
		}

		if err := scanner.Err(); err != nil {
			yield(Row{}, fmt.Errorf("%s: %w", path, err))
			return
		}
		if !headerSeen {
			yield(Row{}, fmt.Errorf("%s: %w", path, errNoHeader))
		}
	}
}

// Write writes rows to path as the rollup for day and returns how many
// it wrote. The day recorded is day's calendar date in day's own
// location.
//
// rows must satisfy what Rows checks: normalized, strictly ascending
// queries and no negative count. The first row that does not fails the
// write. The file is written beside path under a name of its own,
// synced, and renamed over it, so a write that fails or is cancelled
// leaves whatever was at path before, and concurrent writes of the same
// path each leave a whole rollup, the last rename winning. Every error
// but ErrUnsynced means path is unchanged.
func Write(ctx context.Context, path string, day time.Time, rows iter.Seq[Row]) (int, error) {
	return write(ctx, path, day, func(yield func(Row, error) bool) {
		for row := range rows {
			if !yield(row, nil) {
				return
			}
		}
	})
}

// write is Write over rows that can fail as they are produced: the
// first error rows yields fails the write like an invalid row does, so
// a source that breaks partway never replaces the rollup at path.
func write(ctx context.Context, path string, day time.Time, rows iter.Seq2[Row, error]) (n int, err error) {
	dir := filepath.Dir(path)
	// A fixed temp name would let two writes of the same day share one
	// file, interleave their rows and rename the mix into place. The
	// leading dot and the extension keep it out of a listing of rollups.
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return 0, err
	}
	tmp := f.Name()
	// Removing the temp file is what keeps a failed write from leaving
	// a partial rollup behind. After a successful rename nothing is at
	// this name, so not-exist is the expected answer; a real failure to
	// remove it is reported, but never in place of what went wrong.
	defer func() {
		if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && err == nil {
			err = rmErr
		}
	}()

	n, err = writeFile(ctx, f, day, rows)
	// A dropped Close on a writer is a lost write, so its error is
	// reported unless something earlier already failed.
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return n, fmt.Errorf("write rollup %s: %w", path, err)
	}
	// Same directory, so the rename is atomic: a reader opens either
	// the old rollup or the new one, never a partial file.
	if err := os.Rename(tmp, path); err != nil {
		return n, err
	}
	// The old rollup is gone once the rename is on disk, so the new one
	// must be too: the file was synced above, and this makes the rename
	// itself survive a crash.
	if err := syncDir(dir); err != nil {
		return n, fmt.Errorf("%w: %s: %w", ErrUnsynced, path, err)
	}
	return n, nil
}

// writeFile writes a whole rollup to f and syncs it to disk.
func writeFile(ctx context.Context, f *os.File, day time.Time, rows iter.Seq2[Row, error]) (n int, err error) {
	if err := f.Chmod(rollupMode); err != nil {
		return 0, err
	}

	buf := bufio.NewWriterSize(f, writeBuffer)
	enc := json.NewEncoder(buf)
	header := wireHeader{Format: formatName, Version: formatVersion, Day: day.Format(time.DateOnly)}
	if err := enc.Encode(header); err != nil {
		return 0, err
	}

	var v validator
	for row, err := range rows {
		if err != nil {
			return n, err
		}
		if n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return n, err
			}
		}
		if err := v.check(row); err != nil {
			return n, fmt.Errorf("row %d: %w", n+1, err)
		}
		if err := enc.Encode(row); err != nil {
			return n, err
		}
		n++
	}
	if err := ctx.Err(); err != nil {
		return n, err
	}
	if err := buf.Flush(); err != nil {
		return n, err
	}
	// The rename that follows replaces the old rollup, and a rename can
	// reach the disk before the data it names does.
	return n, f.Sync()
}

// syncDir flushes dir's entries to disk, which is what makes a rename
// into it survive a crash; syncing the renamed file does not.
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
