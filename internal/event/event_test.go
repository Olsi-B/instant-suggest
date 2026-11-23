package event

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

const (
	searchLine = `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"Car Rental"}`
	clickLine  = `{"ts":"2026-11-16T15:02:14.5+01:00","type":"click","q":"car rental"}`
)

var (
	searchEvent = Event{
		Time:  time.Date(2026, 11, 16, 15, 2, 11, 0, time.UTC),
		Type:  Search,
		Query: "Car Rental",
	}
	clickEvent = Event{
		Time:  time.Date(2026, 11, 16, 14, 2, 14, 500_000_000, time.UTC),
		Type:  Click,
		Query: "car rental",
	}
)

// result is what one call to Next returned: an event, or the reason
// its line was rejected.
type result struct {
	event  Event
	line   int
	reason Reason
}

// decodeAll calls Next until the end of input and returns what each
// call gave, failing the test on any error that is not an
// *InvalidError.
func decodeAll(t *testing.T, input string) []result {
	t.Helper()

	d := NewDecoder(strings.NewReader(input))
	var got []result
	for {
		ev, err := d.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			var invalid *InvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("Next() error = %v, want an *InvalidError or io.EOF", err)
			}
			got = append(got, result{line: invalid.Line, reason: invalid.Reason})
			continue
		}
		got = append(got, result{event: ev})
	}
}

func TestDecoder(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		input string
		want  []result
	}{
		"search then click": {
			input: searchLine + "\n" + clickLine + "\n",
			want:  []result{{event: searchEvent}, {event: clickEvent}},
		},
		"last line without a newline": {
			input: searchLine + "\n" + clickLine,
			want:  []result{{event: searchEvent}, {event: clickEvent}},
		},
		"blank lines and CRLF": {
			input: "\n  \r\n" + searchLine + "\r\n\n",
			want:  []result{{event: searchEvent}},
		},
		"empty input": {
			input: "",
			want:  nil,
		},
		"unknown fields are ignored": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"Car Rental","ua":"x"}`,
			want:  []result{{event: searchEvent}},
		},
		"bad lines are skipped, the rest still read": {
			input: searchLine + "\n" + `{"ts":` + "\n" + clickLine + "\n",
			want:  []result{{event: searchEvent}, {line: 2, reason: ReasonSyntax}, {event: clickEvent}},
		},
		"not an object": {
			input: `["search"]`,
			want:  []result{{line: 1, reason: ReasonSyntax}},
		},
		"field of the wrong type": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":7}`,
			want:  []result{{line: 1, reason: ReasonSyntax}},
		},
		"null": {
			input: `null`,
			want:  []result{{line: 1, reason: ReasonTime}},
		},
		"invalid UTF-8": {
			input: "{\"ts\":\"2026-11-16T15:02:11Z\",\"type\":\"search\",\"q\":\"car\xff\"}",
			want:  []result{{line: 1, reason: ReasonEncoding}},
		},
		"missing time": {
			input: `{"type":"search","q":"car"}`,
			want:  []result{{line: 1, reason: ReasonTime}},
		},
		"malformed time": {
			input: `{"ts":"16/11/2026","type":"search","q":"car"}`,
			want:  []result{{line: 1, reason: ReasonTime}},
		},
		"unknown type": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"impression","q":"car"}`,
			want:  []result{{line: 1, reason: ReasonType}},
		},
		"missing query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"blank query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"  "}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"escaped control character in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u0000"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"bidi override in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"moc.elgoog\u202e"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"zero-width space in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u200brental"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"byte order mark in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\ufeff"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"line separator in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u2028rental"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"paragraph separator in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u2029rental"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"Hangul filler in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u3164"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"Hangul choseong filler in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u115f"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"halfwidth Hangul filler in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\uffa0"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"combining grapheme joiner in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u034frental"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"Braille blank in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u2800"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"tag characters in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"\ud83c\udff4\udb40\udc67\udb40\udc62\udb40\udc65\udb40\udc6e\udb40\udc67\udb40\udc7f"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"variation selector in query is allowed": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"\u2764\ufe0f"}`,
			want: []result{{event: Event{
				Time: searchEvent.Time, Type: Search, Query: "\u2764\ufe0f",
			}}},
		},
		"no-break space in query is allowed": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\u00a0rental"}`,
			want: []result{{event: Event{
				Time: searchEvent.Time, Type: Search, Query: "car\u00a0rental",
			}}},
		},
		"zero-width non-joiner in query is allowed": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"می\u200cخواهم"}`,
			want: []result{{event: Event{
				Time: searchEvent.Time, Type: Search, Query: "می\u200cخواهم",
			}}},
		},
		"zero-width joiner in query is allowed": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"👩\u200d💻"}`,
			want: []result{{event: Event{
				Time: searchEvent.Time, Type: Search, Query: "👩\u200d💻",
			}}},
		},
		"byte order mark before the first line is ignored": {
			input: "\ufeff" + searchLine + "\n" + clickLine + "\n",
			want:  []result{{event: searchEvent}, {event: clickEvent}},
		},
		"byte order mark before a blank first line is ignored": {
			input: "\ufeff\n" + searchLine + "\n",
			want:  []result{{event: searchEvent}},
		},
		"byte order mark on a later line is not": {
			input: searchLine + "\n\ufeff" + clickLine + "\n",
			want:  []result{{event: searchEvent}, {line: 2, reason: ReasonSyntax}},
		},
		"escaped lone surrogate in query": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\ud800"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"query at the limit": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"` + strings.Repeat("a", MaxQueryBytes) + `"}`,
			want: []result{{event: Event{
				Time: searchEvent.Time, Type: Search, Query: strings.Repeat("a", MaxQueryBytes),
			}}},
		},
		"query over the limit": {
			input: `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"` + strings.Repeat("a", MaxQueryBytes+1) + `"}`,
			want:  []result{{line: 1, reason: ReasonQuery}},
		},
		"overlong line is skipped through its newline": {
			input: strings.Repeat("x", 3*maxLine) + "\n" + searchLine + "\n",
			want:  []result{{line: 1, reason: ReasonTooLong}, {event: searchEvent}},
		},
		"overlong last line without a newline": {
			input: searchLine + "\n" + strings.Repeat("x", maxLine+1),
			want:  []result{{event: searchEvent}, {line: 2, reason: ReasonTooLong}},
		},
		"line of exactly the limit is read": {
			input: searchLine + strings.Repeat(" ", maxLine-len(searchLine)) + "\n" + clickLine,
			want:  []result{{event: searchEvent}, {event: clickEvent}},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := decodeAll(t, tc.input)
			if !slices.EqualFunc(got, tc.want, func(a, b result) bool {
				return a.event.Time.Equal(b.event.Time) && a.event.Type == b.event.Type &&
					a.event.Query == b.event.Query &&
					a.line == b.line && a.reason == b.reason
			}) {
				t.Errorf("decoding %q gave %+v, want %+v", tc.input, got, tc.want)
			}
		})
	}
}

func TestDecoderTimeIsUTC(t *testing.T) {
	t.Parallel()

	ev, err := NewDecoder(strings.NewReader(clickLine)).Next()
	if err != nil {
		t.Fatalf("Next() on %q error = %v, want none", clickLine, err)
	}
	if ev.Time.Location() != time.UTC {
		t.Errorf("Next() on %q gave Time in %v, want UTC", clickLine, ev.Time.Location())
	}
}

func TestDecoderInvalidErrorHidesQuery(t *testing.T) {
	t.Parallel()

	const secret = "12 private lane"
	input := `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"` + secret + `\u0007"}`
	_, err := NewDecoder(strings.NewReader(input)).Next()
	if err == nil {
		t.Fatalf("Next() on a query with a control character error = nil, want an *InvalidError")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("Next() error = %q, which quotes the query", err)
	}
}

func TestDecoderSyntaxErrorHidesLine(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		// encoding/json quotes the character it stopped at.
		"trailing garbage":        `{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car"}Ж`,
		"unquoted value":          `{"ts":"2026-11-16T15:02:11Z","type":"search","q":Ж}`,
		"field of the wrong type": `{"ts":"2026-11-16T15:02:11Z","type":"search","q":{"Ж":1}}`,
		"not an object":           `["Ж"]`,
	}

	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := NewDecoder(strings.NewReader(input)).Next()
			invalid, ok := errors.AsType[*InvalidError](err)
			if !ok || invalid.Reason != ReasonSyntax {
				t.Fatalf("Next() on %q error = %v, want an *InvalidError with reason %q", input, err, ReasonSyntax)
			}
			if strings.Contains(err.Error(), "Ж") {
				t.Errorf("Next() on %q error = %q, which quotes the line", input, err)
			}
		})
	}
}

func TestDecoderReadErrorIsFinal(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("disk on fire")
	d := NewDecoder(io.MultiReader(strings.NewReader(searchLine+"\n"), iotest.ErrReader(wantErr)))

	if _, err := d.Next(); err != nil {
		t.Fatalf("first Next() error = %v, want the first event", err)
	}
	for i := range 2 {
		if _, err := d.Next(); !errors.Is(err, wantErr) {
			t.Fatalf("Next() call %d after a read failure error = %v, want %v", i+2, err, wantErr)
		}
	}
}

func TestFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, name := range []string{"15/b.jsonl", "15/a.jsonl", "09/a.jsonl", "09/notes.txt", "a.jsonl"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("MkdirAll(%q) error = %v, want none", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatalf("WriteFile(%q) error = %v, want none", path, err)
		}
	}
	empty := filepath.Join(dir, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatalf("Mkdir(%q) error = %v, want none", empty, err)
	}

	tests := map[string]struct {
		path    string
		want    []string
		wantErr bool
	}{
		"directory, at any depth, in order": {
			path: dir,
			want: []string{
				filepath.Join(dir, "09/a.jsonl"),
				filepath.Join(dir, "15/a.jsonl"),
				filepath.Join(dir, "15/b.jsonl"),
				filepath.Join(dir, "a.jsonl"),
			},
		},
		"a file is itself":         {path: filepath.Join(dir, "09/notes.txt"), want: []string{filepath.Join(dir, "09/notes.txt")}},
		"directory with no events": {path: empty, wantErr: true},
		"missing path":             {path: filepath.Join(dir, "missing"), wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := Files(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Files(%q) error = %v, want error %t", tc.path, err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Files(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

// FuzzDecoder checks that no input makes the decoder panic or stall,
// and that every event it returns holds the guarantees Event documents.
func FuzzDecoder(f *testing.F) {
	f.Add([]byte(searchLine + "\n" + clickLine + "\n"))
	f.Add([]byte(searchLine + "\n{\"ts\":\n" + clickLine))
	f.Add([]byte(`{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car\ud800"}`))
	f.Add([]byte("\xff\n\n\r\n"))
	f.Add([]byte(strings.Repeat("x", maxLine+10) + "\n" + searchLine))

	f.Fuzz(func(t *testing.T, data []byte) {
		d := NewDecoder(strings.NewReader(string(data)))
		lastLine := 0
		// Every call consumes at least one line, so the input bounds the
		// number of calls; more means the decoder is not advancing.
		for range strings.Count(string(data), "\n") + 2 {
			ev, err := d.Next()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				var invalid *InvalidError
				if !errors.As(err, &invalid) {
					t.Fatalf("Next() error = %v, want an *InvalidError or io.EOF from an in-memory reader", err)
				}
				if invalid.Line <= lastLine {
					t.Fatalf("Next() rejected line %d after line %d", invalid.Line, lastLine)
				}
				lastLine = invalid.Line
				continue
			}
			if err := ValidateQuery(ev.Query); err != nil {
				t.Fatalf("Next() returned query %q: %v", ev.Query, err)
			}
			if ev.Type != Search && ev.Type != Click {
				t.Fatalf("Next() returned type %q", ev.Type)
			}
			if ev.Time.Location() != time.UTC {
				t.Fatalf("Next() returned time %v, not in UTC", ev.Time)
			}
		}
		t.Fatalf("Next() did not reach io.EOF within one call per line of %d bytes of input", len(data))
	})
}

func TestAppendLine(t *testing.T) {
	t.Parallel()

	// Decoded times are in UTC, so an event in another zone round-trips
	// to the same instant there.
	paris := time.FixedZone("CET", 3600)
	tests := map[string]struct {
		in   Event
		want Event
	}{
		"search": {in: searchEvent, want: searchEvent},
		"click":  {in: clickEvent, want: clickEvent},
		"other zone": {
			in:   Event{Time: time.Date(2026, 11, 16, 16, 2, 11, 0, paris), Type: Search, Query: "Car Rental"},
			want: searchEvent,
		},
		"characters JSON escapes": {
			in:   Event{Time: searchEvent.Time, Type: Search, Query: `"a" <b> & \c`},
			want: Event{Time: searchEvent.Time, Type: Search, Query: `"a" <b> & \c`},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			line, err := AppendLine([]byte("prefix\n"), tc.in)
			if err != nil {
				t.Fatalf("AppendLine(%+v) error = %v, want none", tc.in, err)
			}
			got := decodeAll(t, string(line))
			want := []result{{line: 1, reason: ReasonSyntax}, {event: tc.want}}
			if !slices.EqualFunc(got, want, func(a, b result) bool {
				return a.line == b.line && a.reason == b.reason && a.event.Type == b.event.Type &&
					a.event.Query == b.event.Query && a.event.Time.Equal(b.event.Time)
			}) {
				t.Errorf("decoding AppendLine(%+v) = %+v, want %+v", tc.in, got, want)
			}
		})
	}
}

func TestAppendLineRejects(t *testing.T) {
	t.Parallel()

	tests := map[string]Event{
		"unknown type":  {Time: searchEvent.Time, Type: "view", Query: "car"},
		"blank query":   {Time: searchEvent.Time, Type: Search, Query: " "},
		"control":       {Time: searchEvent.Time, Type: Search, Query: "car\x00"},
		"invisible":     {Time: searchEvent.Time, Type: Search, Query: "car\u200b"},
		"invalid UTF-8": {Time: searchEvent.Time, Type: Search, Query: "car\xff"},
		"long query":    {Time: searchEvent.Time, Type: Search, Query: strings.Repeat("a", MaxQueryBytes+1)},
		"year 10000":    {Time: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC), Type: Search, Query: "car"},
		"negative year": {Time: time.Date(-1, 1, 1, 0, 0, 0, 0, time.UTC), Type: Search, Query: "car"},
	}

	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := []byte("kept")
			got, err := AppendLine(b, in)
			if err == nil {
				t.Fatalf("AppendLine(%+v) error = nil, want one", in)
			}
			if string(got) != "kept" {
				t.Errorf("AppendLine(%+v) returned %q, want the input %q unchanged", in, got, "kept")
			}
		})
	}
}

// FuzzAppendLine checks that every event AppendLine accepts decodes
// back to itself, so a writer can never capture a line the build
// rejects.
func FuzzAppendLine(f *testing.F) {
	f.Add(searchEvent.Time.UnixNano(), string(Search), "car rental")
	f.Add(int64(0), string(Click), `"< >"`)
	f.Add(int64(-1), "view", "\xff")

	f.Fuzz(func(t *testing.T, nanos int64, typ, query string) {
		in := Event{Time: time.Unix(0, nanos).UTC(), Type: Type(typ), Query: query}
		line, err := AppendLine(nil, in)
		if err != nil {
			return
		}
		got, err := NewDecoder(strings.NewReader(string(line))).Next()
		if err != nil {
			t.Fatalf("decoding AppendLine(%+v) = %q: error = %v, want none", in, line, err)
		}
		if !got.Time.Equal(in.Time) || got.Type != in.Type || got.Query != in.Query {
			t.Fatalf("decoding AppendLine(%+v) = %+v, want the same event", in, got)
		}
	})
}
