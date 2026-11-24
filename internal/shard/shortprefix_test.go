package shard

import (
	"encoding/json"
	"slices"
	"testing"

	"instant-suggest/internal/suggest"
)

func TestShortPrefix(t *testing.T) {
	t.Parallel()

	p := NewShortPrefix(2, 2)
	for _, e := range []struct {
		key   string
		score float64
	}{
		{"car", 3}, {"cat", 5}, {"cab", 1}, {"dog", 4}, {"é", 2}, {"cat", 6},
	} {
		p.Add(e.key, e.score)
	}

	tests := map[string]struct {
		prefix string
		k      int
		want   []suggest.Completion
		wantOK bool
	}{
		"empty prefix ranks everything":   {prefix: "", k: 2, want: []suggest.Completion{{Query: "cat", Score: 6}, {Query: "dog", Score: 4}}, wantOK: true},
		"one byte":                        {prefix: "c", k: 2, want: []suggest.Completion{{Query: "cat", Score: 6}, {Query: "car", Score: 3}}, wantOK: true},
		"two bytes":                       {prefix: "ca", k: 1, want: []suggest.Completion{{Query: "cat", Score: 6}}, wantOK: true},
		"multi-byte character at depth":   {prefix: "é", k: 2, want: []suggest.Completion{{Query: "é", Score: 2}}, wantOK: true},
		"covered prefix with no hits":     {prefix: "x", k: 2, want: nil, wantOK: true},
		"cut inside a character is unset": {prefix: "\xc3", k: 2, want: nil, wantOK: true},
		"beyond depth":                    {prefix: "cat", k: 2, want: nil, wantOK: false},
		"non-positive k":                  {prefix: "c", k: 0, want: nil, wantOK: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, ok := p.TopK(tc.prefix, tc.k)
			if ok != tc.wantOK || !slices.Equal(got, tc.want) {
				t.Errorf("TopK(%q, %d) = %v, %v; want %v, %v", tc.prefix, tc.k, got, ok, tc.want, tc.wantOK)
			}
		})
	}

	t.Run("result is the caller's", func(t *testing.T) {
		t.Parallel()
		got, _ := p.TopK("c", 2)
		got[0].Query = "changed"
		again, _ := p.TopK("c", 2)
		if again[0].Query != "cat" {
			t.Errorf("mutating a TopK result changed the table: %v", again)
		}
	})
}

func TestShortPrefixJSONRoundTrip(t *testing.T) {
	t.Parallel()

	p := NewShortPrefix(1, 3)
	p.Add("car", 3)
	p.Add("cat", 5)
	p.Add("dog", 4)

	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	var back ShortPrefix
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatalf("Unmarshal(%s) = %v", data, err)
	}
	for _, prefix := range []string{"", "c", "d"} {
		got, _ := back.TopK(prefix, 3)
		want, _ := p.TopK(prefix, 3)
		if !slices.Equal(got, want) {
			t.Errorf("after round trip TopK(%q) = %v, want %v", prefix, got, want)
		}
	}

	// A hand-edited file is re-ranked and bounded rather than trusted.
	edited := `{"depth":1,"k":1,"prefixes":{"c":[{"query":"car","score":3},{"query":"cat","score":5}]}}`
	var from ShortPrefix
	if err := json.Unmarshal([]byte(edited), &from); err != nil {
		t.Fatalf("Unmarshal(edited) = %v", err)
	}
	if got, _ := from.TopK("c", 5); !slices.Equal(got, []suggest.Completion{{Query: "cat", Score: 5}}) {
		t.Errorf("edited table TopK(\"c\") = %v, want the single best entry", got)
	}

	for name, bad := range map[string]string{
		"prefix longer than depth": `{"depth":1,"k":1,"prefixes":{"ca":[]}}`,
		"k below one":              `{"depth":1,"k":0,"prefixes":{}}`,
		"not json":                 `{`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var sp ShortPrefix
			if err := json.Unmarshal([]byte(bad), &sp); err == nil {
				t.Errorf("Unmarshal(%s) = nil error, want one", bad)
			}
		})
	}
}
