package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const header = `{"format":"popularity","version":1,"k":10,"generated_at":"2026-08-07T00:00:00Z","decay_per_day":0.5}`

// corpus returns a corpus body: the header, then one entry per line.
func corpus(entries ...string) string {
	return strings.Join(append([]string{header}, entries...), "\n") + "\n"
}

// writeFile puts body in a file named name under dir and returns its
// path.
func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()

	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
	}
	return path
}

// wantID is the id Publish should give a corpus with this body, as of
// the 7th.
func wantID(body string) string {
	sum := sha256.Sum256([]byte(body))
	return "20260807-" + hex.EncodeToString(sum[:])[:12]
}

// publish runs Publish and fails the test on any error.
func publish(t *testing.T, candidate, dir string, th Thresholds) Report {
	t.Helper()

	r, err := Publish(t.Context(), candidate, dir, th)
	if err != nil {
		t.Fatalf("Publish(%q, %q) error = %v, want none (report %+v)", candidate, dir, err, r)
	}
	return r
}

// latest returns the id LATEST names, failing the test if it can't.
func latest(t *testing.T, dir string) string {
	t.Helper()

	id, _, err := Latest(dir)
	if err != nil {
		t.Fatalf("Latest(%q) error = %v, want none", dir, err)
	}
	return id
}

// assertNoTempFiles fails the test if a publish left a temp file in dir.
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()

	matches, err := filepath.Glob(filepath.Join(dir, ".*.tmp"))
	if err != nil {
		t.Fatalf("Glob error = %v, want none", err)
	}
	if len(matches) > 0 {
		t.Errorf("temp files left in %s: %v", dir, matches)
	}
}

var (
	// prevBody and the bodies below are small enough to work the gate's
	// numbers out by hand: prevBody's queries begin with a and b.
	prevBody = corpus(
		`{"q":"apple","score":10}`,
		`{"q":"avocado","score":9}`,
		`{"q":"banana","score":8}`,
	)
	// One query replaced: count unchanged, still a and b.
	nextBody = corpus(
		`{"q":"apple","score":10}`,
		`{"q":"apricot","score":9}`,
		`{"q":"banana","score":8}`,
	)
)

// queries returns n entries prefix0, prefix1, … in ascending order, all
// scored 1, for corpora too big to write out by hand.
func queries(prefix string, n int) []string {
	entries := make([]string, n)
	for i := range n {
		entries[i] = fmt.Sprintf(`{"q":"%s%02d","score":1}`, prefix, i)
	}
	return entries
}

// TestPublishHonoursZeroMaxCountChange checks that a MaxCountChange of
// 0 is used as given, allowing no change in entry count at all, rather
// than standing for the default.
func TestPublishHonoursZeroMaxCountChange(t *testing.T) {
	t.Parallel()

	prev := corpus(queries("a", 10)...)

	tests := map[string]struct {
		body string
		th   Thresholds
		want []Check // nil means published
	}{
		"rejects a 10% change": {
			// One more entry (+10%), well inside the default 20%.
			body: corpus(queries("a", 11)...),
			th:   Thresholds{MaxCountChange: 0},
			want: []Check{CheckCount},
		},
		"accepts the same count": {
			body: corpus(append(queries("a", 9), `{"q":"azz","score":1}`)...),
			th:   Thresholds{MaxCountChange: 0},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			publish(t, writeFile(t, src, "prev.jsonl", prev), dir, DefaultThresholds())

			r, err := Publish(t.Context(), writeFile(t, src, "next.jsonl", tc.body), dir, tc.th)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Publish(%+v) error = %v, want none (failures %+v)", tc.th, err, r.Failures)
				}
				if got := latest(t, dir); got != wantID(tc.body) {
					t.Errorf("LATEST = %q, want the new build %q", got, wantID(tc.body))
				}
				return
			}
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("Publish(%+v) error = %v, want %v", tc.th, err, ErrRejected)
			}
			var got []Check
			for _, f := range r.Failures {
				got = append(got, f.Check)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Publish(%+v) failed checks %v, want %v", tc.th, got, tc.want)
			}
		})
	}
}

func TestPublishIDUsesTheHeaderDate(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		generatedAt string
		wantDate    string
	}{
		"UTC":             {generatedAt: "2026-08-07T00:00:00Z", wantDate: "20260807"},
		"positive offset": {generatedAt: "2026-08-07T00:00:00+02:00", wantDate: "20260807"},
		"negative offset": {generatedAt: "2026-08-07T23:30:00-05:00", wantDate: "20260807"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			body := strings.Replace(prevBody, "2026-08-07T00:00:00Z", tc.generatedAt, 1)
			src, dir := t.TempDir(), t.TempDir()
			r := publish(t, writeFile(t, src, "popularity.jsonl", body), dir, DefaultThresholds())

			sum := sha256.Sum256([]byte(body))
			want := tc.wantDate + "-" + hex.EncodeToString(sum[:])[:12]
			if r.BuildID != want {
				t.Errorf("Publish with generated_at %q gave id %q, want %q", tc.generatedAt, r.BuildID, want)
			}
		})
	}
}

func TestPublishFirstBuild(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), filepath.Join(t.TempDir(), "builds")
	candidate := writeFile(t, src, "popularity.jsonl", prevBody)

	r := publish(t, candidate, dir, DefaultThresholds())

	id := wantID(prevBody)
	if r.BuildID != id || r.Entries != 3 || !r.Published || r.Unchanged || r.Previous != nil || len(r.Failures) != 0 {
		t.Errorf("Publish = %+v, want {BuildID:%s Entries:3 Published:true}, no comparison", r, id)
	}
	if got := latest(t, dir); got != id {
		t.Errorf("LATEST = %q, want %q", got, id)
	}

	published := filepath.Join(dir, id, CorpusFile)
	got, err := os.ReadFile(published)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v, want none", published, err)
	}
	if string(got) != prevBody {
		t.Errorf("published corpus = %q, want the candidate's bytes %q", got, prevBody)
	}
	for _, path := range []string{published, filepath.Join(dir, LatestFile)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%q) error = %v, want none", path, err)
		}
		if mode := info.Mode().Perm(); mode != publishedMode {
			t.Errorf("%s has mode %v, want %v", path, mode, fs.FileMode(publishedMode))
		}
	}
	if _, err := os.Stat(candidate); err != nil {
		t.Errorf("Stat(%q) error = %v, want the candidate left in place", candidate, err)
	}
	assertNoTempFiles(t, dir)
}

func TestPublishSameBuildAgainIsUnchanged(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	candidate := writeFile(t, src, "popularity.jsonl", prevBody)
	publish(t, candidate, dir, DefaultThresholds())

	r := publish(t, candidate, dir, DefaultThresholds())
	if !r.Published || !r.Unchanged || r.Previous != nil {
		t.Errorf("second Publish of the same corpus = %+v, want Published and Unchanged with no comparison", r)
	}
	assertNoTempFiles(t, dir)
}

func TestPublishComparesWithThePublishedBuild(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	publish(t, writeFile(t, src, "prev.jsonl", prevBody), dir, DefaultThresholds())

	r := publish(t, writeFile(t, src, "next.jsonl", nextBody), dir, DefaultThresholds())

	if got := latest(t, dir); got != wantID(nextBody) {
		t.Errorf("LATEST = %q, want the new build %q", got, wantID(nextBody))
	}
	c := r.Previous
	if c == nil {
		t.Fatalf("Publish = %+v, want a comparison with the previous build", r)
	}
	if c.PreviousID != wantID(prevBody) || c.PreviousEntries != 3 || c.CountChange != 0 || len(c.Vanished) != 0 {
		t.Errorf("Comparison = %+v, want {PreviousID:%s PreviousEntries:3 CountChange:0}, nothing vanished", *c, wantID(prevBody))
	}
	assertNoTempFiles(t, dir)
}

// TestPublishVanishedFirstCharacters checks that the vanished check
// sees every first character, multi-byte ones included, and only fails
// for a character no query begins with any more.
func TestPublishVanishedFirstCharacters(t *testing.T) {
	t.Parallel()

	// a, é (2 bytes), 日 (3 bytes) and 🍎 (4 bytes).
	prev := corpus(
		`{"q":"apple","score":4}`,
		`{"q":"été","score":3}`,
		`{"q":"日本","score":2}`,
		`{"q":"🍎 pie","score":1}`,
	)

	tests := map[string]struct {
		body string
		want []string // vanished; nil means published
	}{
		"same first characters, other queries": {
			body: corpus(`{"q":"avocado","score":4}`, `{"q":"éclair","score":3}`, `{"q":"日曜日","score":2}`, `{"q":"🍎","score":1}`),
		},
		"a three-byte character goes": {
			body: corpus(`{"q":"apple","score":4}`, `{"q":"avocado","score":3}`, `{"q":"été","score":2}`, `{"q":"🍎 pie","score":1}`),
			want: []string{"日"},
		},
		"a four-byte and a two-byte character go": {
			body: corpus(`{"q":"apple","score":4}`, `{"q":"avocado","score":3}`, `{"q":"banana","score":2}`, `{"q":"日本","score":1}`),
			want: []string{"é", "🍎"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			publish(t, writeFile(t, src, "prev.jsonl", prev), dir, DefaultThresholds())

			r, err := Publish(t.Context(), writeFile(t, src, "next.jsonl", tc.body), dir, DefaultThresholds())
			if tc.want == nil {
				if err != nil {
					t.Fatalf("Publish error = %v, want none (failures %+v)", err, r.Failures)
				}
				return
			}
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("Publish error = %v, want %v", err, ErrRejected)
			}
			if r.Previous == nil || !slices.Equal(r.Previous.Vanished, tc.want) {
				t.Errorf("Publish comparison = %+v, want Vanished %q", r.Previous, tc.want)
			}
		})
	}
}

func TestPublishRejects(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		body string
		th   Thresholds
		want []Check
	}{
		"entry count grows too much": {
			// 3 → 4 entries is +33%; a and b still begin queries.
			body: corpus(
				`{"q":"apple","score":10}`,
				`{"q":"apricot","score":9}`,
				`{"q":"banana","score":8}`,
				`{"q":"cherry","score":7}`,
			),
			th:   DefaultThresholds(),
			want: []Check{CheckCount},
		},
		"entry count shrinks too much": {
			body: corpus(`{"q":"apple","score":10}`, `{"q":"banana","score":8}`),
			th:   Thresholds{MaxCountChange: 0.1},
			want: []Check{CheckCount},
		},
		"a first letter loses every query": {
			body: corpus(`{"q":"apple","score":10}`, `{"q":"avocado","score":9}`, `{"q":"cherry","score":8}`),
			th:   DefaultThresholds(),
			want: []Check{CheckVanished},
		},
		"several checks fail together": {
			body: corpus(`{"q":"cherry","score":8}`),
			th:   DefaultThresholds(),
			want: []Check{CheckCount, CheckVanished},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			publish(t, writeFile(t, src, "prev.jsonl", prevBody), dir, DefaultThresholds())

			r, err := Publish(t.Context(), writeFile(t, src, "next.jsonl", tc.body), dir, tc.th)
			if !errors.Is(err, ErrRejected) {
				t.Fatalf("Publish error = %v, want %v (report %+v)", err, ErrRejected, r)
			}
			var got []Check
			for _, f := range r.Failures {
				got = append(got, f.Check)
				if f.Detail == "" {
					t.Errorf("Failure %q has no detail", f.Check)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Publish failed checks %v, want %v (failures %+v)", got, tc.want, r.Failures)
			}
			if r.Published {
				t.Errorf("Publish = %+v, want Published false", r)
			}

			if id := latest(t, dir); id != wantID(prevBody) {
				t.Errorf("LATEST = %q after a rejection, want the previous build %q", id, wantID(prevBody))
			}
			if _, err := os.Stat(filepath.Join(dir, wantID(tc.body))); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Stat(rejected build dir) error = %v, want no directory for a rejected build", err)
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestPublishRefusesInvalidCorpus(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		body    string
		wantErr error // nil means any error other than ErrRejected
	}{
		"empty file":         {body: "", wantErr: errNoHeader},
		"no header":          {body: `{"q":"apple","score":1}` + "\n", wantErr: errNoHeader},
		"another format":     {body: `{"format":"rollup","version":1,"day":"2026-08-07"}` + "\n", wantErr: errNoHeader},
		"no generated_at":    {body: `{"format":"popularity","version":1,"k":10}` + "\n" + `{"q":"apple","score":1}` + "\n", wantErr: errNoGeneratedAt},
		"header only":        {body: header + "\n", wantErr: errEmpty},
		"out of order":       {body: corpus(`{"q":"banana","score":1}`, `{"q":"apple","score":1}`), wantErr: errOutOfOrder},
		"duplicate query":    {body: corpus(`{"q":"apple","score":1}`, `{"q":"apple","score":2}`), wantErr: errOutOfOrder},
		"not normalized":     {body: corpus(`{"q":"Apple","score":1}`), wantErr: errNotNormalized},
		"entry without q":    {body: corpus(`{"score":1}`), wantErr: errNoQuery},
		"negative score":     {body: corpus(`{"q":"apple","score":-1}`), wantErr: errBadScore},
		"score out of range": {body: corpus(`{"q":"apple","score":1e400}`)},
		"malformed entry":    {body: corpus(`{"q":`)},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			publish(t, writeFile(t, src, "prev.jsonl", prevBody), dir, DefaultThresholds())

			_, err := Publish(t.Context(), writeFile(t, src, "bad.jsonl", tc.body), dir, DefaultThresholds())
			switch {
			case err == nil:
				t.Fatal("Publish of an invalid corpus error = nil, want an error")
			case errors.Is(err, ErrRejected):
				t.Fatalf("Publish of an invalid corpus error = %v, want an error other than %v", err, ErrRejected)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("Publish error = %v, want %v", err, tc.wantErr)
			}
			if id := latest(t, dir); id != wantID(prevBody) {
				t.Errorf("LATEST = %q after an invalid candidate, want %q", id, wantID(prevBody))
			}
			assertNoTempFiles(t, dir)
		})
	}
}

func TestPublishRollsBack(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	first := writeFile(t, src, "first.jsonl", prevBody)
	publish(t, first, dir, DefaultThresholds())
	publish(t, writeFile(t, src, "second.jsonl", nextBody), dir, DefaultThresholds())

	// Rolling back is publishing the older build's own file again.
	old := filepath.Join(dir, wantID(prevBody), CorpusFile)
	r := publish(t, old, dir, DefaultThresholds())
	if r.BuildID != wantID(prevBody) || r.Unchanged || r.Previous == nil || r.Previous.PreviousID != wantID(nextBody) {
		t.Errorf("rollback Publish = %+v, want %s compared against %s", r, wantID(prevBody), wantID(nextBody))
	}
	if id := latest(t, dir); id != wantID(prevBody) {
		t.Errorf("LATEST after rollback = %q, want %q", id, wantID(prevBody))
	}
	got, err := os.ReadFile(old)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v, want none", old, err)
	}
	if string(got) != prevBody {
		t.Errorf("rolled-back corpus = %q, want %q", got, prevBody)
	}
	assertNoTempFiles(t, dir)
}

func TestPublishBrokenPublishedBuild(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	publish(t, writeFile(t, src, "prev.jsonl", prevBody), dir, DefaultThresholds())
	// Someone has truncated the published corpus since. Comparing with
	// it is impossible, which is an error, not a pass.
	writeFile(t, filepath.Join(dir, wantID(prevBody)), CorpusFile, header+"\n")

	_, err := Publish(t.Context(), writeFile(t, src, "next.jsonl", nextBody), dir, DefaultThresholds())
	if !errors.Is(err, errEmpty) {
		t.Fatalf("Publish against a truncated published build error = %v, want %v", err, errEmpty)
	}
	if id := latest(t, dir); id != wantID(prevBody) {
		t.Errorf("LATEST = %q, want it left at %q", id, wantID(prevBody))
	}
	assertNoTempFiles(t, dir)
}

func TestPublishCancelled(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	candidate := writeFile(t, src, "popularity.jsonl", prevBody)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := Publish(ctx, candidate, dir, DefaultThresholds()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Publish with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if _, _, err := Latest(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Latest after a cancelled Publish error = %v, want %v", err, fs.ErrNotExist)
	}
	assertNoTempFiles(t, dir)
}

func TestPublishInvalidThresholds(t *testing.T) {
	t.Parallel()

	tests := map[string]Thresholds{
		"negative max count change": {MaxCountChange: -0.1},
		"NaN max count change":      {MaxCountChange: math.NaN()},
	}

	for name, th := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			candidate := writeFile(t, src, "popularity.jsonl", prevBody)
			if _, err := Publish(t.Context(), candidate, dir, th); err == nil {
				t.Errorf("Publish(%+v) error = nil, want an error", th)
			}
			if _, _, err := Latest(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("Latest after Publish(%+v) error = %v, want nothing published", th, err)
			}
		})
	}
}

func TestLatest(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		latest  *string // nil means no LATEST file
		wantID  string
		wantErr error
	}{
		"nothing published": {wantErr: fs.ErrNotExist},
		"an id":             {latest: ptr("20260807-3fa9c2e1b4d0\n"), wantID: "20260807-3fa9c2e1b4d0"},
		"a path, not an id": {latest: ptr("../../etc\n"), wantErr: errBadID},
		"empty":             {latest: ptr(""), wantErr: errBadID},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tc.latest != nil {
				writeFile(t, dir, LatestFile, *tc.latest)
			}
			id, path, err := Latest(dir)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Latest error = %v, want %v", err, tc.wantErr)
			}
			if id != tc.wantID {
				t.Errorf("Latest id = %q, want %q", id, tc.wantID)
			}
			if tc.wantID != "" && path != filepath.Join(dir, tc.wantID, CorpusFile) {
				t.Errorf("Latest path = %q, want %q", path, filepath.Join(dir, tc.wantID, CorpusFile))
			}
		})
	}
}

func ptr(s string) *string { return &s }

// FuzzScan checks that no input makes the corpus scanner panic, and
// that what it accepts holds the invariants Publish promises.
func FuzzScan(f *testing.F) {
	f.Add([]byte(prevBody))
	f.Add([]byte(corpus(`{"q":"banana","score":1}`, `{"q":"apple","score":1}`)))
	f.Add([]byte(corpus(`{"q":"été","score":1}`)))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := scan(t.Context(), bytes.NewReader(data))
		if err != nil {
			return
		}
		if s.entries == 0 || len(s.hash) != sha256.Size {
			t.Fatalf("scan accepted a corpus with %d entries and a %d-byte hash", s.entries, len(s.hash))
		}
		if len(s.firsts) == 0 || len(s.firsts) > s.entries {
			t.Errorf("scan found %d first characters in %d entries, want 1 to %d", len(s.firsts), s.entries, s.entries)
		}
		for first := range s.firsts {
			if utf8.RuneCountInString(first) != 1 || !utf8.ValidString(first) {
				t.Errorf("first character %q is not one valid character", first)
			}
		}
	})
}

// dated returns prevBody as of the given day of August 2026, so builds
// differ in id but pass the gate against each other.
func dated(day int) string {
	return strings.Replace(prevBody, "2026-08-07", fmt.Sprintf("2026-08-%02d", day), 1)
}

// datedID is the id Publish gives dated(day).
func datedID(day int) string {
	sum := sha256.Sum256([]byte(dated(day)))
	return fmt.Sprintf("202608%02d-%s", day, hex.EncodeToString(sum[:])[:12])
}

// builds returns the build directories left in dir, sorted.
func builds(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v, want none", dir, err)
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() && idPattern.MatchString(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	return ids
}

func TestPrune(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		// days are published in order; then rollback, when non-zero, is
		// published again.
		days     []int
		rollback int
		keep     int
		want     []string // removed, oldest first
		wantLeft []string // sorted
	}{
		"keeps the newest": {
			days: []int{3, 4, 5, 6}, keep: 2,
			want:     []string{datedID(3), datedID(4)},
			wantLeft: []string{datedID(5), datedID(6)},
		},
		"keeps the published build however old": {
			days: []int{3, 4, 5, 6}, rollback: 4, keep: 2,
			want:     []string{datedID(3), datedID(5)},
			wantLeft: []string{datedID(4), datedID(6)},
		},
		"keep one leaves only the published build": {
			days: []int{3, 4, 5}, keep: 1,
			want:     []string{datedID(3), datedID(4)},
			wantLeft: []string{datedID(5)},
		},
		"nothing to remove": {
			days: []int{3, 4}, keep: 5,
			wantLeft: []string{datedID(3), datedID(4)},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			for _, d := range tc.days {
				publish(t, writeFile(t, src, fmt.Sprintf("%d.jsonl", d), dated(d)), dir, DefaultThresholds())
			}
			if tc.rollback != 0 {
				publish(t, filepath.Join(dir, datedID(tc.rollback), CorpusFile), dir, DefaultThresholds())
			}
			wantLatest := latest(t, dir)

			removed, err := Prune(t.Context(), dir, tc.keep)
			if err != nil {
				t.Fatalf("Prune(keep %d) error = %v, want none", tc.keep, err)
			}
			if !slices.Equal(removed, tc.want) {
				t.Errorf("Prune(keep %d) removed %v, want %v", tc.keep, removed, tc.want)
			}
			if got := builds(t, dir); !slices.Equal(got, tc.wantLeft) {
				t.Errorf("builds left after Prune(keep %d) = %v, want %v", tc.keep, got, tc.wantLeft)
			}
			if got := latest(t, dir); got != wantLatest {
				t.Errorf("LATEST = %q after Prune, want it left at %q", got, wantLatest)
			}
		})
	}
}

func TestPruneOrdersOneDayByWhenWritten(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	// Three builds as of the 7th, then a newer one that stays published.
	bodies := []string{prevBody, nextBody, corpus(`{"q":"apple","score":10}`, `{"q":"avocado","score":9}`, `{"q":"blueberry","score":8}`)}
	for i, b := range bodies {
		publish(t, writeFile(t, src, fmt.Sprintf("%d.jsonl", i), b), dir, DefaultThresholds())
	}
	publish(t, writeFile(t, src, "newest.jsonl", dated(8)), dir, DefaultThresholds())

	// Written in the order nextBody, the third body, prevBody: so
	// prevBody is the newest of the 7th and nextBody the oldest.
	base := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	for i, b := range []string{nextBody, bodies[2], prevBody} {
		path := filepath.Join(dir, wantID(b), CorpusFile)
		at := base.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatalf("Chtimes(%q) error = %v, want none", path, err)
		}
	}
	// A build whose corpus is gone ranks oldest of all.
	broken := filepath.Join(dir, "20260807-000000000000")
	if err := os.Mkdir(broken, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", broken, err)
	}

	removed, err := Prune(t.Context(), dir, 2)
	if err != nil {
		t.Fatalf("Prune error = %v, want none", err)
	}
	want := []string{"20260807-000000000000", wantID(nextBody), wantID(bodies[2])}
	if !slices.Equal(removed, want) {
		t.Errorf("Prune(keep 2) removed %v, want %v", removed, want)
	}
	wantLeft := []string{wantID(prevBody), datedID(8)}
	slices.Sort(wantLeft)
	if got := builds(t, dir); !slices.Equal(got, wantLeft) {
		t.Errorf("builds left = %v, want %v", got, wantLeft)
	}
}

func TestPruneLeavesOtherFilesAlone(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	publish(t, writeFile(t, src, "3.jsonl", dated(3)), dir, DefaultThresholds())
	publish(t, writeFile(t, src, "4.jsonl", dated(4)), dir, DefaultThresholds())
	others := []string{
		filepath.Join(dir, "notes"),                          // a directory not named like an id
		filepath.Join(dir, "20260801-aaaaaaaaaaaa"),          // a file named like one
		filepath.Join(dir, "20260802-BBBBBBBBBBBB", "x.txt"), // an id in the wrong case
	}
	for _, path := range others {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v, want none", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
		}
	}

	removed, err := Prune(t.Context(), dir, 1)
	if err != nil {
		t.Fatalf("Prune error = %v, want none", err)
	}
	if want := []string{datedID(3)}; !slices.Equal(removed, want) {
		t.Errorf("Prune(keep 1) removed %v, want %v", removed, want)
	}
	for _, path := range append(others, filepath.Join(dir, LatestFile)) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("Stat(%q) error = %v, want it left in place", path, err)
		}
	}
}

func TestPruneErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		latest  *string // nil means no LATEST file
		keep    int
		wantErr error // nil means any error
	}{
		"keep zero":         {latest: ptr(datedID(4) + "\n"), keep: 0},
		"negative keep":     {latest: ptr(datedID(4) + "\n"), keep: -1},
		"nothing published": {keep: 1, wantErr: fs.ErrNotExist},
		"malformed LATEST":  {latest: ptr("../x\n"), keep: 1, wantErr: errBadID},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src, dir := t.TempDir(), t.TempDir()
			publish(t, writeFile(t, src, "3.jsonl", dated(3)), dir, DefaultThresholds())
			publish(t, writeFile(t, src, "4.jsonl", dated(4)), dir, DefaultThresholds())
			path := filepath.Join(dir, LatestFile)
			if tc.latest == nil {
				if err := os.Remove(path); err != nil {
					t.Fatalf("Remove(%q) error = %v, want none", path, err)
				}
			} else {
				writeFile(t, dir, LatestFile, *tc.latest)
			}

			removed, err := Prune(t.Context(), dir, tc.keep)
			switch {
			case err == nil:
				t.Fatalf("Prune(keep %d) error = nil, want an error", tc.keep)
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Fatalf("Prune(keep %d) error = %v, want %v", tc.keep, err, tc.wantErr)
			}
			if len(removed) != 0 {
				t.Errorf("Prune(keep %d) removed %v, want nothing", tc.keep, removed)
			}
			if got, want := builds(t, dir), []string{datedID(3), datedID(4)}; !slices.Equal(got, want) {
				t.Errorf("builds left = %v, want both %v", got, want)
			}
		})
	}
}

func TestPruneCancelled(t *testing.T) {
	t.Parallel()

	src, dir := t.TempDir(), t.TempDir()
	publish(t, writeFile(t, src, "3.jsonl", dated(3)), dir, DefaultThresholds())
	publish(t, writeFile(t, src, "4.jsonl", dated(4)), dir, DefaultThresholds())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := Prune(ctx, dir, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prune with a cancelled context error = %v, want %v", err, context.Canceled)
	}
	if got, want := builds(t, dir), []string{datedID(3), datedID(4)}; !slices.Equal(got, want) {
		t.Errorf("builds left = %v, want both %v", got, want)
	}
}
