// Package rank turns daily rollups of search and click activity into
// the popularity corpus the index is ranked by.
//
// A query's score is its activity over a window of days, each day
// weighted down by its age so that yesterday's fad sinks below today's
// rising query (DESIGN.md §10.1):
//
//	score = Σ activity_d × decay^age_d        activity_d = searches_d + clickWeight × clicks_d
//
// Each entry written keeps the per-day activity it was scored from in
// its "days" map, so a score can always be recomputed from its own line.
// The build runs offline; nothing here is on the serving path.
package rank

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/rollup"
	"instant-suggest/internal/suggest"
)

const (
	// DefaultWindow is how many days contribute when Options leaves it
	// unset. At DefaultDecayPerDay the oldest of them counts for
	// 0.5^13 ≈ 0.0001 of the newest, so older days change nothing a
	// ranking would show.
	DefaultWindow = 14

	// DefaultDecayPerDay is the decay factor when Options leaves it
	// unset: a day's activity counts half as much for each day of age.
	DefaultDecayPerDay = 0.5

	// The popularity format this package writes.
	popularityFormat  = "popularity"
	popularityVersion = 1

	writeBuffer = 1 << 20
	cancelEvery = 4096

	day = 24 * time.Hour
)

var (
	errDuplicateDay = errors.New("two rollups for the same day")
	errNoAsOfRollup = errors.New("no rollup for the as-of day")
)

// Options configures Build. Rollups is required; every other field has
// a usable zero value.
type Options struct {
	// Rollups are the rollup files to score from. Files whose day falls
	// outside the window are skipped, so a directory holding every
	// rollup kept can be passed whatever AsOf is. Two files for the
	// same day are an error, whether or not the day is in the window.
	Rollups []string

	// AsOf is the day scores are computed for: its activity has age
	// zero, and it is recorded as the corpus's generated_at. Only its
	// calendar date, in its own location, is used. The zero value means
	// the newest day among Rollups, so the same inputs always build
	// the same corpus.
	//
	// One of Rollups must be for AsOf. A day's rollup that never
	// arrived would otherwise build a corpus that only ages the days
	// before it, which ranks like the previous day's build and passes
	// any comparison with it; a scheduled build passes the day it
	// expects so that a missing rollup fails here instead.
	AsOf time.Time

	// Window is how many days, ending with AsOf, contribute. Zero means
	// DefaultWindow.
	Window int

	// DecayPerDay multiplies a day's activity once per day of age. It
	// must be in (0, 1]; 1 means no decay. Zero means
	// DefaultDecayPerDay.
	DecayPerDay float64

	// ClickWeight is what one click counts for relative to one search.
	// Zero ranks by searches alone.
	ClickWeight float64
}

// Result reports what a Build did.
type Result struct {
	// AsOf is the day the scores were computed for, as midnight UTC.
	AsOf time.Time
	// Days are the days that contributed, ascending.
	Days []time.Time
	// Skipped are the rollups whose day fell outside the window.
	Skipped []string
	// Entries is how many queries the corpus holds.
	Entries int
	// Dropped is how many queries had rows in the window but no
	// weighted activity, such as clicks alone with ClickWeight zero.
	Dropped int
}

// source is one rollup inside the window and what its rows weigh.
type source struct {
	path   string
	day    time.Time
	key    string  // the day as the "days" map spells it
	weight float64 // DecayPerDay^age
}

// entry is one line of the corpus written.
type entry struct {
	Query string             `json:"q"`
	Score float64            `json:"score"`
	Days  map[string]float64 `json:"days"`
}

// Build scores every query in the rollups inside the window and writes
// the result to out as a popularity corpus, one entry per query in
// ascending query order. Queries with no weighted activity are left
// out.
//
// Every rollup's header is read before anything is written, so a
// missing or malformed file fails the build up front. Rows are merged
// in one streaming pass that holds a single row per rollup, so memory
// does not grow with the corpus. The corpus is written beside out and
// renamed over it, so a build that fails or is cancelled leaves
// whatever was at out before.
func Build(ctx context.Context, out string, opts Options) (result Result, err error) {
	if err := opts.normalize(); err != nil {
		return Result{}, err
	}
	if out == "" {
		return Result{}, errors.New("no output path")
	}

	sources, result, err := plan(opts)
	if err != nil {
		return Result{}, err
	}

	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return Result{}, err
	}
	tmp := out + ".tmp"
	// Removing the temp file is what keeps a failed build from leaving
	// a partial corpus behind. After a successful rename nothing is at
	// this name, so not-exist is the expected answer; a real failure to
	// remove it is reported, but never in place of what went wrong.
	defer func() {
		if rmErr := os.Remove(tmp); rmErr != nil && !os.IsNotExist(rmErr) && err == nil {
			err = rmErr
		}
	}()

	header := popularity.Header{
		Format:      popularityFormat,
		Version:     popularityVersion,
		K:           suggest.MaxK,
		GeneratedAt: result.AsOf.Format(time.RFC3339),
		DecayPerDay: opts.DecayPerDay,
	}
	if err := write(ctx, tmp, header, sources, opts.ClickWeight, &result); err != nil {
		return Result{}, fmt.Errorf("build %s: %w", out, err)
	}
	// Same directory, so the rename is atomic: a server starting now
	// reads either the old corpus or the new one, never a partial file.
	if err := os.Rename(tmp, out); err != nil {
		return Result{}, err
	}
	return result, nil
}

// normalize fills in defaults and rejects options no build could use.
func (o *Options) normalize() error {
	if len(o.Rollups) == 0 {
		return errors.New("no rollups to build from")
	}
	if o.Window == 0 {
		o.Window = DefaultWindow
	}
	if o.Window < 0 {
		return fmt.Errorf("window %d days is negative", o.Window)
	}
	if o.DecayPerDay == 0 {
		o.DecayPerDay = DefaultDecayPerDay
	}
	// Written as a negated range check so NaN fails it too.
	if !(o.DecayPerDay > 0 && o.DecayPerDay <= 1) {
		return fmt.Errorf("decay per day %v is outside (0, 1]", o.DecayPerDay)
	}
	if !(o.ClickWeight >= 0) || math.IsInf(o.ClickWeight, 1) {
		return fmt.Errorf("click weight %v is not a finite non-negative number", o.ClickWeight)
	}
	return nil
}

// plan reads every rollup's header, settles the as-of day, and picks
// the rollups inside the window, ordered by day so the scores are
// summed in the same order on every run.
func plan(opts Options) ([]source, Result, error) {
	type dated struct {
		path string
		day  time.Time
	}
	all := make([]dated, 0, len(opts.Rollups))
	byDay := make(map[string]string, len(opts.Rollups))
	for _, path := range opts.Rollups {
		h, err := rollup.ReadHeader(path)
		if err != nil {
			return nil, Result{}, err
		}
		key := h.Day.Format(time.DateOnly)
		if other, dup := byDay[key]; dup {
			return nil, Result{}, fmt.Errorf("%w: %s and %s are both %s", errDuplicateDay, other, path, key)
		}
		byDay[key] = path
		all = append(all, dated{path: path, day: h.Day})
	}
	slices.SortFunc(all, func(a, b dated) int { return a.day.Compare(b.day) })

	var asOf time.Time
	if opts.AsOf.IsZero() {
		asOf = all[len(all)-1].day
	} else {
		y, m, d := opts.AsOf.Date()
		asOf = time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}

	if _, ok := byDay[asOf.Format(time.DateOnly)]; !ok {
		return nil, Result{}, fmt.Errorf("%w: %s, the newest of %d rollups is %s", errNoAsOfRollup,
			asOf.Format(time.DateOnly), len(all), all[len(all)-1].day.Format(time.DateOnly))
	}

	result := Result{AsOf: asOf}
	var sources []source
	for _, r := range all {
		// Both are midnight UTC, which has no daylight saving, so the
		// difference is a whole number of days.
		age := int(asOf.Sub(r.day) / day)
		if age < 0 || age >= opts.Window {
			result.Skipped = append(result.Skipped, r.path)
			continue
		}
		sources = append(sources, source{
			path:   r.path,
			day:    r.day,
			key:    r.day.Format(time.DateOnly),
			weight: math.Pow(opts.DecayPerDay, float64(age)),
		})
		result.Days = append(result.Days, r.day)
	}
	// Never empty: the as-of day's rollup has age zero, inside any
	// window.
	return sources, result, nil
}

// cursor is one rollup's position in the merge: the row it holds, and
// how to fetch the next.
type cursor struct {
	source
	next func() (rollup.Row, error, bool)
	row  rollup.Row
	ok   bool // false once the rollup is exhausted
}

// advance moves c to its rollup's next row.
func (c *cursor) advance() error {
	row, err, ok := c.next()
	if err != nil {
		return err
	}
	c.row, c.ok = row, ok
	return nil
}

// write merges the rows of sources into a corpus at path.
//
// Every rollup is sorted by query, so the smallest query any cursor
// holds is the next one in the output, and every cursor holding it is
// that query's activity on one day. A linear scan finds it: a window
// is a few dozen rollups at most, where a heap would cost more than it
// saves.
func write(ctx context.Context, path string, header popularity.Header, sources []source, clickWeight float64, result *Result) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	// A dropped Close on a writer is a lost write, so its error is
	// reported unless something earlier already failed.
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	buf := bufio.NewWriterSize(f, writeBuffer)
	enc := json.NewEncoder(buf)
	if err := enc.Encode(header); err != nil {
		return err
	}

	cursors := make([]*cursor, len(sources))
	for i, s := range sources {
		next, stop := iter.Pull2(rollup.Rows(s.path))
		defer stop()
		c := &cursor{source: s, next: next}
		if err := c.advance(); err != nil {
			return err
		}
		cursors[i] = c
	}

	for n := 0; ; n++ {
		if n%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		query, ok := smallest(cursors)
		if !ok {
			break
		}

		e := entry{Query: query, Days: make(map[string]float64, len(cursors))}
		for _, c := range cursors {
			if !c.ok || c.row.Query != query {
				continue
			}
			activity := float64(c.row.Searches) + clickWeight*float64(c.row.Clicks)
			if activity > 0 {
				e.Days[c.key] = activity
				e.Score += activity * c.weight
			}
			if err := c.advance(); err != nil {
				return err
			}
		}

		if e.Score <= 0 {
			result.Dropped++
			continue
		}
		if err := enc.Encode(e); err != nil {
			return err
		}
		result.Entries++
	}
	return buf.Flush()
}

// smallest returns the least query any cursor holds, and false once
// every cursor is exhausted.
func smallest(cursors []*cursor) (string, bool) {
	var (
		least string
		found bool
	)
	for _, c := range cursors {
		if c.ok && (!found || c.row.Query < least) {
			least, found = c.row.Query, true
		}
	}
	return least, found
}
