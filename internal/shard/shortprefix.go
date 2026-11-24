package shard

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"unicode/utf8"

	"instant-suggest/internal/index"
	"instant-suggest/internal/suggest"
)

// ShortPrefix holds the top-K over the whole corpus for every prefix up
// to Depth bytes long. A prefix shorter than the table's depth may span
// shards, so the router answers those from here instead of asking
// several shards and merging; because the prefixes that span shards are
// also the most-typed ones, the same table is the hot-prefix cache.
//
// It is built by Plan from the same pass that locates the shards' spans,
// so it can never disagree with them. Reads are safe for concurrent
// use once building is done.
type ShortPrefix struct {
	depth    int
	k        int
	prefixes map[string][]index.Ranked
}

// NewShortPrefix returns an empty table for prefixes up to depth bytes
// long, keeping the best k completions of each.
func NewShortPrefix(depth, k int) *ShortPrefix {
	return &ShortPrefix{depth: depth, k: max(k, 1), prefixes: make(map[string][]index.Ranked)}
}

// Depth is the longest prefix the table answers.
func (p *ShortPrefix) Depth() int { return p.depth }

// Add ranks key, already normalized, into every prefix of it the table
// covers. A key added twice takes the later score, as the tree does.
func (p *ShortPrefix) Add(key string, score float64) {
	cand := index.Ranked{Key: key, Score: score}
	for n := 0; n <= min(p.depth, len(key)); n++ {
		prefix := key[:n]
		// A byte-wise cut can land inside a multi-byte character. No
		// request can ask for such a prefix, and it would not survive
		// JSON, so it is not kept.
		if !utf8.ValidString(prefix) {
			continue
		}
		p.prefixes[prefix] = index.MergeTopK(p.prefixes[prefix], cand, p.k)
	}
}

// TopK returns the best k completions of prefix, already normalized,
// and whether the table covers a prefix of that length at all. A
// covered prefix with no completions returns an empty result and true.
// The result is a fresh slice the caller owns.
func (p *ShortPrefix) TopK(prefix string, k int) ([]suggest.Completion, bool) {
	if len(prefix) > p.depth {
		return nil, false
	}
	ranked := p.prefixes[prefix]
	if k > len(ranked) {
		k = len(ranked)
	}
	if k <= 0 {
		return nil, true
	}
	out := make([]suggest.Completion, k)
	for i, r := range ranked[:k] {
		out[i] = suggest.Completion{Query: r.Key, Score: r.Score}
	}
	return out, true
}

// shortPrefixFile is the on-disk form of a ShortPrefix.
type shortPrefixFile struct {
	Depth    int                             `json:"depth"`
	K        int                             `json:"k"`
	Prefixes map[string][]suggest.Completion `json:"prefixes"`
}

// MarshalJSON encodes the table with each list in the same shape a
// suggest response uses.
func (p *ShortPrefix) MarshalJSON() ([]byte, error) {
	out := shortPrefixFile{Depth: p.depth, K: p.k, Prefixes: make(map[string][]suggest.Completion, len(p.prefixes))}
	for prefix, ranked := range p.prefixes {
		list := make([]suggest.Completion, len(ranked))
		for i, r := range ranked {
			list[i] = suggest.Completion{Query: r.Key, Score: r.Score}
		}
		out.Prefixes[prefix] = list
	}
	return json.Marshal(out)
}

// UnmarshalJSON decodes what MarshalJSON wrote. Each list is re-ranked
// through the tree's rule rather than trusted, so a hand-edited file
// cannot serve a list in the wrong order.
func (p *ShortPrefix) UnmarshalJSON(data []byte) error {
	var in shortPrefixFile
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	if in.Depth < 0 || in.K < 1 {
		return fmt.Errorf("short-prefix table has depth %d and k %d", in.Depth, in.K)
	}
	p.depth, p.k = in.Depth, in.K
	p.prefixes = make(map[string][]index.Ranked, len(in.Prefixes))
	for prefix, list := range in.Prefixes {
		if len(prefix) > in.Depth {
			return fmt.Errorf("short-prefix table holds %q, longer than its depth %d", prefix, in.Depth)
		}
		var ranked []index.Ranked
		for _, c := range list {
			ranked = index.MergeTopK(ranked, index.Ranked{Key: c.Query, Score: c.Score}, in.K)
		}
		p.prefixes[prefix] = slices.Clip(ranked)
	}
	return nil
}

// ReadShortPrefix decodes the table called name in fsys, the builds
// directory a manifest's ShortPrefix is named in.
func ReadShortPrefix(fsys fs.FS, name string) (*ShortPrefix, error) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	var p ShortPrefix
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &p, nil
}
