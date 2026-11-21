package shard

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"instant-suggest/internal/popularity"
)

// letters is the table most tests route by: two letter blocks, a cut
// inside "s", and the two catch-alls a real table needs.
var letters = Table{
	Version: 3,
	Ranges: []Assignment{
		{Range{"", "a"}, "punct"},
		{Range{"a", "m"}, "am"},
		{Range{"m", "s"}, "ms"},
		{Range{"s", "sn"}, "sa"},
		{Range{"sn", "\x80"}, "sz"},
		{Range{"\x80", ""}, "punct"},
	},
}

func TestRangeContains(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		r    Range
		key  string
		want bool
	}{
		"inside":                 {r: Range{"a", "e"}, key: "car", want: true},
		"at lo":                  {r: Range{"a", "e"}, key: "a", want: true},
		"just below hi":          {r: Range{"a", "e"}, key: "dzzz", want: true},
		"at hi is excluded":      {r: Range{"a", "e"}, key: "e", want: false},
		"below lo":               {r: Range{"a", "e"}, key: "9", want: false},
		"unbounded hi":           {r: Range{"t", ""}, key: "zebra", want: true},
		"unbounded lo":           {r: Range{"", "a"}, key: "", want: true},
		"boundary inside letter": {r: Range{"s", "sn"}, key: "smoke", want: true},
		"key equal to hi cut":    {r: Range{"s", "sn"}, key: "sn", want: false},
		"non-ascii above 0x80":   {r: Range{"\x80", ""}, key: "éclair", want: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := tc.r.Contains(tc.key); got != tc.want {
				t.Errorf("%s.Contains(%q) = %v, want %v", tc.r, tc.key, got, tc.want)
			}
		})
	}
}

func TestTableValidate(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		table   Table
		wantErr string // substring; empty means valid
	}{
		"letters":                {table: letters},
		"single unbounded range": {table: Table{Version: 1, Ranges: []Assignment{{Range{"", ""}, "all"}}}},
		"no version": {
			table:   Table{Ranges: []Assignment{{Range{"", ""}, "all"}}},
			wantErr: "version",
		},
		"no ranges": {table: Table{Version: 1}, wantErr: "no ranges"},
		"first range does not start at the beginning": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"a", ""}, "all"}}},
			wantErr: "beginning",
		},
		"last range is bounded": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", "m"}, "a"}, {Range{"m", "z"}, "b"}}},
			wantErr: "uncovered",
		},
		"gap between ranges": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", "m"}, "a"}, {Range{"n", ""}, "b"}}},
			wantErr: "does not end where",
		},
		"overlap between ranges": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", "m"}, "a"}, {Range{"l", ""}, "b"}}},
			wantErr: "does not end where",
		},
		"empty range": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", "m"}, "a"}, {Range{"m", "m"}, "b"}, {Range{"m", ""}, "c"}}},
			wantErr: "empty",
		},
		"unbounded range not last": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", ""}, "a"}, {Range{"m", ""}, "b"}}},
			wantErr: "not last",
		},
		"range without shard": {
			table:   Table{Version: 1, Ranges: []Assignment{{Range{"", ""}, ""}}},
			wantErr: "no shard",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := tc.table.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestTableShardFor(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		key  string
		want ID
	}{
		"digit":                {key: "1password", want: "punct"},
		"empty key":            {key: "", want: "punct"},
		"first letter block":   {key: "car rental", want: "am"},
		"at a boundary":        {key: "m", want: "ms"},
		"below the inner cut":  {key: "smoke", want: "sa"},
		"at the inner cut":     {key: "sn", want: "sz"},
		"above the inner cut":  {key: "snow", want: "sz"},
		"last ascii":           {key: "zzz", want: "sz"},
		"non-ascii":            {key: "éclair", want: "punct"},
		"prefix of a boundary": {key: "s", want: "sa"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := letters.ShardFor(tc.key); got != tc.want {
				t.Errorf("ShardFor(%q) = %q, want %q", tc.key, got, tc.want)
			}
		})
	}
}

func TestTableRangesOf(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		id   ID
		want []Range
	}{
		"single range":            {id: "am", want: []Range{{"a", "m"}}},
		"unknown shard":           {id: "nope", want: nil},
		"two separated ranges":    {id: "punct", want: []Range{{"", "a"}, {"\x80", ""}}},
		"range with an inner cut": {id: "sa", want: []Range{{"s", "sn"}}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := letters.RangesOf(tc.id); !slices.Equal(got, tc.want) {
				t.Errorf("RangesOf(%q) = %v, want %v", tc.id, got, tc.want)
			}
		})
	}
}

func TestTableDepthAndShards(t *testing.T) {
	t.Parallel()

	if got, want := letters.Depth(), 2; got != want {
		t.Errorf("Depth() = %d, want %d", got, want)
	}
	if got, want := letters.Shards(), []ID{"punct", "am", "ms", "sa", "sz"}; !slices.Equal(got, want) {
		t.Errorf("Shards() = %v, want %v", got, want)
	}
	single := Table{Version: 1, Ranges: []Assignment{{Range{"", ""}, "all"}}}
	if got := single.Depth(); got != 0 {
		t.Errorf("Depth() of a single range = %d, want 0", got)
	}
}

func TestTableAssert(t *testing.T) {
	t.Parallel()

	entries := func(queries ...string) []popularity.Entry {
		out := make([]popularity.Entry, len(queries))
		for i, q := range queries {
			out[i] = popularity.Entry{Query: q, Score: 1}
		}
		return out
	}
	seqOf := func(entries []popularity.Entry, tail error) func(func(popularity.Entry, error) bool) {
		return func(yield func(popularity.Entry, error) bool) {
			for _, e := range entries {
				if !yield(e, nil) {
					return
				}
			}
			if tail != nil {
				yield(popularity.Entry{}, tail)
			}
		}
	}
	upstream := errors.New("upstream")

	tests := map[string]struct {
		id        ID
		in        []popularity.Entry
		tail      error
		wantN     int
		wantOut   *OutOfRangeError
		wantErrIs error
	}{
		"all owned":                {id: "am", in: entries("car", "dog"), wantN: 2},
		"raw case is normalized":   {id: "am", in: entries("  Car "), wantN: 1},
		"separated ranges both ok": {id: "punct", in: entries("1password", "éclair"), wantN: 2},
		"stops at the first miss": {
			id: "am", in: entries("car", "zebra", "dog"), wantN: 1,
			wantOut: &OutOfRangeError{Query: "zebra", Shard: "am", Owner: "sz"},
		},
		"upstream error passes": {id: "am", in: entries("car"), tail: upstream, wantN: 1, wantErrIs: upstream},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var (
				n    int
				last error
			)
			for _, err := range letters.Assert(tc.id, seqOf(tc.in, tc.tail)) {
				if err != nil {
					last = err
					break
				}
				n++
			}
			if n != tc.wantN {
				t.Errorf("Assert yielded %d entries, want %d", n, tc.wantN)
			}
			if tc.wantOut != nil {
				var oor *OutOfRangeError
				if !errors.As(last, &oor) || *oor != *tc.wantOut {
					t.Fatalf("Assert error = %v, want %v", last, tc.wantOut)
				}
				return
			}
			if !errors.Is(last, tc.wantErrIs) {
				t.Errorf("Assert error = %v, want %v", last, tc.wantErrIs)
			}
		})
	}
}

func TestTableAssertStopsWhenConsumerStops(t *testing.T) {
	t.Parallel()

	yielded := 0
	seq := func(yield func(popularity.Entry, error) bool) {
		for _, q := range []string{"a1", "a2", "a3"} {
			yielded++
			if !yield(popularity.Entry{Query: q}, nil) {
				return
			}
		}
	}
	for _, err := range letters.Assert("am", seq) {
		if err != nil {
			t.Fatalf("letters.Assert(%q) first entry error = %v, want nil", "am", err)
		}
		break
	}
	if yielded != 1 {
		t.Errorf("upstream yielded %d entries after an early break, want 1", yielded)
	}
}

func TestReadTable(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("writing %s: %v", path, err)
		}
		return path
	}

	good := write("good.json", `{"table_version":2,"ranges":[{"lo":"","hi":"m","shard":"a"},{"lo":"m","hi":"","shard":"b"}]}`)
	got, err := ReadTable(good)
	if err != nil {
		t.Fatalf("ReadTable(good) = %v, want no error", err)
	}
	if got.Version != 2 || len(got.Ranges) != 2 || got.ShardFor("zebra") != "b" {
		t.Errorf("ReadTable(good) = %+v, want version 2 with two ranges routing zebra to b", got)
	}

	tests := map[string]string{
		"invalid json": write("bad.json", `{"table_version":`),
		"invalid table": write("gap.json",
			`{"table_version":1,"ranges":[{"lo":"","hi":"m","shard":"a"},{"lo":"n","hi":"","shard":"b"}]}`),
		"missing file": filepath.Join(dir, "missing.json"),
	}
	for name, path := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := ReadTable(path); err == nil {
				t.Errorf("ReadTable(%s) = nil error, want one", path)
			}
		})
	}
}
