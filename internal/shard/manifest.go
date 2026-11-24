package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"

	"instant-suggest/internal/popularity"
)

// ManifestFile is the name Plan gives the manifest inside its output
// directory, and ShortPrefixFile the name it gives the short-prefix
// table.
const (
	ManifestFile    = "manifest.json"
	ShortPrefixFile = "short-prefix.json"
)

var errNotSeekable = errors.New("file system cannot read part of a file: its files do not implement io.Seeker")

// Span is a run of whole lines of the corpus: Length bytes from Offset.
type Span struct {
	Offset int64 `json:"offset"`
	Length int64 `json:"length"`
}

// end is the offset just past the span.
func (s Span) end() int64 { return s.Offset + s.Length }

// Part is one shard's share of the corpus.
type Part struct {
	// Spans are where the shard's entries lie in the corpus, ascending,
	// one per table range the shard owns that holds any entries.
	Spans []Span `json:"spans"`
	// Entries is how many entries they hold between them.
	Entries int `json:"entries"`
}

// Manifest is what Plan writes for one build and one table: the table,
// where each shard's entries lie in the build's corpus, and the
// short-prefix table, under the build's id. It is the unit a rollout
// moves — a router switches to a manifest only once every shard in it
// is serving that build.
//
// Corpus and ShortPrefix are names inside the builds directory the
// manifest was read from, slash-separated as an fs.FS rooted there
// opens them, so the same manifest reads from a mounted directory or
// from any other store holding the same names.
type Manifest struct {
	BuildID string `json:"build_id"`
	// GeneratedAt is copied from the corpus header, so the manifest
	// says which offline build its scores came from.
	GeneratedAt string `json:"generated_at"`
	Table
	// Corpus is the name of the corpus every shard reads its spans of.
	Corpus string `json:"corpus"`
	// Parts is each shard's share of the corpus, keyed by shard.
	Parts map[ID]Part `json:"shards"`
	// ShortPrefix is the name of the short-prefix table.
	ShortPrefix string `json:"short_prefix"`
}

// Validate reports the first inconsistency in m: a missing build id, an
// invalid table, a name that is not a valid fs.FS path, a shard of the
// table with no part or a part for a shard outside it, or spans that
// are empty, overlapping or out of order.
func (m *Manifest) Validate() error {
	if m.BuildID == "" {
		return errors.New("manifest has no build id")
	}
	if err := m.Table.Validate(); err != nil {
		return err
	}
	if !fs.ValidPath(m.Corpus) || m.Corpus == "." {
		return fmt.Errorf("manifest corpus %q is not a name inside the builds directory", m.Corpus)
	}
	if !fs.ValidPath(m.ShortPrefix) || m.ShortPrefix == "." {
		return fmt.Errorf("manifest short-prefix table %q is not a name inside the builds directory", m.ShortPrefix)
	}
	shards := m.Shards()
	for _, id := range shards {
		part, ok := m.Parts[id]
		if !ok {
			return fmt.Errorf("shard %s is in the table but has no part", id)
		}
		if err := part.validate(); err != nil {
			return fmt.Errorf("shard %s: %w", id, err)
		}
	}
	if len(m.Parts) != len(shards) {
		for id := range m.Parts {
			if len(m.RangesOf(id)) == 0 {
				return fmt.Errorf("shard %s has a part but is not in table version %d", id, m.Version)
			}
		}
	}
	return nil
}

// validate checks that p's spans are non-empty, ascending and disjoint,
// and that it holds entries exactly when it has spans.
func (p Part) validate() error {
	if p.Entries < 0 || (p.Entries == 0) != (len(p.Spans) == 0) {
		return fmt.Errorf("%d entries in %d spans", p.Entries, len(p.Spans))
	}
	var prevEnd int64
	for i, s := range p.Spans {
		if s.Offset < 0 || s.Length <= 0 || s.end() < s.Offset {
			return fmt.Errorf("span %d at %d of %d bytes is empty or out of bounds", i, s.Offset, s.Length)
		}
		if s.Offset < prevEnd {
			return fmt.Errorf("span %d at %d overlaps or precedes the span before it", i, s.Offset)
		}
		prevEnd = s.end()
	}
	return nil
}

// Entries returns an iterator over shard id's entries: its spans of the
// corpus, read from fsys in order. fsys is the builds directory the
// manifest names its files in, and its files must implement io.Seeker
// to be read from an offset, as an os.Root's do; a store reached over
// the network implements Seek by starting a ranged read there.
//
// Every span is checked against the corpus's size before anything is
// decoded, so a manifest for another corpus fails before any entry is
// yielded. The first failure ends the iteration, as popularity.All's
// does. The entries are not checked against the table; wrap the result
// in Table.Assert for that.
func (m *Manifest) Entries(fsys fs.FS, id ID) iter.Seq2[popularity.Entry, error] {
	return func(yield func(popularity.Entry, error) bool) {
		if len(m.RangesOf(id)) == 0 {
			yield(popularity.Entry{}, fmt.Errorf("shard %s: not in table version %d", id, m.Version))
			return
		}
		f, err := fsys.Open(m.Corpus)
		if err != nil {
			yield(popularity.Entry{}, err)
			return
		}
		// Opened read-only, so a failed Close loses nothing.
		defer func() { _ = f.Close() }()

		seeker, ok := f.(io.Seeker)
		if !ok {
			yield(popularity.Entry{}, fmt.Errorf("%s: %w", m.Corpus, errNotSeekable))
			return
		}
		info, err := f.Stat()
		if err != nil {
			yield(popularity.Entry{}, err)
			return
		}
		spans := m.Parts[id].Spans
		for _, s := range spans {
			if s.end() > info.Size() {
				yield(popularity.Entry{}, fmt.Errorf("shard %s: span [%d, %d) runs past the end of %s at %d bytes",
					id, s.Offset, s.end(), m.Corpus, info.Size()))
				return
			}
		}

		for _, s := range spans {
			if _, err := seeker.Seek(s.Offset, io.SeekStart); err != nil {
				yield(popularity.Entry{}, fmt.Errorf("%s: seek to %d: %w", m.Corpus, s.Offset, err))
				return
			}
			name := fmt.Sprintf("%s[%d:%d]", m.Corpus, s.Offset, s.end())
			for entry, err := range popularity.Decode(io.LimitReader(f, s.Length), name) {
				if !yield(entry, err) || err != nil {
					return
				}
			}
		}
	}
}

// ReadManifest decodes and validates the manifest called name in fsys,
// the builds directory.
func ReadManifest(fsys fs.FS, name string) (*Manifest, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := m.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &m, nil
}
