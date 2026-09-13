package index

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"testing"
)

var rankedCorpus = []Ranked{
	{"car", 30},
	{"carpet", 90},
	{"cart", 50},
	{"cartoon", 50},
	{"cats", 70},
	{"dog", 10},
}

func newRankedCorpusTree(t *testing.T, k int) *RankedTree {
	t.Helper()

	tree := NewRankedTree(k)
	for _, r := range rankedCorpus {
		if !tree.Insert(r.Key, r.Score) {
			t.Fatalf("Insert(%q, %v) = false, want true", r.Key, r.Score)
		}
	}
	return tree
}

func TestNewRankedTree(t *testing.T) {
	t.Parallel()

	tests := map[string]struct{ k, wantLimit int }{
		"k below one is treated as one": {k: 0, wantLimit: 1},
		"negative k is treated as one":  {k: -3, wantLimit: 1},
		"k is kept as given":            {k: 3, wantLimit: 3},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tree := NewRankedTree(tc.k)
			if got := tree.Len(); got != 0 {
				t.Errorf("Len() = %d on a new tree, want 0", got)
			}
			if got := tree.TopK("anything", 5); got != nil {
				t.Errorf("TopK(%q, 5) = %v on a new tree, want nil", "anything", got)
			}

			// Asking for more than the tree caches must not exceed the
			// per-node limit, whatever k the constructor settled on.
			for i, r := range rankedCorpus {
				tree.Insert(r.Key, float64(len(rankedCorpus)-i))
			}
			if got := len(tree.TopK("", len(rankedCorpus))); got != tc.wantLimit {
				t.Errorf(`len(TopK("", %d)) = %d, want %d`, len(rankedCorpus), got, tc.wantLimit)
			}
		})
	}
}

func TestRankedTreeInsert(t *testing.T) {
	t.Parallel()

	type op struct {
		key     string
		score   float64
		wantNew bool
	}

	tests := map[string]struct {
		ops     []op
		wantLen int
		prefix  string
		want    []Ranked
	}{
		"single key": {
			ops:     []op{{"car", 1, true}},
			wantLen: 1,
			prefix:  "car",
			want:    []Ranked{{"car", 1}},
		},
		"empty string key ranks under the empty prefix": {
			ops:     []op{{"", 7, true}, {"car", 1, true}},
			wantLen: 2,
			prefix:  "",
			want:    []Ranked{{"", 7}, {"car", 1}},
		},
		"duplicate key reports not-new and is listed once": {
			ops:     []op{{"car", 1, true}, {"car", 9, false}},
			wantLen: 1,
			prefix:  "c",
			want:    []Ranked{{"car", 9}},
		},
		"new key fully consumes an existing edge and descends": {
			ops:     []op{{"car", 1, true}, {"cart", 2, true}},
			wantLen: 2,
			prefix:  "car",
			want:    []Ranked{{"cart", 2}, {"car", 1}},
		},
		"new key is a strict prefix of an existing edge": {
			ops:     []op{{"carpet", 1, true}, {"car", 2, true}},
			wantLen: 2,
			prefix:  "car",
			want:    []Ranked{{"car", 2}, {"carpet", 1}},
		},
		"keys diverge partway through an edge": {
			ops:     []op{{"car", 1, true}, {"cat", 2, true}},
			wantLen: 2,
			prefix:  "ca",
			want:    []Ranked{{"cat", 2}, {"car", 1}},
		},
		"disjoint keys create separate root edges": {
			ops:     []op{{"car", 1, true}, {"dog", 2, true}},
			wantLen: 2,
			prefix:  "",
			want:    []Ranked{{"dog", 2}, {"car", 1}},
		},
		"an interposed node inherits the ranking of the subtree it splits": {
			// "car" splits the "cartoon" edge, so the new node's list
			// has to come from the node hanging below it.
			ops:     []op{{"cartoon", 5, true}, {"cart", 3, true}, {"car", 1, true}},
			wantLen: 3,
			prefix:  "car",
			want:    []Ranked{{"cartoon", 5}, {"cart", 3}, {"car", 1}},
		},
		"equal scores are ordered by key": {
			ops:     []op{{"cart", 5, true}, {"car", 5, true}, {"cats", 5, true}},
			wantLen: 3,
			prefix:  "ca",
			want:    []Ranked{{"car", 5}, {"cart", 5}, {"cats", 5}},
		},
		"raising a score re-ranks it without duplicating it": {
			ops: []op{
				{"car", 1, true},
				{"cart", 2, true},
				{"car", 3, false},
			},
			wantLen: 2,
			prefix:  "c",
			want:    []Ranked{{"car", 3}, {"cart", 2}},
		},
		"multi-byte UTF-8 key": {
			ops:     []op{{"café", 1, true}, {"cafe", 2, true}},
			wantLen: 2,
			prefix:  "caf",
			want:    []Ranked{{"cafe", 2}, {"café", 1}},
		},
		"differently-cased keys are distinct": {
			ops:     []op{{"Car", 1, true}, {"car", 2, true}},
			wantLen: 2,
			prefix:  "",
			want:    []Ranked{{"car", 2}, {"Car", 1}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			tree := NewRankedTree(10)
			for _, o := range tc.ops {
				if got := tree.Insert(o.key, o.score); got != o.wantNew {
					t.Errorf("Insert(%q, %v) = %v, want %v", o.key, o.score, got, o.wantNew)
				}
			}

			if got := tree.Len(); got != tc.wantLen {
				t.Errorf("Len() = %d, want %d", got, tc.wantLen)
			}
			if got := tree.TopK(tc.prefix, 10); !equalRanked(got, tc.want) {
				t.Errorf("TopK(%q, 10) = %v, want %v", tc.prefix, got, tc.want)
			}
		})
	}
}

func TestRankedTreeTopK(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		prefix string
		k      int
		want   []Ranked
	}{
		"empty prefix ranks the whole tree": {
			prefix: "",
			k:      10,
			want: []Ranked{
				{"carpet", 90}, {"cats", 70}, {"cart", 50},
				{"cartoon", 50}, {"car", 30}, {"dog", 10},
			},
		},
		"prefix landing on a branch node": {
			prefix: "ca",
			k:      10,
			want: []Ranked{
				{"carpet", 90}, {"cats", 70}, {"cart", 50},
				{"cartoon", 50}, {"car", 30},
			},
		},
		"prefix landing on a node that holds a key of its own": {
			prefix: "car",
			k:      10,
			want: []Ranked{
				{"carpet", 90}, {"cart", 50}, {"cartoon", 50}, {"car", 30},
			},
		},
		"prefix landing partway inside an edge": {
			prefix: "carp",
			k:      10,
			want:   []Ranked{{"carpet", 90}},
		},
		"prefix equal to a full key with children": {
			prefix: "cart",
			k:      10,
			want:   []Ranked{{"cart", 50}, {"cartoon", 50}},
		},
		"k truncates to the best few": {
			prefix: "ca",
			k:      2,
			want:   []Ranked{{"carpet", 90}, {"cats", 70}},
		},
		"k of one returns only the best": {
			prefix: "",
			k:      1,
			want:   []Ranked{{"carpet", 90}},
		},
		"k larger than the number of matches returns them all": {
			prefix: "do",
			k:      50,
			want:   []Ranked{{"dog", 10}},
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
		"prefix with no matching first byte at the root": {
			prefix: "z",
			k:      10,
			want:   nil,
		},
		"prefix diverging partway through an edge": {
			prefix: "care",
			k:      10,
			want:   nil,
		},
		"prefix longer than any stored key": {
			prefix: "carpeting",
			k:      10,
			want:   nil,
		},
		"prefix one byte past a childless leaf": {
			prefix: "dogs",
			k:      10,
			want:   nil,
		},
		"case-sensitive: differently-cased prefix matches nothing": {
			prefix: "CAR",
			k:      10,
			want:   nil,
		},
	}

	tree := newRankedCorpusTree(t, 10)

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := tree.TopK(tc.prefix, tc.k); !equalRanked(got, tc.want) {
				t.Errorf("TopK(%q, %d) = %v, want %v", tc.prefix, tc.k, got, tc.want)
			}
		})
	}
}

// TestRankedTreeTopKCapsAtNodeLimit pins the trade the cached ranking
// makes: a node only remembers the best k it was built with, so a
// larger k at read time cannot produce more.
func TestRankedTreeTopKCapsAtNodeLimit(t *testing.T) {
	t.Parallel()

	tree := newRankedCorpusTree(t, 2)

	want := []Ranked{{"carpet", 90}, {"cats", 70}}
	if got := tree.TopK("", len(rankedCorpus)); !equalRanked(got, want) {
		t.Errorf(`TopK("", %d) = %v, want %v`, len(rankedCorpus), got, want)
	}
}

// TestRankedTreeTopKResultIsOwnedByCaller guards the shared-tree
// contract: readers must not be able to corrupt the cached ranking that
// every other reader sees.
func TestRankedTreeTopKResultIsOwnedByCaller(t *testing.T) {
	t.Parallel()

	tree := newRankedCorpusTree(t, 10)

	got := tree.TopK("car", 3)
	if len(got) != 3 {
		t.Fatalf(`len(TopK("car", 3)) = %d, want 3`, len(got))
	}
	got[0] = Ranked{Key: "clobbered", Score: -1}

	want := []Ranked{{"carpet", 90}, {"cart", 50}, {"cartoon", 50}}
	if again := tree.TopK("car", 3); !equalRanked(again, want) {
		t.Errorf(`TopK("car", 3) after mutating an earlier result = %v, want %v`, again, want)
	}
}

// FuzzRankedTreeTopK checks the invariant the whole structure exists
// for: the cached ranking at a node must equal what a brute-force scan
// and sort of the matching keys would produce.
func FuzzRankedTreeTopK(f *testing.F) {
	seeds := []string{
		"car\ncarpet\ncart\ncats\ndog",
		"a\nab\nabc\nb",
		"\ncar",
		"café\ncafe",
		"same\nsame\nsame",
		string([]byte{0xff, 0xfe, 0x00}) + "\nx",
	}
	for _, s := range seeds {
		f.Add(s, uint8(3))
	}

	f.Fuzz(func(t *testing.T, raw string, rawK uint8) {
		keys := strings.Split(raw, "\n")
		if len(keys) > 64 {
			t.Skip("input larger than this property needs")
		}

		k := int(rawK%8) + 1

		// Scores collide often on purpose, so the key tie-break and the
		// eviction boundary both get exercised.
		want := make(map[string]float64, len(keys))
		tree := NewRankedTree(k)
		for _, key := range keys {
			score := scoreOf(key)
			wasNew := tree.Insert(key, score)
			_, existed := want[key]
			if wasNew == existed {
				t.Fatalf("Insert(%q, %v) = %v, want %v", key, score, wasNew, !existed)
			}
			want[key] = score
		}

		if got := tree.Len(); got != len(want) {
			t.Fatalf("Len() = %d, want %d distinct keys", got, len(want))
		}

		for _, prefix := range prefixesOf(keys) {
			got := tree.TopK(prefix, k)
			exp := bruteTopK(want, prefix, k)
			if !equalRanked(got, exp) {
				t.Fatalf("TopK(%q, %d) = %v, want %v (keys %q)", prefix, k, got, exp, keys)
			}
		}
	})
}

// scoreOf derives a deterministic score from a key, in a small range so
// that distinct keys frequently tie.
func scoreOf(key string) float64 {
	h := fnv.New32a()
	fmt.Fprint(h, key)
	return float64(h.Sum32() % 5)
}

// prefixesOf returns every prefix of every key, plus a few that are not
// prefixes at all, so misses are covered too.
func prefixesOf(keys []string) []string {
	seen := map[string]bool{"": true, "\x00": true, "zzz": true}
	for _, key := range keys {
		for i := 0; i <= len(key); i++ {
			seen[key[:i]] = true
		}
		seen[key+"\x01"] = true
	}

	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// bruteTopK is the definition TopK has to match: filter by prefix, sort
// by score then key, keep k.
func bruteTopK(entries map[string]float64, prefix string, k int) []Ranked {
	var matches []Ranked
	for key, score := range entries {
		if strings.HasPrefix(key, prefix) {
			matches = append(matches, Ranked{Key: key, Score: score})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Key < matches[j].Key
	})

	if len(matches) > k {
		matches = matches[:k]
	}
	return matches
}

func equalRanked(a, b []Ranked) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
