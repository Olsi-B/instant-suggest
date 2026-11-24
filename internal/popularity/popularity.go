// Package popularity reads the offline-built file of query strings and
// their precomputed popularity scores that the index is ranked by.
package popularity

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"strings"

	"instant-suggest/internal/jsonlfile"
)

// Header is the first line of a popularity file, metadata about
// how the offline build produced the scores that follow.
type Header struct {
	Format      string `json:"format"`
	Version     int    `json:"version"`
	K           int    `json:"k"`
	GeneratedAt string `json:"generated_at"`
	// DecayPerDay is the factor each day of age multiplied a day's
	// activity by when the scores were computed. Zero means the file
	// does not say.
	DecayPerDay float64 `json:"decay_per_day,omitempty"`
}

// Entry is one query string and its precomputed popularity score.
// Fields on the line that Entry does not model are ignored, so a
// corpus may carry more than the two the index reads.
type Entry struct {
	Query string  `json:"q"`
	Score float64 `json:"score"`
}

// newScanner returns a scanner sized for popularity files.
func newScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	// Lines is a copy path that preserves fields Entry does not model,
	// so a line may be far longer than the two fields decoded from it
	// and the default 64KB scanner buffer is not a safe bound.
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	return scanner
}

// isHeaderLine reports whether line carries the file's metadata rather
// than an entry. The two share a stream, so they are told apart by
// which discriminating field is populated.
func isHeaderLine(line string) (bool, error) {
	var probe struct {
		Format string `json:"format"`
		Query  string `json:"q"`
	}
	if err := json.Unmarshal([]byte(line), &probe); err != nil {
		return false, err
	}
	return probe.Query == "" && probe.Format != "", nil
}

// All returns an iterator over the entries of a JSONL popularity file,
// decoding one line at a time so a corpus much larger than the entries
// it yields need never be held at once. The file is opened when
// iteration starts and closed when it ends, including on an early
// break; iterating again re-reads it.
//
// The first failure is yielded with a zero Entry and ends the
// iteration, so a consumer that stops on a non-nil error sees every
// entry up to the bad line and nothing after it.
func All(path string) iter.Seq2[Entry, error] {
	return all(func() (fs.File, error) { return os.Open(path) }, path)
}

// AllFS is All for the file called name in fsys, such as a builds
// directory opened as an os.Root.
func AllFS(fsys fs.FS, name string) iter.Seq2[Entry, error] {
	return all(func() (fs.File, error) { return fsys.Open(name) }, name)
}

// all is All over whatever open opens, with name labelling errors.
func all(open func() (fs.File, error), name string) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		f, err := open()
		if err != nil {
			yield(Entry{}, err)
			return
		}
		// Opened read-only, so a failed Close loses nothing.
		defer func() { _ = f.Close() }()

		for entry, err := range Decode(f, name) {
			if !yield(entry, err) {
				return
			}
		}
	}
}

// Decode returns an iterator over the entries read from r, which holds
// popularity lines: a whole file, or any run of whole lines cut from
// one. Header lines are skipped wherever they appear, so a run that
// starts after the header decodes the same as one that includes it.
// name labels errors, as a path does for All.
//
// r is read once, as iteration proceeds; the iterator is single-use and
// leaves r open. Failures end the iteration as they do in All.
func Decode(r io.Reader, name string) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		scanner := newScanner(r)
		lineNo := 0

		for scanner.Scan() {
			lineNo++
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}

			header, err := isHeaderLine(line)
			if err != nil {
				yield(Entry{}, fmt.Errorf("%s:%d: %w", name, lineNo, err))
				return
			}
			if header {
				continue
			}

			var entry Entry
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				yield(Entry{}, fmt.Errorf("%s:%d: %w", name, lineNo, err))
				return
			}
			if entry.Query == "" {
				yield(Entry{}, fmt.Errorf("%s:%d: entry has no %q field", name, lineNo, "q"))
				return
			}

			if !yield(entry, nil) {
				return
			}
		}

		if err := scanner.Err(); err != nil {
			yield(Entry{}, fmt.Errorf("%s: %w", name, err))
		}
	}
}

// Lines returns an iterator over the non-blank lines of a JSONL
// popularity file, trimmed of surrounding space and holding one line at
// a time. The header line is yielded along with the entries.
//
// It is the reader for a rewrite that has to preserve what it does not
// model: All decodes an entry down to the fields Entry carries, so
// re-encoding what All yields would drop the rest of the line. Use All
// to read a corpus, and Lines only to copy one.
//
// As in All, the file is opened when iteration starts and closed when
// it ends, including on an early break, and the first failure is
// yielded with an empty line and ends the iteration.
func Lines(path string) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		f, err := os.Open(path)
		if err != nil {
			yield("", err)
			return
		}
		defer func() { _ = f.Close() }()

		scanner := newScanner(f)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			if !yield(line, nil) {
				return
			}
		}

		if err := scanner.Err(); err != nil {
			yield("", fmt.Errorf("%s: %w", path, err))
		}
	}
}

// Files returns the popularity files named by path: path itself when it
// names a file, or every .jsonl file directly inside it when it names a
// directory, as jsonlfile.In finds them. Directory entries come back in
// lexical order, and subdirectories are neither descended into nor
// returned.
//
// A directory holding no .jsonl file is an error rather than an empty
// result: an index built from nothing answers every request with no
// suggestions, which is a misconfiguration worth failing on.
func Files(path string) ([]string, error) {
	return jsonlfile.In(path)
}

// AllFiles returns an iterator over the entries of several JSONL
// popularity files, yielding each file's entries in the order the paths
// are given. It is All over a corpus split across files, with the same
// streaming behaviour: a file is not opened until iteration reaches it,
// and is closed before the next one is opened.
//
// The first failure ends the iteration, so the files after a bad one go
// unread. Entries are not deduplicated: a query present in two files is
// yielded twice, and the index built from it keeps the higher score.
func AllFiles(paths ...string) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		for _, path := range paths {
			for entry, err := range All(path) {
				if !yield(entry, err) {
					return
				}
				if err != nil {
					return
				}
			}
		}
	}
}

// ReadHeader returns the metadata line of a popularity file, which the
// format carries ahead of the entries. A file that opens with an entry
// instead yields the zero Header and no error.
func ReadHeader(path string) (Header, error) {
	return readHeader(func() (fs.File, error) { return os.Open(path) }, path)
}

// ReadHeaderFS is ReadHeader for the file called name in fsys.
func ReadHeaderFS(fsys fs.FS, name string) (Header, error) {
	return readHeader(func() (fs.File, error) { return fsys.Open(name) }, name)
}

// readHeader is ReadHeader of whatever open opens, with name labelling
// errors.
func readHeader(open func() (fs.File, error), name string) (Header, error) {
	f, err := open()
	if err != nil {
		return Header{}, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	return decodeHeader(f, name)
}

// decodeHeader is ReadHeader for a corpus read from r. It reads r only
// as far as the first non-blank line.
func decodeHeader(r io.Reader, name string) (Header, error) {
	var header Header

	scanner := newScanner(r)
	lineNo := 0

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		isHeader, err := isHeaderLine(line)
		if err != nil {
			return Header{}, fmt.Errorf("%s:%d: %w", name, lineNo, err)
		}
		if !isHeader {
			return header, nil // entries have started; there is no header
		}
		if err := json.Unmarshal([]byte(line), &header); err != nil {
			return Header{}, fmt.Errorf("%s:%d: %w", name, lineNo, err)
		}
		return header, nil
	}

	if err := scanner.Err(); err != nil {
		return Header{}, fmt.Errorf("%s: %w", name, err)
	}
	return header, nil
}

// Load reads a JSONL popularity file into memory: one header object,
// followed by one entry per line. Blank lines are ignored.
//
// It holds the whole corpus at once. Prefer ReadHeader and All when
// the corpus is large enough that holding it matters.
func Load(path string) (Header, []Entry, error) {
	var header Header

	f, err := os.Open(path)
	if err != nil {
		return header, nil, err
	}
	defer func() { _ = f.Close() }()

	scanner := newScanner(f)

	var entries []Entry
	lineNo := 0

	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		isHeader, err := isHeaderLine(line)
		if err != nil {
			return header, nil, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		if isHeader {
			if err := json.Unmarshal([]byte(line), &header); err != nil {
				return header, nil, fmt.Errorf("%s:%d: %w", path, lineNo, err)
			}
			continue
		}

		var entry Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return header, nil, fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		if entry.Query == "" {
			return header, nil, fmt.Errorf("%s:%d: entry has no %q field", path, lineNo, "q")
		}
		entries = append(entries, entry)
	}

	if err := scanner.Err(); err != nil {
		return header, nil, fmt.Errorf("%s: %w", path, err)
	}

	return header, entries, nil
}
