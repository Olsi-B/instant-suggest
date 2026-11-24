// Package event defines the raw search and click events the offline
// popularity build starts from, the encoder that captures them
// (AppendLine) and a streaming decoder for the JSONL files they are
// captured in, one event per line:
//
//	{"ts":"2026-11-16T15:02:11Z","type":"search","q":"car rental"}
//	{"ts":"2026-11-16T15:02:14Z","type":"click","q":"car rental"}
//
// Events come from the network, so the decoder treats every line as
// hostile: a line is bounded in length, must be valid UTF-8, and its
// query must hold no control character and no invisible one. A line that
// fails is reported and skipped, never fatal, because one bad writer must not
// cost a whole day of activity. Nothing here is on the serving path.
package event

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"instant-suggest/internal/jsonlfile"
)

const (
	// MaxQueryBytes is the longest query, in bytes as captured, that an
	// event may carry. Queries average ~20 characters, such as
	// "cheap flights to rome"; anything near this long is pasted text,
	// not something to suggest.
	MaxQueryBytes = 256

	// bom is the UTF-8 byte order mark some writers put at the start of
	// a file.
	bom = "\ufeff"

	// maxLine is the longest line, without its newline, that the decoder
	// reads. It is well above the longest valid event, so a line this
	// long is already invalid; the bound is what keeps one hostile line
	// from being buffered whole.
	maxLine = 4 << 10
)

// Type says what a user did.
type Type string

// The event types.
const (
	// Search is a query submitted for results.
	Search Type = "search"
	// Click is a click on one of a query's results.
	Click Type = "click"
)

// Event is one search or click.
type Event struct {
	// Time is when the event happened, in UTC.
	Time time.Time
	Type Type
	// Query is as the user typed it, not normalized. It is valid UTF-8
	// of at most MaxQueryBytes, holds no control character and no
	// invisible one (see invisible), and is not all space.
	Query string
}

// wireEvent is an event line as it appears in the file. Fields it does
// not name are ignored, so writers can add some before readers use them.
type wireEvent struct {
	TS    string `json:"ts"`
	Type  string `json:"type"`
	Query string `json:"q"`
}

// Reason classifies why a line is not a valid event, so a caller can
// count rejections by cause.
type Reason string

// The reasons a line is rejected.
const (
	// ReasonTooLong is a line longer than the decoder reads.
	ReasonTooLong Reason = "too_long"
	// ReasonEncoding is a line that is not valid UTF-8.
	ReasonEncoding Reason = "encoding"
	// ReasonSyntax is a line that is not a JSON object of string fields.
	ReasonSyntax Reason = "syntax"
	// ReasonTime is a missing or malformed "ts".
	ReasonTime Reason = "time"
	// ReasonType is a missing or unknown "type".
	ReasonType Reason = "type"
	// ReasonQuery is a missing, blank, overlong or unprintable "q".
	ReasonQuery Reason = "query"
)

// InvalidError reports a line that is not a valid event. The decoder
// that returned it can be called again to continue past the line.
//
// Its message never quotes the line, which holds what a user typed.
type InvalidError struct {
	// Line is the 1-based line number in the input.
	Line   int
	Reason Reason
	Err    error
}

// Error describes the line by number and reason, never by content.
func (e *InvalidError) Error() string {
	return fmt.Sprintf("line %d: invalid event (%s): %v", e.Line, e.Reason, e.Err)
}

// Unwrap returns the cause, which, like Error, never quotes the line.
func (e *InvalidError) Unwrap() error { return e.Err }

// Decoder reads events from a stream one line at a time, holding no
// more than one line.
type Decoder struct {
	r    *bufio.Reader
	line int
	err  error // the error that ended the input, returned from then on
}

// NewDecoder returns a decoder reading from r.
func NewDecoder(r io.Reader) *Decoder {
	// One byte over maxLine, so a line of exactly maxLine bytes fits
	// with its newline.
	return &Decoder{r: bufio.NewReaderSize(r, maxLine+1)}
}

// Next returns the next event, skipping blank lines.
//
// A line that is not a valid event is returned as an *InvalidError; the
// decoder has moved past it, and calling Next again continues with the
// line after. At the end of the input Next returns io.EOF. Any other
// error comes from reading the input and is returned by every later
// call too.
func (d *Decoder) Next() (Event, error) {
	for {
		line, tooLong, err := d.readLine()
		if err != nil {
			return Event{}, err
		}
		if tooLong {
			return Event{}, &InvalidError{
				Line:   d.line,
				Reason: ReasonTooLong,
				Err:    fmt.Errorf("line is over %d bytes", maxLine),
			}
		}
		// bytes.TrimSpace does not count a BOM as space, and json.Unmarshal
		// rejects it, so without this a BOM costs each file its first event.
		if d.line == 1 {
			line = bytes.TrimPrefix(line, []byte(bom))
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		ev, reason, err := parse(line)
		if err != nil {
			return Event{}, &InvalidError{Line: d.line, Reason: reason, Err: err}
		}
		return ev, nil
	}
}

// readLine returns the next line without its newline. A line too long
// for the buffer is discarded through its newline and reported as
// tooLong, so the line after it can still be read.
func (d *Decoder) readLine() (line []byte, tooLong bool, err error) {
	if d.err != nil {
		return nil, false, d.err
	}

	line, err = d.r.ReadSlice('\n')
	for errors.Is(err, bufio.ErrBufferFull) {
		tooLong = true
		_, err = d.r.ReadSlice('\n')
	}
	switch {
	case err == nil:
	case errors.Is(err, io.EOF) && (len(line) > 0 || tooLong):
		// The last line has no newline. It is read like any other; the
		// next call reports the end.
		d.err = io.EOF
	default:
		d.err = err
		return nil, false, err
	}

	d.line++
	if tooLong {
		return nil, true, nil
	}
	return line, false, nil
}

// parse decodes one non-blank line into an event, or says why it is
// not one.
func parse(line []byte) (Event, Reason, error) {
	// encoding/json would replace invalid UTF-8 with U+FFFD and carry on,
	// so it is checked on the raw bytes first.
	if !utf8.Valid(line) {
		return Event{}, ReasonEncoding, errors.New("line is not valid UTF-8")
	}

	var w wireEvent
	if err := json.Unmarshal(line, &w); err != nil {
		return Event{}, ReasonSyntax, syntaxError(err)
	}

	ts, err := time.Parse(time.RFC3339Nano, w.TS)
	if err != nil {
		return Event{}, ReasonTime, errors.New(`"ts" is not an RFC 3339 time`)
	}

	typ := Type(w.Type)
	if err := ValidateType(typ); err != nil {
		return Event{}, ReasonType, err
	}

	if err := ValidateQuery(w.Query); err != nil {
		return Event{}, ReasonQuery, err
	}

	return Event{Time: ts.UTC(), Type: typ, Query: w.Query}, "", nil
}

// syntaxError says why json.Unmarshal rejected a line without quoting
// it: a *json.SyntaxError's message holds the character the parse
// stopped at, which is user input. The cause is sealed rather than
// wrapped, since wrapping would carry that message along.
func syntaxError(err error) error {
	if se, ok := errors.AsType[*json.SyntaxError](err); ok {
		return fmt.Errorf("line is not valid JSON at byte %d", se.Offset)
	}
	if te, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && te.Field != "" {
		return fmt.Errorf("%q is not a string", te.Field)
	}
	return errors.New("line is not a JSON object of string fields")
}

// ValidateType reports why t is not an event type, if it is not.
func ValidateType(t Type) error {
	if t != Search && t != Click {
		return fmt.Errorf(`"type" is not %q or %q`, Search, Click)
	}
	return nil
}

// ValidateQuery reports why q cannot be an event's query, if it cannot:
// blank, over MaxQueryBytes, or holding a control or invisible
// character, U+FFFD or invalid UTF-8. Its message never quotes q, so it
// can be returned to whoever sent it.
func ValidateQuery(q string) error {
	switch {
	case strings.TrimSpace(q) == "":
		return errors.New(`"q" is missing or blank`)
	case len(q) > MaxQueryBytes:
		return fmt.Errorf(`"q" is over %d bytes`, MaxQueryBytes)
	}
	for _, r := range q {
		// The line is valid UTF-8, so RuneError here is either a literal
		// U+FFFD or what encoding/json made of an escaped lone surrogate.
		// Neither is something a user meant to search for.
		if r == utf8.RuneError {
			return errors.New(`"q" holds U+FFFD or an unpaired surrogate`)
		}
		if unicode.IsControl(r) {
			return errors.New(`"q" holds a control character`)
		}
		if invisible(r) {
			return fmt.Errorf(`"q" holds the invisible character %U`, r)
		}
	}
	return nil
}

// invisible reports whether r renders as nothing, or as blank space
// that is not a space character. A query holding one can be served as a
// suggestion that displays as other text than it is, or exactly like
// another query, so "car" plus a filler becomes a second "car".
//
// That is every format character (bidi overrides such as U+202E,
// zero-width space U+200B, the BOM), the line and paragraph separators,
// the characters Unicode lists as default-ignorable outside those
// categories (the Hangul fillers U+115F, U+1160, U+3164 and U+FFA0, the
// combining grapheme joiner U+034F), and the Braille blank U+2800.
//
// ZWNJ and ZWJ are allowed: Persian and the Indic scripts need ZWNJ to
// spell words, and ZWJ joins emoji sequences. So are the variation
// selectors, which pick an emoji's presentation. The tag characters are
// format characters and are rejected, so a subdivision flag such as
// England's is not a valid query.
//
// Space characters other than U+0020, such as the no-break space U+00A0,
// are allowed: they render as space and are typed in real queries.
func invisible(r rune) bool {
	switch r {
	case '\u200c', '\u200d':
		return false
	case '\u2800':
		return true
	}
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point)
}

// AppendLine appends e to b as one line of the capture format, newline
// included, which a Decoder reads back as e in UTC. An event a Decoder
// would reject is an error and b is returned unchanged: an unknown
// type, a query ValidateQuery rejects, or a time outside the years 0
// through 9999, which RFC 3339 cannot write.
func AppendLine(b []byte, e Event) ([]byte, error) {
	if err := ValidateType(e.Type); err != nil {
		return b, err
	}
	if err := ValidateQuery(e.Query); err != nil {
		return b, err
	}
	if y := e.Time.UTC().Year(); y < 0 || y > 9999 {
		return b, fmt.Errorf("time is in year %d, outside 0 through 9999", y)
	}
	line, err := json.Marshal(wireEvent{
		TS:    e.Time.UTC().Format(time.RFC3339Nano),
		Type:  string(e.Type),
		Query: e.Query,
	})
	if err != nil {
		return b, fmt.Errorf("encode event: %w", err)
	}
	return append(append(b, line...), '\n'), nil
}

// Files returns the event files path names: path itself if it is a
// file, otherwise every .jsonl file beneath the directory, at any
// depth, in lexical order, as jsonlfile.Under finds them. Events are
// captured as <day>/<hour>/<writer>.jsonl, so a day's directory names
// all of that day's files. A directory holding none is
// jsonlfile.ErrNoFiles.
func Files(path string) ([]string, error) {
	return jsonlfile.Under(path)
}
