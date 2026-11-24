package release

import (
	"errors"
	"testing"

	"instant-suggest/internal/popularity"
)

func TestValidator(t *testing.T) {
	t.Parallel()

	var v Validator
	lines := []struct {
		line   string
		want   popularity.Entry
		wantOK bool
	}{
		{line: "  "},
		{line: header},
		{line: `{"q":"apple","score":2,"days":{"2026-08-07":2}}`, want: popularity.Entry{Query: "apple", Score: 2}, wantOK: true},
		{line: ""},
		{line: ` {"q":"banana","score":0} `, want: popularity.Entry{Query: "banana"}, wantOK: true},
	}
	for _, l := range lines {
		got, ok, err := v.Line([]byte(l.line))
		if err != nil || ok != l.wantOK || got != l.want {
			t.Errorf("Line(%q) = %+v, %t, %v; want %+v, %t, no error", l.line, got, ok, err, l.want, l.wantOK)
		}
	}
	if err := v.Finish(); err != nil {
		t.Errorf("Finish() = %v, want no error", err)
	}
	if got := v.Header(); got.Format != "popularity" || got.GeneratedAt != "2026-08-07T00:00:00Z" {
		t.Errorf("Header() = %+v, want the corpus's", got)
	}
	if got := v.GeneratedAt().Format("2006-01-02"); got != "2026-08-07" {
		t.Errorf("GeneratedAt() = %s, want 2026-08-07", got)
	}
	if got := v.Entries(); got != 2 {
		t.Errorf("Entries() = %d, want 2", got)
	}
}

func TestValidatorErrors(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		lines   []string
		wantErr error // nil means any error
	}{
		"entry before the header": {lines: []string{`{"q":"apple","score":1}`}, wantErr: errNoHeader},
		"another format":          {lines: []string{`{"format":"rollup","version":1}`}, wantErr: errNoHeader},
		"no generated_at":         {lines: []string{`{"format":"popularity","version":1}`}, wantErr: errNoGeneratedAt},
		"second header":           {lines: []string{header, header}, wantErr: errNoQuery},
		"not normalized":          {lines: []string{header, `{"q":"Apple","score":1}`}, wantErr: errNotNormalized},
		"out of order":            {lines: []string{header, `{"q":"b","score":1}`, `{"q":"a","score":1}`}, wantErr: errOutOfOrder},
		"duplicate":               {lines: []string{header, `{"q":"a","score":1}`, `{"q":"a","score":1}`}, wantErr: errOutOfOrder},
		"negative score":          {lines: []string{header, `{"q":"a","score":-1}`}, wantErr: errBadScore},
		"malformed":               {lines: []string{header, `{"q":`}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var v Validator
			var err error
			for _, line := range tc.lines {
				if _, _, err = v.Line([]byte(line)); err != nil {
					break
				}
			}
			if err == nil || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Errorf("Line(%q) error = %v, want %v", tc.lines[len(tc.lines)-1], err, tc.wantErr)
			}
		})
	}
}

func TestValidatorFinishWithoutHeader(t *testing.T) {
	t.Parallel()

	var v Validator
	if _, _, err := v.Line([]byte("\n")); err != nil {
		t.Fatalf("Line(blank) = %v, want no error", err)
	}
	if err := v.Finish(); !errors.Is(err, errNoHeader) {
		t.Errorf("Finish() with no header = %v, want %v", err, errNoHeader)
	}
}
