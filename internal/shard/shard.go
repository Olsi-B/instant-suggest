// Package shard partitions the index's key space into ranges, one per
// shard, and locates each range in a published corpus.
//
// A shard owns a contiguous, half-open range of normalized keys, and the
// subtree under a prefix depends only on the keys that start with it, so
// a tree built from a shard's slice of the corpus answers every prefix
// in its range exactly as the whole tree would. A published corpus is
// sorted by normalized key, so each range is one run of whole lines in
// it: a shard reads its byte spans of the one corpus rather than a copy
// cut for it. The boundary table that assigns ranges to shards is
// versioned and travels with those spans in a manifest, so a router, a
// shard and the bytes it loads can be checked against each other.
//
// Ranges compare the normalized form of a query — see suggest.Normalize
// — never the raw string. Routing on the raw string would send "Car"
// (which sorts before "a") to a different shard than "car".
package shard

import (
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"sort"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

// ID names one shard. A shard may own more than one range.
type ID string

// Range is a half-open range [Lo, Hi) of normalized keys, compared
// bytewise. An empty Hi means the range is unbounded above; an empty Lo
// starts at the beginning of the key space.
type Range struct {
	Lo string `json:"lo"`
	Hi string `json:"hi"`
}

// Contains reports whether key, already normalized, falls in r.
func (r Range) Contains(key string) bool {
	return key >= r.Lo && (r.Hi == "" || key < r.Hi)
}

// String renders r as [lo, hi), with an unbounded end left empty.
func (r Range) String() string {
	return fmt.Sprintf("[%q, %q)", r.Lo, r.Hi)
}

// OutOfRangeError reports an entry that the boundary table gives to a
// different shard than the one loading it. It is what a mis-mounted
// volume or a stale boundary table looks like at load time.
type OutOfRangeError struct {
	Query string
	// Shard is the one loading; Owner is the one the table names.
	Shard, Owner ID
}

func (e *OutOfRangeError) Error() string {
	return fmt.Sprintf("entry %q belongs to shard %s, not %s", e.Query, e.Owner, e.Shard)
}

// Assignment gives one range to one shard.
type Assignment struct {
	Range
	Shard ID `json:"shard"`
}

// Table is a versioned boundary table: the ranges that partition the
// key space, in ascending order, and the shard each belongs to.
//
// A valid table covers the whole key space with no gaps or overlaps:
// the first range starts at "", each range ends where the next begins,
// and the last is unbounded. Validate checks this, and every other
// method assumes it.
type Table struct {
	Version int          `json:"table_version"`
	Ranges  []Assignment `json:"ranges"`
}

// Validate reports the first way t fails to be a partition of the key
// space, or nil if it is one.
func (t Table) Validate() error {
	if t.Version < 1 {
		return fmt.Errorf("table version %d: must be at least 1", t.Version)
	}
	if len(t.Ranges) == 0 {
		return errors.New("table has no ranges")
	}
	if first := t.Ranges[0]; first.Lo != "" {
		return fmt.Errorf("first range %s does not start at the beginning of the key space", first.Range)
	}
	for i, a := range t.Ranges {
		if a.Shard == "" {
			return fmt.Errorf("range %s has no shard", a.Range)
		}
		last := i == len(t.Ranges)-1
		switch {
		case last && a.Hi != "":
			return fmt.Errorf("last range %s is bounded, leaving keys from %q uncovered", a.Range, a.Hi)
		case !last && a.Hi == "":
			return fmt.Errorf("range %s is unbounded but is not last", a.Range)
		case !last && a.Hi <= a.Lo:
			return fmt.Errorf("range %s is empty", a.Range)
		case !last && t.Ranges[i+1].Lo != a.Hi:
			return fmt.Errorf("range %s does not end where %s begins", a.Range, t.Ranges[i+1].Range)
		}
	}
	return nil
}

// ShardFor returns the shard owning key, which must already be
// normalized. It is a binary search over the ranges.
func (t Table) ShardFor(key string) ID {
	return t.Ranges[t.rangeIndex(key)].Shard
}

// rangeIndex returns the index in t.Ranges of the range holding key,
// which must already be normalized.
func (t Table) rangeIndex(key string) int {
	// The ranges are sorted by Lo, so the owner is the last range whose
	// Lo is not above key.
	return sort.Search(len(t.Ranges), func(i int) bool { return t.Ranges[i].Lo > key }) - 1
}

// RangesOf returns the ranges owned by id, in table order. It is empty
// for a shard the table does not name.
func (t Table) RangesOf(id ID) []Range {
	var owned []Range
	for _, a := range t.Ranges {
		if a.Shard == id {
			owned = append(owned, a.Range)
		}
	}
	return owned
}

// Assert yields the entries of seq unchanged, ending the iteration with
// an *OutOfRangeError at the first entry whose normalized key the table
// gives to a shard other than id. It is a check, not a filter: a
// shard's files are supposed to hold exactly what the table gives it,
// and an entry that is not means the process was started with the
// wrong files or the wrong table, so nothing should be served from the
// load.
func (t Table) Assert(id ID, seq iter.Seq2[popularity.Entry, error]) iter.Seq2[popularity.Entry, error] {
	return func(yield func(popularity.Entry, error) bool) {
		for entry, err := range seq {
			if err != nil {
				yield(entry, err)
				return
			}
			if owner := t.ShardFor(suggest.Normalize(entry.Query)); owner != id {
				yield(popularity.Entry{}, &OutOfRangeError{Query: entry.Query, Shard: id, Owner: owner})
				return
			}
			if !yield(entry, nil) {
				return
			}
		}
	}
}

// Depth is the length of the longest boundary in t. A prefix shorter
// than it may span more than one shard; a prefix at least that long is
// always owned by exactly one, because no boundary can fall strictly
// inside it.
func (t Table) Depth() int {
	depth := 0
	for _, a := range t.Ranges {
		depth = max(depth, len(a.Lo))
	}
	return depth
}

// Shards returns the distinct shard IDs in t, in order of first
// appearance.
func (t Table) Shards() []ID {
	var ids []ID
	seen := make(map[ID]struct{})
	for _, a := range t.Ranges {
		if _, ok := seen[a.Shard]; ok {
			continue
		}
		seen[a.Shard] = struct{}{}
		ids = append(ids, a.Shard)
	}
	return ids
}

// ReadTable decodes and validates the boundary table at path.
func ReadTable(path string) (Table, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Table{}, err
	}
	var t Table
	if err := json.Unmarshal(data, &t); err != nil {
		return Table{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := t.Validate(); err != nil {
		return Table{}, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}
