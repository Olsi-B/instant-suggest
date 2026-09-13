package suggest

import (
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
// concurrent requests read it without locking. A rebuild would follow
// the design's swap approach: build the next tree off to the side, then
// atomically replace the pointer readers follow.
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
		s.tree.Insert(normalize(e.Query), e.Score)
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
		s.tree.Insert(normalize(e.Query), e.Score)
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

func normalize(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// TopK returns the k highest-scoring terms starting with prefix,
// ordered by score descending and then by query for a stable result.
// It returns at most MaxK of them, whatever k is.
func (s *Suggester) TopK(prefix string, k int) []Completion {
	if k <= 0 {
		return nil
	}

	ranked := s.tree.TopK(normalize(prefix), k)
	if len(ranked) == 0 {
		return nil
	}

	results := make([]Completion, len(ranked))
	for i, r := range ranked {
		results[i] = Completion{Query: r.Key, Score: r.Score}
	}
	return results
}
