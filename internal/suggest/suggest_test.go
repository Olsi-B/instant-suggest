package suggest

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"instant-suggest/internal/popularity"
)

// buildsDir is the builds directory `make corpus` publishes into,
// relative to this package. Benchmarking against a real build is the
// point: a synthetic key set would not reproduce the branching factor
// that decides how big a subtree each prefix covers.
const buildsDir = "../../_build/builds"

// minBenchQueries is the smallest build benchSuggester benchmarks. The
// quick start publishes a handful of queries, against which the cases'
// prefixes do not match and the numbers would say nothing about the
// README's, which come from a 5-million-query build the repo does not
// ship. A build this size is large enough for those prefixes to match.
const minBenchQueries = 100_000

// benchSuggester indexes the build published in buildsDir, skipping the
// benchmark if it holds fewer than minBenchQueries queries. It reads
// LATEST itself rather than through release.Latest, because release
// imports this package.
func benchSuggester(b *testing.B) *Suggester {
	b.Helper()

	latest := filepath.Join(buildsDir, "LATEST")
	id, err := os.ReadFile(latest)
	if err != nil {
		b.Fatalf("ReadFile(%q) = %v, want no error; run make corpus to publish a build", latest, err)
	}
	corpus := filepath.Join(buildsDir, strings.TrimSpace(string(id)), "popularity.jsonl")

	b.Log("loading tree, it takes a while...")
	start := time.Now()
	s, err := NewFromSeq(popularity.All(corpus))
	if err != nil {
		b.Fatalf("NewFromSeq(All(%q)) = %v, want no error", corpus, err)
	}
	if n := s.Len(); n < minBenchQueries {
		b.Skipf("build %s has %d queries, fewer than the %d this benchmark needs; publish a larger build to reproduce the README's figures",
			strings.TrimSpace(string(id)), n, minBenchQueries)
	}
	b.Logf("tree loaded in %s", time.Since(start).String())
	return s
}

func testSuggester(t *testing.T, entries []popularity.Entry) *Suggester {
	t.Helper()

	s := New(entries)
	if got := s.Len(); got != len(entries) {
		t.Fatalf("Len() = %d after indexing %d entries, want %d", got, len(entries), len(entries))
	}
	return s
}

func TestTopK(t *testing.T) {
	t.Parallel()

	entries := []popularity.Entry{
		{Query: "car rental", Score: 98213},
		{Query: "cardigan", Score: 74110},
		{Query: "cards", Score: 51002},
		{Query: "care", Score: 33740},
		{Query: "cart", Score: 28115},
		{Query: "Cartoon", Score: 28115},
		{Query: "  dog  ", Score: 4200},
	}

	tests := map[string]struct {
		prefix string
		k      int
		want   []Completion
	}{
		"ranks completions by score, highest first": {
			prefix: "car",
			k:      3,
			want: []Completion{
				{Query: "car rental", Score: 98213},
				{Query: "cardigan", Score: 74110},
				{Query: "cards", Score: 51002},
			},
		},
		"equal scores are ordered by query": {
			prefix: "cart",
			k:      5,
			want: []Completion{
				{Query: "cart", Score: 28115},
				{Query: "cartoon", Score: 28115},
			},
		},
		"prefix is matched case-insensitively": {
			prefix: "CARD",
			k:      2,
			want: []Completion{
				{Query: "cardigan", Score: 74110},
				{Query: "cards", Score: 51002},
			},
		},
		"prefix is trimmed before matching": {
			prefix: "  care ",
			k:      2,
			want:   []Completion{{Query: "care", Score: 33740}},
		},
		"indexed queries are trimmed too": {
			prefix: "dog",
			k:      2,
			want:   []Completion{{Query: "dog", Score: 4200}},
		},
		"k larger than the number of matches returns them all": {
			prefix: "care",
			k:      10,
			want:   []Completion{{Query: "care", Score: 33740}},
		},
		"k of zero returns nothing": {
			prefix: "car",
			k:      0,
			want:   nil,
		},
		"negative k returns nothing": {
			prefix: "car",
			k:      -1,
			want:   nil,
		},
		"a prefix nothing completes returns nothing": {
			prefix: "zebra",
			k:      5,
			want:   nil,
		},
		"an empty prefix ranks the whole corpus": {
			prefix: "",
			k:      2,
			want: []Completion{
				{Query: "car rental", Score: 98213},
				{Query: "cardigan", Score: 74110},
			},
		},
	}

	s := testSuggester(t, entries)

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := s.TopK(t.Context(), tc.prefix, tc.k)
			if len(got) != len(tc.want) {
				t.Fatalf("TopK(%q, %d) = %v, want %v", tc.prefix, tc.k, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("TopK(%q, %d)[%d] = %v, want %v", tc.prefix, tc.k, i, got[i], tc.want[i])
				}
			}
		})
	}
}

// TestTopKCapsAtMaxK pins the consequence of ranking at insert time:
// each node caches only its best MaxK completions, so that is the most
// any request can get back however large a k it asks for. The handler
// clamps k to MaxK for the same reason.
func TestTopKCapsAtMaxK(t *testing.T) {
	t.Parallel()

	entries := make([]popularity.Entry, 0, MaxK*2)
	for i := range cap(entries) {
		entries = append(entries, popularity.Entry{
			Query: fmt.Sprintf("car %02d", i),
			Score: float64(i),
		})
	}

	s := testSuggester(t, entries)

	got := s.TopK(t.Context(), "car", len(entries))
	if len(got) != MaxK {
		t.Fatalf("len(TopK(%q, %d)) = %d, want %d", "car", len(entries), len(got), MaxK)
	}

	// The cap must keep the best completions, not an arbitrary MaxK.
	want := entries[len(entries)-1]
	if got[0].Query != want.Query || got[0].Score != want.Score {
		t.Errorf("TopK(%q, %d)[0] = %v, want %v", "car", len(entries), got[0], want)
	}
}

// seqOf yields entries the way popularity.All does, optionally ending
// with an error in place of the entries that would have followed.
func seqOf(entries []popularity.Entry, err error) iter.Seq2[popularity.Entry, error] {
	return func(yield func(popularity.Entry, error) bool) {
		for _, e := range entries {
			if !yield(e, nil) {
				return
			}
		}
		if err != nil {
			yield(popularity.Entry{}, err)
		}
	}
}

// TestNewFromSeqMatchesNew is the property that lets the streaming
// constructor replace the slice one: the same corpus must produce the
// same rankings whichever way it arrived.
func TestNewFromSeqMatchesNew(t *testing.T) {
	t.Parallel()

	entries := []popularity.Entry{
		{Query: "car rental", Score: 98213},
		{Query: "cardigan", Score: 74110},
		{Query: "cards", Score: 51002},
		{Query: "care", Score: 33740},
		{Query: "Cartoon", Score: 28115},
	}

	want := testSuggester(t, entries)

	got, err := NewFromSeq(seqOf(entries, nil))
	if err != nil {
		t.Fatalf("NewFromSeq(...) = %v, want no error", err)
	}
	if got.Len() != want.Len() {
		t.Fatalf("NewFromSeq(...).Len() = %d, want %d", got.Len(), want.Len())
	}

	for _, prefix := range []string{"", "c", "car", "card", "cart", "zzz"} {
		gotTop, wantTop := got.TopK(t.Context(), prefix, MaxK), want.TopK(t.Context(), prefix, MaxK)
		if len(gotTop) != len(wantTop) {
			t.Errorf("TopK(%q, %d) from a sequence = %v, from a slice = %v", prefix, MaxK, gotTop, wantTop)
			continue
		}
		for i := range gotTop {
			if gotTop[i] != wantTop[i] {
				t.Errorf("TopK(%q, %d)[%d] from a sequence = %v, from a slice = %v",
					prefix, MaxK, i, gotTop[i], wantTop[i])
			}
		}
	}
}

func TestNewFromSeqError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("corpus line 2: bad json")
	entries := []popularity.Entry{{Query: "car", Score: 1}}

	got, err := NewFromSeq(seqOf(entries, wantErr))
	if !errors.Is(err, wantErr) {
		t.Fatalf("NewFromSeq(...) error = %v, want %v", err, wantErr)
	}
	if got != nil {
		t.Errorf("NewFromSeq(...) = %v on error, want nil", got)
	}
}

// BenchmarkPrefixSearch measures the serving read path — TopK against a
// tree built once from the shipped corpus — over prefixes whose match
// counts span three orders of magnitude.
//
// Every node caches its own ranking, so the work is a walk of one step
// per edge of the prefix plus a copy of at most MaxK entries. The cases
// below differ enormously in how many queries complete them, and that
// is the point: the spread across them should now be flat, where the
// old whole-subtree scan and sort made it track the subtree size.
func BenchmarkPrefixSearch(b *testing.B) {
	s := benchSuggester(b)

	// A slice rather than a map so repeated runs emit the cases in the
	// same order, which is what benchstat needs to pair them up.
	cases := []struct {
		name    string
		prefix  string
		wantHit bool
	}{
		{"single byte widest fan-out", "b", true},
		{"multi-word stem", "how to ", true},
		{"mid-sized subtree", "car", true},
		{"narrow subtree", "carp", true},
		{"no match diverging at the root", "zqx", false},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			// A prefix that stopped matching as the corpus changed would
			// silently benchmark an early return instead of a lookup, so
			// confirm the shape of the result once, outside the loop.
			if got := len(s.TopK(b.Context(), tc.prefix, MaxK)) > 0; got != tc.wantHit {
				b.Fatalf("TopK(%q, %d) returned results = %v, want %v", tc.prefix, MaxK, got, tc.wantHit)
			}

			b.ReportAllocs()
			for b.Loop() {
				s.TopK(b.Context(), tc.prefix, MaxK)
			}
		})
	}
}
