package rollup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

var (
	errNoDays   = errors.New(`entry has no "days" counts`)
	errOverflow = errors.New("count overflows int64")
)

// Imported describes one rollup FromCorpus wrote.
type Imported struct {
	Day  time.Time
	Path string
	Rows int
}

// corpusEntry is the part of a popularity corpus line FromCorpus reads.
type corpusEntry struct {
	Format string           `json:"format"`
	Query  string           `json:"q"`
	Days   map[string]int64 `json:"days"`
}

// FromCorpus derives rollups from the per-day counts that popularity
// corpora carry in their "days" maps, writing one rollup per day into
// dir as <day>.jsonl, and returns them in day order. Each day's count
// becomes that day's searches; corpora record no clicks.
//
// It is how the build is exercised before any real activity exists:
// the generated corpora in _data already say what each query did on
// each day. Queries are normalized, and those that normalize alike have
// their counts summed. Every entry must carry a non-empty "days" map
// keyed by YYYY-MM-DD, or the import fails before anything is written.
//
// Memory is bounded by the largest day, not by the corpora: the corpora
// are read once to find the days, then once more per day.
func FromCorpus(ctx context.Context, corpora []string, dir string) ([]Imported, error) {
	if len(corpora) == 0 {
		return nil, errors.New("no corpora to import")
	}

	days := make(map[string]time.Time)
	err := eachEntry(ctx, corpora, "", func(_ string, counts map[string]int64) error {
		for key, n := range counts {
			if n < 0 {
				return fmt.Errorf("%w on %s", errNegative, key)
			}
			if _, seen := days[key]; seen {
				continue
			}
			day, err := time.Parse(time.DateOnly, key)
			if err != nil {
				return fmt.Errorf("day %q: %w", key, err)
			}
			days[key] = day
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	imported := make([]Imported, 0, len(days))
	for _, key := range slices.Sorted(maps.Keys(days)) {
		counts, err := countsFor(ctx, corpora, key)
		if err != nil {
			return imported, err
		}

		queries := slices.Sorted(maps.Keys(counts))
		rows := func(yield func(Row) bool) {
			for _, q := range queries {
				if !yield(Row{Query: q, Searches: counts[q]}) {
					return
				}
			}
		}

		path := filepath.Join(dir, key+".jsonl")
		n, err := Write(ctx, path, days[key], rows)
		if err != nil {
			return imported, err
		}
		imported = append(imported, Imported{Day: days[key], Path: path, Rows: n})
	}
	return imported, nil
}

// countsFor returns every normalized query's count on the day keyed by
// key, summed across the queries that normalize to it.
func countsFor(ctx context.Context, corpora []string, key string) (map[string]int64, error) {
	counts := make(map[string]int64)
	// A line can only count toward the day if the day's key appears in
	// it, so most lines are skipped without decoding. The match is a
	// filter, not a decision: a query that happens to contain the key
	// is still decoded and looked up properly.
	mention := `"` + key + `"`
	err := eachEntry(ctx, corpora, mention, func(query string, perDay map[string]int64) error {
		n, ok := perDay[key]
		if !ok {
			return nil
		}
		if counts[query] > math.MaxInt64-n {
			return fmt.Errorf("%w for %q on %s", errOverflow, query, key)
		}
		counts[query] += n
		return nil
	})
	return counts, err
}

// eachEntry calls fn with the normalized query and per-day counts of
// every entry in corpora, skipping header lines. When mention is set,
// lines that do not contain it are skipped undecoded.
func eachEntry(ctx context.Context, corpora []string, mention string, fn func(query string, days map[string]int64) error) error {
	for _, path := range corpora {
		lineNo := 0
		for line, err := range popularity.Lines(path) {
			if err != nil {
				return err
			}
			lineNo++
			if lineNo%cancelEvery == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if mention != "" && !strings.Contains(line, mention) {
				continue
			}

			var e corpusEntry
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				return fmt.Errorf("%s:%d: %w", path, lineNo, err)
			}
			if e.Query == "" {
				if e.Format != "" {
					continue // the header
				}
				return fmt.Errorf("%s:%d: %w", path, lineNo, errNoQuery)
			}
			query := suggest.Normalize(e.Query)
			if query == "" {
				return fmt.Errorf("%s:%d: query %q is empty once normalized", path, lineNo, e.Query)
			}
			if len(e.Days) == 0 {
				return fmt.Errorf("%s:%d: %w", path, lineNo, errNoDays)
			}
			if err := fn(query, e.Days); err != nil {
				return fmt.Errorf("%s:%d: %w", path, lineNo, err)
			}
		}
	}
	return ctx.Err()
}
