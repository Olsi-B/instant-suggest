// Package release is the gate between a popularity build and the
// corpus that is served. A build is published only if it is a
// well-formed corpus and does not differ from the build it replaces by
// more than the thresholds allow; otherwise the previous build stays
// published (DESIGN.md: a failed build keeps serving the last good
// trie).
//
// Published builds live in one directory:
//
//	<dir>/LATEST                          the id of the published build
//	<dir>/<id>/popularity.jsonl           one corpus per build
//	<dir>/.lock                           held by a Publish or Prune in progress
//
// An id is the corpus's as-of date and the start of its content hash,
// such as 20260807-3fa9c2e1b4d0, so the same corpus always gets the
// same id and publishing it again changes nothing. Rolling back is
// publishing an older build's corpus again; it passes the same gate.
//
// Builds are kept until Prune removes them, which it does to all but
// the published build and the newest few others, so there is always
// something to roll back to.
//
// Publish and Prune lock the directory while they run. A second run
// against it fails at once with ErrLocked rather than racing the first
// to replace LATEST.
package release

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

const (
	// CorpusFile is the name of the corpus inside a build's directory.
	CorpusFile = "popularity.jsonl"
	// LatestFile names the file holding the published build's id.
	LatestFile = "LATEST"
	// lockFile is the file Publish and Prune lock the directory with.
	lockFile = ".lock"

	// DefaultMaxCountChange is DefaultThresholds' largest relative
	// change in entry count.
	DefaultMaxCountChange = 0.2

	// publishedMode is what published files are readable with.
	// CreateTemp makes files owner-only, which would hide a build from
	// a server running as another user.
	publishedMode = 0o644

	popularityFormat = "popularity"
	cancelEvery      = 4096
	maxLine          = 4 << 20
)

// ErrRejected is returned by Publish when the candidate is a valid
// corpus but differs from the published build by more than the
// thresholds allow. The Report says which checks failed.
var ErrRejected = errors.New("build rejected by the release gate")

// ErrLocked is returned by Publish and Prune when another publish or
// prune holds the builds directory. Nothing was changed; running again
// once the other has finished is safe.
var ErrLocked = errors.New("another publish holds the builds directory")

var (
	errNoHeader      = errors.New("corpus has no popularity header")
	errNoGeneratedAt = errors.New(`header has no valid "generated_at"`)
	errEmpty         = errors.New("corpus holds no entries")
	errNoQuery       = errors.New(`entry has no "q" field`)
	errNotNormalized = errors.New("query is not in normalized form")
	errOutOfOrder    = errors.New("query does not sort after the one before it")
	errBadScore      = errors.New("score is not a finite non-negative number")
	errBadID         = errors.New("malformed build id")
)

// idPattern is what an id looks like. LATEST is read back into a path,
// so anything else in it is refused rather than joined onto dir.
var idPattern = regexp.MustCompile(`^[0-9]{8}-[0-9a-f]{12}$`)

// Check names one of the comparisons the gate makes against the
// published build.
type Check string

// The comparisons a Failure can name.
const (
	// CheckCount fails when the entry count changes by more than
	// Thresholds.MaxCountChange.
	CheckCount Check = "count"
	// CheckVanished fails when a first character that began some query
	// begins none, the sign of a missing key range.
	CheckVanished Check = "vanished"
)

// Failure is one check the candidate did not pass.
type Failure struct {
	Check  Check
	Detail string
}

// Thresholds bounds how far a build may move from the published one.
// Every field is used as given, zero included: start from
// DefaultThresholds to change only some of them.
type Thresholds struct {
	// MaxCountChange is the largest |new−old|/old entry count allowed;
	// 0 allows no change at all.
	MaxCountChange float64
}

// DefaultThresholds returns the thresholds the build-popularity
// publish command defaults to.
func DefaultThresholds() Thresholds {
	return Thresholds{MaxCountChange: DefaultMaxCountChange}
}

// Comparison is how the candidate measured against the published build.
type Comparison struct {
	PreviousID      string
	PreviousEntries int
	// CountChange is (new−old)/old, signed.
	CountChange float64
	// Vanished are the first characters that began some query in the
	// published build and begin none in the candidate, sorted.
	Vanished []string
}

// Report is what Publish found and did.
type Report struct {
	BuildID string
	Entries int
	// Published is true when LATEST names BuildID after the call,
	// whether or not this call changed it.
	Published bool
	// Unchanged is true when BuildID was already the published build.
	Unchanged bool
	// Previous is nil when there was no published build to compare
	// with, as on the first publish.
	Previous *Comparison
	// Failures are the checks the candidate did not pass. Publish
	// returns ErrRejected exactly when it is non-empty.
	Failures []Failure
}

// Publish copies the corpus at candidate into dir as a new build and,
// if it passes the gate, makes it the published one.
//
// The corpus is validated as it is copied, so what is checked is
// exactly what gets published: it must open with a popularity header
// carrying generated_at, hold at least one entry, list queries
// normalized and strictly ascending (rank.Build's output), and carry
// only finite non-negative scores. A corpus that does not is an error,
// not a rejection. A valid one is then compared with the published
// build, if there is one; any failed check returns ErrRejected with the
// Report saying why.
//
// Nothing that is published changes until every check has passed: the
// build's directory is filled by rename, and LATEST is replaced last,
// also by rename, so a reader sees the old build or the new one. Each
// rename is synced to disk before the next step, so after a crash
// LATEST never names a build whose corpus was lost.
//
// Publish holds the directory's lock throughout, and returns ErrLocked
// without reading the candidate if another Publish or Prune holds it.
//
// A nil error means every step finished. A non-nil error other than
// ErrRejected means the publish did not happen, except when syncing
// the directory after LATEST's rename fails: LATEST may then name the
// new build, but is not known to survive a crash. Either way, Latest
// says what is published.
func Publish(ctx context.Context, candidate, dir string, th Thresholds) (report Report, err error) {
	if err := th.validate(); err != nil {
		return Report{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Report{}, err
	}
	unlock, err := lock(dir)
	if err != nil {
		return Report{}, err
	}
	// Deferred first so it runs last, after the temp copy is gone.
	defer unlock()

	// copyIn returns the temp file's path even when it fails, so cleanup
	// is deferred before checking err. Every path that publishes takes
	// the copy out of incoming first, by rename or by discard, so this
	// only runs for a publish that failed or was rejected, and its error
	// never turns a publish that happened into a failure.
	incoming, cand, err := copyIn(ctx, candidate, dir)
	defer func() {
		if incoming == "" {
			return
		}
		if rmErr := os.Remove(incoming); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
	}()
	if err != nil {
		return Report{}, err
	}
	// discard removes the copy when the build it holds is already on
	// disk; that is a step of the publish, so its error is the result.
	discard := func() error {
		path := incoming
		incoming = ""
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}

	report = Report{BuildID: cand.id(), Entries: cand.entries}

	prevID, prevPath, err := Latest(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// The first publish: nothing to compare with.
	case err != nil:
		return Report{}, err
	case prevID == report.BuildID:
		if err := discard(); err != nil {
			return Report{}, err
		}
		report.Published, report.Unchanged = true, true
		return report, nil
	default:
		prev, err := scanFile(ctx, prevPath)
		if err != nil {
			return Report{}, fmt.Errorf("published build %s: %w", prevID, err)
		}
		c, failures := compare(prev, cand, th)
		c.PreviousID = prevID
		report.Previous, report.Failures = &c, failures
		if len(failures) > 0 {
			return report, ErrRejected
		}
	}

	buildDir := filepath.Join(dir, report.BuildID)
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		return Report{}, err
	}
	final := filepath.Join(buildDir, CorpusFile)
	// The id is the content's hash, so a corpus already at final is
	// this one, kept from an earlier publish; rolling back to it only
	// moves LATEST.
	_, err = os.Stat(final)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Rename(incoming, final); err != nil {
			return Report{}, err
		}
		incoming = ""
		// The copy's data was synced by copyIn; these make its name in
		// buildDir, and buildDir's in dir, durable before LATEST is.
		if err := syncDir(buildDir); err != nil {
			return Report{}, err
		}
		if err := syncDir(dir); err != nil {
			return Report{}, err
		}
	case err != nil:
		return Report{}, err
	default:
		if err := discard(); err != nil {
			return Report{}, err
		}
	}

	if err := writeLatest(dir, report.BuildID); err != nil {
		return Report{}, err
	}
	report.Published = true
	return report, nil
}

// Latest returns the id of the build published in dir and the path of
// its corpus. When nothing has been published the error wraps
// fs.ErrNotExist.
func Latest(dir string) (id, path string, err error) {
	data, err := os.ReadFile(filepath.Join(dir, LatestFile))
	if err != nil {
		return "", "", err
	}
	id = strings.TrimSpace(string(data))
	if !idPattern.MatchString(id) {
		return "", "", fmt.Errorf("%s: %w %q", filepath.Join(dir, LatestFile), errBadID, id)
	}
	return id, filepath.Join(dir, id, CorpusFile), nil
}

// Prune removes builds from dir until keep are left: the published
// one, which is never removed, and the newest others. Newest is by the
// as-of date in the id, then by when the build's corpus was written,
// which is when it was first published. Only directories named like an
// id are considered; nothing else in dir is touched. It returns the ids
// it removed, oldest first, including on an error, when they are the
// ones removed before it.
//
// keep must be at least 1. Prune refuses to run when LATEST cannot be
// read, since it could not tell which build is published, and returns
// ErrLocked if a Publish or another Prune holds the directory.
func Prune(ctx context.Context, dir string, keep int) (removed []string, err error) {
	if keep < 1 {
		return nil, fmt.Errorf("keep %d builds: at least the published one must be kept", keep)
	}
	unlock, err := lock(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	published, _, err := Latest(dir)
	if err != nil {
		return nil, err
	}

	type build struct {
		id      string
		written time.Time
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var others []build
	for _, e := range entries {
		if !e.IsDir() || !idPattern.MatchString(e.Name()) || e.Name() == published {
			continue
		}
		b := build{id: e.Name()}
		// A directory without its corpus is a prune or publish that
		// stopped half way; the zero time ranks it oldest.
		info, err := os.Stat(filepath.Join(dir, b.id, CorpusFile))
		switch {
		case err == nil:
			b.written = info.ModTime()
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
		others = append(others, b)
	}
	// Newest first. The id starts with the date as YYYYMMDD, so
	// comparing the first eight bytes compares dates.
	slices.SortFunc(others, func(a, b build) int {
		return cmp.Or(
			strings.Compare(b.id[:8], a.id[:8]),
			b.written.Compare(a.written),
			strings.Compare(b.id, a.id),
		)
	})

	doomed := others[min(keep-1, len(others)):]
	for _, d := range slices.Backward(doomed) {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if err := os.RemoveAll(filepath.Join(dir, d.id)); err != nil {
			return removed, err
		}
		removed = append(removed, d.id)
	}
	return removed, nil
}

// validate rejects thresholds no gate could use.
func (t Thresholds) validate() error {
	// Written as a negated range check so NaN fails it too.
	if !(t.MaxCountChange >= 0) {
		return fmt.Errorf("max count change %v is negative", t.MaxCountChange)
	}
	return nil
}

// summary is what the gate knows about a corpus after reading it once.
type summary struct {
	generatedAt time.Time
	entries     int
	hash        []byte
	// firsts holds the first character of every query.
	firsts map[string]struct{}
}

// id is the build id the corpus is published under.
func (s summary) id() string {
	return s.generatedAt.Format("20060102") + "-" + hex.EncodeToString(s.hash)[:12]
}

// copyIn copies candidate to a temporary file in dir, validating and
// summarizing it on the way, and returns that file's path. The path is
// returned even on failure, once the file exists, so the caller can
// remove it.
func copyIn(ctx context.Context, candidate, dir string) (path string, s summary, err error) {
	src, err := os.Open(candidate)
	if err != nil {
		return "", summary{}, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = src.Close() }()

	dst, err := os.CreateTemp(dir, ".incoming-*.tmp")
	if err != nil {
		return "", summary{}, err
	}
	path = dst.Name()
	if err := dst.Chmod(publishedMode); err != nil {
		return path, summary{}, err
	}
	// A dropped Close on a writer is a lost write, so its error is
	// reported unless something earlier already failed.
	defer func() {
		if closeErr := dst.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	s, err = scan(ctx, io.TeeReader(src, dst))
	if err != nil {
		return path, summary{}, fmt.Errorf("%s: %w", candidate, err)
	}
	// The copy becomes a published build; it must be on disk before
	// LATEST can name it.
	if err := dst.Sync(); err != nil {
		return path, summary{}, err
	}
	return path, s, nil
}

// scanFile summarizes the corpus at path.
func scanFile(ctx context.Context, path string) (summary, error) {
	f, err := os.Open(path)
	if err != nil {
		return summary{}, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	s, err := scan(ctx, f)
	if err != nil {
		return summary{}, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// scan reads a whole corpus from r, checking every line, and returns
// its summary. It reads r to the end on success, which is what lets a
// caller tee r into a copy.
func scan(ctx context.Context, r io.Reader) (summary, error) {
	h := sha256.New()
	scanner := bufio.NewScanner(io.TeeReader(r, h))
	scanner.Buffer(make([]byte, 0, 64*1024), maxLine)

	s := summary{firsts: make(map[string]struct{})}
	var (
		lineNo     int
		headerSeen bool
		prev       string
	)
	for scanner.Scan() {
		lineNo++
		if lineNo%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return summary{}, err
			}
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		if !headerSeen {
			at, err := parseHeader(line)
			if err != nil {
				return summary{}, fmt.Errorf("line %d: %w", lineNo, err)
			}
			s.generatedAt, headerSeen = at, true
			continue
		}

		var e popularity.Entry
		if err := json.Unmarshal(line, &e); err != nil {
			return summary{}, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if err := checkEntry(e, prev, s.entries > 0); err != nil {
			return summary{}, fmt.Errorf("line %d: %w", lineNo, err)
		}
		prev = e.Query
		s.entries++
		// json.Unmarshal replaces invalid UTF-8 with U+FFFD, so the
		// first rune decodes to a whole character.
		_, size := utf8.DecodeRuneInString(e.Query)
		s.firsts[e.Query[:size]] = struct{}{}
	}
	if err := scanner.Err(); err != nil {
		return summary{}, err
	}
	if !headerSeen {
		return summary{}, errNoHeader
	}
	if s.entries == 0 {
		return summary{}, errEmpty
	}
	s.hash = h.Sum(nil)
	return s, ctx.Err()
}

// parseHeader decodes a corpus header and returns its generated_at.
func parseHeader(line []byte) (time.Time, error) {
	var h popularity.Header
	if err := json.Unmarshal(line, &h); err != nil {
		return time.Time{}, err
	}
	if h.Format != popularityFormat {
		return time.Time{}, fmt.Errorf("%w: format is %q", errNoHeader, h.Format)
	}
	at, err := time.Parse(time.RFC3339, h.GeneratedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %q", errNoGeneratedAt, h.GeneratedAt)
	}
	// Kept in the header's own offset: the id carries the as-of date
	// the writer meant, and converting to UTC would move a positive
	// offset's midnight to the day before.
	return at, nil
}

// checkEntry reports why e cannot follow prev in a published corpus.
func checkEntry(e popularity.Entry, prev string, started bool) error {
	switch {
	case e.Query == "":
		return errNoQuery
	case e.Query != suggest.Normalize(e.Query):
		return fmt.Errorf("%w: %q", errNotNormalized, e.Query)
	case started && e.Query <= prev:
		return fmt.Errorf("%w: %q after %q", errOutOfOrder, e.Query, prev)
	case math.IsNaN(e.Score) || math.IsInf(e.Score, 0) || e.Score < 0:
		return fmt.Errorf("%w: %v for %q", errBadScore, e.Score, e.Query)
	}
	return nil
}

// compare measures cand against prev and lists the checks it fails.
func compare(prev, cand summary, th Thresholds) (Comparison, []Failure) {
	c := Comparison{
		PreviousEntries: prev.entries,
		CountChange:     float64(cand.entries-prev.entries) / float64(prev.entries),
	}
	for first := range prev.firsts {
		if _, ok := cand.firsts[first]; !ok {
			c.Vanished = append(c.Vanished, first)
		}
	}
	slices.Sort(c.Vanished)

	var failures []Failure
	if math.Abs(c.CountChange) > th.MaxCountChange {
		failures = append(failures, Failure{CheckCount, fmt.Sprintf(
			"entries went from %d to %d (%+.1f%%), more than the %.1f%% allowed",
			prev.entries, cand.entries, 100*c.CountChange, 100*th.MaxCountChange)})
	}
	if len(c.Vanished) > 0 {
		failures = append(failures, Failure{CheckVanished, fmt.Sprintf(
			"no query begins with %q any more", c.Vanished)})
	}
	return c, failures
}

// writeLatest makes id the published build, replacing LATEST by rename
// so a reader sees the old id or the new one.
func writeLatest(dir, id string) (err error) {
	f, err := os.CreateTemp(dir, ".latest-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if rmErr := os.Remove(tmp); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && err == nil {
			err = rmErr
		}
	}()

	if err := f.Chmod(publishedMode); err != nil {
		// The chmod error is the one to report; the file is removed.
		_ = f.Close()
		return err
	}

	if _, err := f.WriteString(id + "\n"); err != nil {
		// The write error is the one to report; the file is removed.
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		// As above.
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, LatestFile)); err != nil {
		return err
	}
	return syncDir(dir)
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
