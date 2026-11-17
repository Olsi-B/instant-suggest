// Package index holds the in-memory prefix index the serving path
// reads. It is a radix tree (a compressed trie, chains of single-child
// nodes collapse into one edge labeled with a substring) that ranks
// keys as they are inserted, so looking up a prefix's best completions
// is a walk down the tree rather than a scan of everything below it.
package index

import (
	"slices"
	"sort"
	"strings"
)

// Node is a single node of a RankedTree. It holds the
// edge label leading into it from its parent and finds children by the
// first byte of their edge label.
type Node struct {
	prefix string

	// isEnd marks whether a key terminates exactly at this node, and
	isEnd bool

	// score is that key's score. Only meaningful when isEnd is true.
	score float64

	// topK holds the best keys in this node's subtree, best first, at
	// most k of them. It is maintained on every insert.
	topK []Ranked

	children map[byte]*Node
}

func newRankedNode(prefix string) *Node {
	return &Node{
		prefix:   prefix,
		children: make(map[byte]*Node),
	}
}

// Ranked represents a single result held in each node
// ready to be shown to the client
type Ranked struct {
	Key   string
	Score float64
}

// RankedTree is a radix tree(trie) that keeps at every node the best k keys
// in that node's subtree already sorted. Ranking happens once per
// insert; a prefix lookup is then a walk of one step per edge plus a
// copy of an already-ordered list, with no subtree scan and no sort.
//
// The intended use is build-once, read-many: fill the tree, then serve
// from it concurrently. It is not safe for concurrent use while
// inserting; to change a built tree, build a replacement alongside it
// and swap the pointer readers follow.
type RankedTree struct {
	root *Node
	size int
	k    int
}

// NewRankedTree creates an empty tree that caches the best k keys at
// each node starting with the root node as and empty string
func NewRankedTree(k int) *RankedTree {
	if k < 1 {
		k = 1
	}
	return &RankedTree{root: newRankedNode(""), k: k}
}

// Len returns the number of keys stored in the tree.
func (t *RankedTree) Len() int {
	return t.size
}

func longestCommonPrefix(a, b string) int {
	longest := min(len(b), len(a))
	i := 0
	for i < longest && a[i] == b[i] {
		i++
	}
	return i
}

// Insert adds key with the given score, updating the cached ranking of
// every node on the path to it. It reports whether key was new; an
// existing key has its score replaced.
//
// Replacing a score is only exact when the new score is not lower than
// the old one. A node caches just its best k keys, so lowering a score
// cannot bring back a key that was already ranked out of the cache.
// Rebuild the tree rather than lowering scores in place.
func (t *RankedTree) Insert(key string, score float64) bool {
	cand := Ranked{Key: key, Score: score}

	// Every key lives in the root's subtree.
	t.root.topK = MergeTopK(t.root.topK, cand, t.k)

	if key == "" {
		isNew := !t.root.isEnd
		t.root.isEnd = true
		t.root.score = score
		if isNew {
			t.size++
		}
		return isNew
	}

	cur := t.root
	remaining := key

	for {
		child, ok := cur.children[remaining[0]]
		if !ok {
			// No matching edge at all: a brand-new leaf edge carrying
			// the whole remaining suffix, whose subtree is just key.
			leaf := newRankedNode(remaining)
			leaf.isEnd = true
			leaf.score = score
			leaf.topK = []Ranked{cand}
			cur.children[remaining[0]] = leaf
			t.size++
			return true
		}

		lcp := longestCommonPrefix(remaining, child.prefix)

		switch {
		case lcp == len(child.prefix) && lcp == len(remaining):
			// Exact match on the edge: key already exists at child.
			child.topK = MergeTopK(child.topK, cand, t.k)
			isNew := !child.isEnd
			child.isEnd = true
			child.score = score
			if isNew {
				t.size++
			}
			return isNew

		case lcp == len(child.prefix):
			// The child's whole edge is consumed; key is in its
			// subtree, so record it before descending.
			child.topK = MergeTopK(child.topK, cand, t.k)
			cur = child
			remaining = remaining[lcp:]
			continue

		case lcp == len(remaining):
			// remaining is a strict prefix of child.prefix: split the
			// edge so that remaining ends exactly at a new node, and
			// the old child hangs below it.
			split := newRankedNode(remaining)
			split.isEnd = true
			split.score = score
			split.topK = splitTopK(child.topK, cand, t.k)

			child.prefix = child.prefix[lcp:]
			split.children[child.prefix[0]] = child

			cur.children[remaining[0]] = split
			t.size++
			return true

		default:
			// Partial match: split the edge at lcp into a new
			// intermediate node, then attach both the shortened old
			// child and a new leaf for the remaining suffix.
			split := newRankedNode(remaining[:lcp])
			split.topK = splitTopK(child.topK, cand, t.k)

			child.prefix = child.prefix[lcp:]
			split.children[child.prefix[0]] = child

			leafSuffix := remaining[lcp:]
			leaf := newRankedNode(leafSuffix)
			leaf.isEnd = true
			leaf.score = score
			leaf.topK = []Ranked{cand}
			split.children[leafSuffix[0]] = leaf

			cur.children[remaining[0]] = split
			t.size++
			return true
		}
	}
}

// splitTopK builds the ranking for a node newly interposed above child,
// whose subtree is child's subtree plus cand. Taking the best k of
// child's cached ranking and cand gives the same answer as scanning
// that subtree, because child's cache already holds its k best.
//
// The clone matters, MergeTopK rewrites the slice it is given, and
// child keeps using its own.
func splitTopK(childTopK []Ranked, cand Ranked, k int) []Ranked {
	return MergeTopK(slices.Clone(childTopK), cand, k)
}

// MergeTopK places cand into the best-first ranking list, keeping it
// sorted and no longer than k, and returns the result. It may rewrite
// list in place, so the caller must own it. A key already in the list
// keeps its position rules but takes cand's score, so a key re-inserted
// with a new score never appears twice.
//
// It is the ranking rule of the tree, exported so a ranking kept outside
// a tree — such as the router's short-prefix table — orders exactly as
// the nodes do.
func MergeTopK(list []Ranked, cand Ranked, k int) []Ranked {
	for i, r := range list {
		if r.Key == cand.Key {
			list = slices.Delete(list, i, i+1)
			break
		}
	}

	if len(list) >= k && !betterThan(cand, list[len(list)-1]) {
		return list
	}

	// The list is ordered best-first, so betterThan(cand, list[i]) is
	// false up to cand's place and true from there on.
	at := sort.Search(len(list), func(i int) bool { return betterThan(cand, list[i]) })
	list = slices.Insert(list, at, cand)
	if len(list) > k {
		list = list[:k]
	}
	return list
}

// TopK returns the highest-scoring keys starting with prefix, best first,
// breaking score ties by key. It returns at most k of them and never more
// than the k the tree was built with. An empty prefix ranks the whole tree.
// The result is a fresh slice the caller owns.
func (t *RankedTree) TopK(prefix string, k int) []Ranked {
	if k <= 0 {
		return nil
	}

	n := t.prefixNode(prefix)
	if n == nil {
		return nil
	}

	if k > len(n.topK) {
		k = len(n.topK)
	}
	return slices.Clone(n.topK[:k])
}

// prefixNode returns the node whose subtree holds exactly the keys
// starting with prefix, or nil if no key does.
func (t *RankedTree) prefixNode(prefix string) *Node {
	cur := t.root
	remaining := prefix

	for remaining != "" {
		child, ok := cur.children[remaining[0]]
		if !ok {
			return nil
		}

		switch {
		case strings.HasPrefix(child.prefix, remaining):
			// The rest of the prefix is satisfied partway along this
			// edge; everything under child completes it.
			return child

		case strings.HasPrefix(remaining, child.prefix):
			// Consume this edge fully and keep descending.
			remaining = remaining[len(child.prefix):]
			cur = child
			continue

		default:
			return nil // divergence: no match
		}
	}

	return cur
}

func betterThan(a, b Ranked) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.Key < b.Key
}
