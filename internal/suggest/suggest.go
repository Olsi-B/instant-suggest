// Package suggest answers the service's one question: which popular
// queries complete a prefix. It indexes popularity entries in a ranked
// radix tree and returns the best completions by score.
//
// It also owns Normalize, the form of a query everything that stores,
// orders or routes one must agree on. It knows nothing of HTTP;
// internal/httpapi is the edge in front of it.
package suggest

import (
	"context"
	"iter"
	"strings"

	"instant-suggest/internal/index"
	"instant-suggest/internal/popularity"
)

// MaxK is the most completions TopK returns for a prefix. Each node
// of the index caches only this many, so a larger k cannot be served
// without rebuilding; a transport should clamp its request limit to it.
const MaxK = 10

// Completion is a single suggestion: the full query string and the
// popularity score it was ranked by.
type Completion struct {
	Query string  `json:"query"`
	Score float64 `json:"score"`
}

// Suggester answers prefix queries from a radix tree held in memory.
//
// The tree is built once at startup and never mutated afterwards, so
// concurrent requests read it without locking. A rebuild would build
// the next tree off to the side, then atomically replace the pointer
// readers follow, so no request ever sees a tree half built.
type Suggester struct {
	tree *index.RankedTree
}

// New indexes the given entries by query string, keyed on a
// lowercased form so lookups are case-insensitive. Each insert ranks
// the query into every prefix it belongs to, so the whole cost of
// ordering suggestions is paid here rather than per request.
//
// It requires the whole corpus in memory at once. NewFromSeq indexes
// the same thing from a stream.
func New(entries []popularity.Entry) *Suggester {
	s := newSuggester()
	for _, e := range entries {
		s.tree.Insert(Normalize(e.Query), e.Score)
	}
	return s
}

// NewFromSeq indexes entries as seq yields them, so nothing larger than
// one entry is held on top of the index being built. It is the way to
// index a corpus too large to hold as a slice; popularity.All is the
// matching reader.
//
// It stops at the first error seq yields and returns it, leaving the
// partly-built index to be collected.
func NewFromSeq(seq iter.Seq2[popularity.Entry, error]) (*Suggester, error) {
	s := newSuggester()
	for e, err := range seq {
		if err != nil {
			return nil, err
		}
		s.tree.Insert(Normalize(e.Query), e.Score)
	}
	return s, nil
}

func newSuggester() *Suggester {
	return &Suggester{tree: index.NewRankedTree(MaxK)}
}

// Len returns the number of indexed terms.
func (s *Suggester) Len() int {
	return s.tree.Len()
}

// Normalize returns the form of a query the index is keyed on: trimmed
// of surrounding space and lowercased. Every path into the index goes
// through it, and so must anything that decides where a key lives —
// the shard ranges compare this form, not the raw query.
func Normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// TopK returns the k highest-scoring terms starting with prefix,
// ordered by score descending and then by query for a stable result.
// It returns at most MaxK of them, whatever k is.
//
// The lookup is an in-memory walk that never blocks, so ctx is not
// consulted; it is part of the signature because the HTTP edge calls
// remote lookups through the same one.
func (s *Suggester) TopK(_ context.Context, prefix string, k int) []Completion {
	if k <= 0 {
		return nil
	}

	ranked := s.tree.TopK(Normalize(prefix), k)
	if len(ranked) == 0 {
		return nil
	}

	results := make([]Completion, len(ranked))
	for i, r := range ranked {
		results[i] = Completion{Query: r.Key, Score: r.Score}
	}
	return results
}
