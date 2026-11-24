package shard

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"instant-suggest/internal/release"
	"instant-suggest/internal/suggest"
)

const (
	// cancelEvery is how many lines pass between checks for
	// cancellation: often enough to stop promptly, rare enough not to
	// show up next to the work it guards.
	cancelEvery = 4096

	// writtenMode is what the manifest and short-prefix table are
	// readable with. CreateTemp makes files owner-only, which would
	// hide them from a server running as another user.
	writtenMode = 0o644
)

// ErrTableChanged is returned by Plan when its output directory already
// holds a manifest for a different table under the same version. Shards
// already running from that manifest would be replaced by ones cut
// differently under the same version, which the router's version check
// exists to catch; give the new table a new version instead.
var ErrTableChanged = errors.New("a different table was already planned under this version")

// PlanOptions configures Plan. Table, Dir, Corpus, OutDir and BuildID
// are required.
type PlanOptions struct {
	// Table is the boundary table to locate the shards by. It is
	// validated before anything is read.
	Table Table

	// Dir is the builds directory the corpus is read from and the plan
	// written into.
	Dir string

	// Corpus is the published corpus's name inside Dir, slash-separated
	// as an fs.FS rooted at Dir opens it. It is recorded in the
	// manifest as given.
	Corpus string

	// OutDir is the directory inside Dir, named as Corpus is, that
	// receives the manifest and the short-prefix table. It is created if
	// missing.
	OutDir string

	// BuildID names the build in the manifest.
	BuildID string

	// Depth is how long a prefix the short-prefix table answers. Zero
	// means the table's depth, or 1 if the table has only a single
	// range, so single characters are always served without a shard
	// round trip. Negative is an error.
	Depth int

	// K is how many completions the short-prefix table keeps per
	// prefix. Zero means suggest.MaxK.
	K int
}

// PlanResult reports what a Plan did.
type PlanResult struct {
	// Entries is how many corpus entries were located.
	Entries int
	// PerShard is how many each shard holds.
	PerShard map[ID]int
	// Manifest is the manifest's name inside the builds directory: what
	// a shard and the router are started with.
	Manifest string
}

// PlanDir returns the name of the directory, beside a build's corpus,
// that a plan of t with short-prefix depth is written to:
// shards-v<table version>-d<depth>. A zero depth is resolved as Plan
// resolves it, so the name always carries the depth the short-prefix
// table is planned with, and plans that differ in either have different
// names. depth must not be negative.
func PlanDir(t Table, depth int) string {
	return fmt.Sprintf("shards-v%d-d%d", t.Version, resolveDepth(t, depth))
}

// resolveDepth is depth, or the default PlanOptions.Depth documents
// when it is zero.
func resolveDepth(t Table, depth int) int {
	if depth == 0 {
		return max(t.Depth(), 1)
	}
	return depth
}

// Plan reads a published corpus once and writes, into opts.OutDir, a
// manifest giving the byte spans of every shard's entries in it and the
// short-prefix table the router answers short prefixes from. No entry
// is copied: each shard reads its spans of the one corpus.
//
// It relies on what the release gate guarantees of a published corpus:
// a header line, then entries whose queries are normalized and strictly
// ascending byte-wise. Each table range is then one run of whole lines.
// Every line is checked by a release.Validator, the gate's own rules,
// and Plan fails on the first that breaks them rather than write spans
// that would not hold.
//
// The short-prefix table is written before the manifest, and each is
// written to a temporary name, synced and renamed, so a plan that fails
// or is cancelled leaves the previous manifest, or none. Planning the
// same table again rewrites the same bytes; a different table under a
// version already planned fails with ErrTableChanged. Plan does not see
// the depth in opts.OutDir's name: a caller naming it with PlanDir gets
// a directory of its own for every depth, so a replan at another depth
// cannot replace a short-prefix table a running router was started on.
//
// Plan does not lock Dir. A caller writing into a published build's
// directory holds release.Lock, so a prune cannot remove it part-way.
func Plan(ctx context.Context, opts PlanOptions) (PlanResult, error) {
	if err := opts.Table.Validate(); err != nil {
		return PlanResult{}, fmt.Errorf("boundary table: %w", err)
	}
	switch {
	case opts.Dir == "":
		return PlanResult{}, errors.New("no builds directory")
	case !fs.ValidPath(opts.Corpus) || opts.Corpus == ".":
		return PlanResult{}, fmt.Errorf("corpus %q is not a name inside the builds directory", opts.Corpus)
	case !fs.ValidPath(opts.OutDir) || opts.OutDir == ".":
		return PlanResult{}, fmt.Errorf("output directory %q is not a name inside the builds directory", opts.OutDir)
	case opts.BuildID == "":
		return PlanResult{}, errors.New("no build id")
	case opts.Depth < 0:
		return PlanResult{}, fmt.Errorf("short-prefix depth %d is negative", opts.Depth)
	}
	opts.Depth = resolveDepth(opts.Table, opts.Depth)
	if opts.K == 0 {
		opts.K = suggest.MaxK
	}

	outDir := filepath.Join(opts.Dir, filepath.FromSlash(opts.OutDir))
	if err := checkPlanned(filepath.Join(outDir, ManifestFile), opts.Table); err != nil {
		return PlanResult{}, err
	}

	corpusPath := filepath.Join(opts.Dir, filepath.FromSlash(opts.Corpus))
	f, err := os.Open(corpusPath)
	if err != nil {
		return PlanResult{}, err
	}
	// Opened read-only, so a failed Close loses nothing.
	defer func() { _ = f.Close() }()

	short := NewShortPrefix(opts.Depth, opts.K)
	loc := newLocator(opts.Table, short)
	if err := loc.read(ctx, f, opts.Corpus); err != nil {
		return PlanResult{}, err
	}

	manifest := Manifest{
		BuildID:     opts.BuildID,
		GeneratedAt: loc.check.Header().GeneratedAt,
		Table:       opts.Table,
		Corpus:      opts.Corpus,
		Parts:       loc.parts,
		ShortPrefix: path.Join(opts.OutDir, ShortPrefixFile),
	}
	if err := manifest.Validate(); err != nil {
		return PlanResult{}, fmt.Errorf("planned manifest: %w", err)
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return PlanResult{}, err
	}
	if err := writeJSON(outDir, ShortPrefixFile, short); err != nil {
		return PlanResult{}, fmt.Errorf("write short-prefix table: %w", err)
	}
	if err := writeJSON(outDir, ManifestFile, &manifest); err != nil {
		return PlanResult{}, fmt.Errorf("write manifest: %w", err)
	}
	// The renames, and outDir itself when MkdirAll made it, are durable
	// only once the directories holding them are synced.
	if err := syncDir(outDir); err != nil {
		return PlanResult{}, err
	}
	if err := syncDir(filepath.Dir(outDir)); err != nil {
		return PlanResult{}, err
	}

	result := PlanResult{
		Entries:  loc.entries,
		PerShard: make(map[ID]int, len(loc.parts)),
		Manifest: path.Join(opts.OutDir, ManifestFile),
	}
	for id, part := range loc.parts {
		result.PerShard[id] = part.Entries
	}
	return result, nil
}

// checkPlanned fails with ErrTableChanged if the manifest at path was
// planned with a table other than t. No manifest there is fine.
func checkPlanned(path string, t Table) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var prev Manifest
	if err := json.Unmarshal(data, &prev); err != nil {
		return fmt.Errorf("existing manifest %s: %w", path, err)
	}
	// Compared as written: a bound that is not valid UTF-8 is stored as
	// U+FFFD, so the table read back can differ from t in memory while
	// planning t again would write the same file.
	was, err := json.Marshal(prev.Table)
	if err != nil {
		return err
	}
	now, err := json.Marshal(t)
	if err != nil {
		return err
	}
	if !bytes.Equal(was, now) {
		return fmt.Errorf("%w: %s holds table version %d with %d ranges", ErrTableChanged, path, prev.Version, len(prev.Ranges))
	}
	return nil
}

// locator works out the spans of one corpus as its lines are read.
type locator struct {
	table Table
	short *ShortPrefix
	check release.Validator

	entries int
	parts   map[ID]Part

	// cur is the index of the table range the open span belongs to, or
	// -1 before the first entry.
	cur  int
	span Span
}

func newLocator(table Table, short *ShortPrefix) *locator {
	loc := &locator{table: table, short: short, parts: make(map[ID]Part), cur: -1}
	for _, id := range table.Shards() {
		loc.parts[id] = Part{Spans: []Span{}}
	}
	return loc
}

// read consumes the corpus from r, tracking every line's byte offsets
// exactly. name labels errors.
func (l *locator) read(ctx context.Context, r io.Reader, name string) error {
	br := bufio.NewReaderSize(r, release.MaxLine)
	var off int64
	for lineNo := 1; ; lineNo++ {
		if lineNo%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		line, readErr := br.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			return fmt.Errorf("%s:%d: line longer than %d bytes", name, lineNo, release.MaxLine)
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("%s: %w", name, readErr)
		}
		start := off
		off += int64(len(line))
		if err := l.line(start, off, line); err != nil {
			return fmt.Errorf("%s:%d: %w", name, lineNo, err)
		}
		if readErr != nil {
			break
		}
	}
	if err := l.check.Finish(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	l.closeSpan()
	return nil
}

// line takes the line occupying [start, end) of the corpus.
func (l *locator) line(start, end int64, raw []byte) error {
	e, ok, err := l.check.Line(raw)
	if err != nil || !ok {
		return err
	}
	key := e.Query

	// Keys ascend, and so do the ranges, so the range index only ever
	// grows: a change of range closes one span for good.
	if r := l.table.rangeIndex(key); r != l.cur {
		l.closeSpan()
		l.cur, l.span = r, Span{Offset: start}
	}
	l.span.Length = end - l.span.Offset
	l.short.Add(key, e.Score)
	l.entries++
	id := l.table.Ranges[l.cur].Shard
	part := l.parts[id]
	part.Entries++
	l.parts[id] = part
	return nil
}

// closeSpan gives the open span, if any, to its range's shard.
func (l *locator) closeSpan() {
	if l.cur < 0 {
		return
	}
	id := l.table.Ranges[l.cur].Shard
	part := l.parts[id]
	part.Spans = append(part.Spans, l.span)
	l.parts[id] = part
}

// writeJSON writes v as indented JSON to name in dir: to a temporary
// file first, synced and then renamed over name, so a reader sees the
// old file or the new one, never part of one.
func writeJSON(dir, name string, v any) (err error) {
	f, err := os.CreateTemp(dir, "."+name+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err == nil {
			return
		}
		// The write already failed; a temp file left behind is dot-named
		// and replaced by the next run, so its removal error adds nothing.
		_ = f.Close()
		_ = os.Remove(tmp)
	}()

	if err := f.Chmod(writtenMode); err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

// syncDir makes the entries of dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	if closeErr := d.Close(); syncErr == nil {
		syncErr = closeErr
	}
	return syncErr
}
