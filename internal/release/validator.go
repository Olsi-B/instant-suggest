package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

// Validator checks a corpus, one line at a time, against what the gate
// publishes: a popularity header carrying generated_at, then entries
// whose queries are present, normalized and strictly ascending
// byte-wise, with finite non-negative scores. Blank lines and space
// around a line are allowed anywhere.
//
// Publish validates every corpus it publishes with one. A reader that
// relies on those rules, such as shard.Plan, checks with one too, so
// the rules live here alone. The zero value is ready to use; a
// Validator is not safe for concurrent use.
type Validator struct {
	headerSeen  bool
	header      popularity.Header
	generatedAt time.Time
	entries     int
	prev        string
}

// Line checks the next line of the corpus. It returns the entry the
// line holds and true, or false for a blank line or the header. The
// error says what the line breaks, without its position, which the
// caller knows; after an error the Validator is not to be used again.
func (v *Validator) Line(line []byte) (popularity.Entry, bool, error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return popularity.Entry{}, false, nil
	}
	if !v.headerSeen {
		if err := v.readHeader(line); err != nil {
			return popularity.Entry{}, false, err
		}
		v.headerSeen = true
		return popularity.Entry{}, false, nil
	}

	var e popularity.Entry
	if err := json.Unmarshal(line, &e); err != nil {
		return popularity.Entry{}, false, err
	}
	switch {
	case e.Query == "":
		return popularity.Entry{}, false, errNoQuery
	case e.Query != suggest.Normalize(e.Query):
		return popularity.Entry{}, false, fmt.Errorf("%w: %q", errNotNormalized, e.Query)
	case v.entries > 0 && e.Query <= v.prev:
		return popularity.Entry{}, false, fmt.Errorf("%w: %q after %q", errOutOfOrder, e.Query, v.prev)
	case math.IsNaN(e.Score) || math.IsInf(e.Score, 0) || e.Score < 0:
		return popularity.Entry{}, false, fmt.Errorf("%w: %v for %q", errBadScore, e.Score, e.Query)
	}
	v.prev = e.Query
	v.entries++
	return e, true, nil
}

// readHeader decodes and checks the header line.
func (v *Validator) readHeader(line []byte) error {
	var h popularity.Header
	if err := json.Unmarshal(line, &h); err != nil {
		return err
	}
	if h.Format != popularityFormat {
		return fmt.Errorf("%w: format is %q", errNoHeader, h.Format)
	}
	at, err := time.Parse(time.RFC3339, h.GeneratedAt)
	if err != nil {
		return fmt.Errorf("%w: %q", errNoGeneratedAt, h.GeneratedAt)
	}
	// Kept in the header's own offset: the id carries the as-of date
	// the writer meant, and converting to UTC would move a positive
	// offset's midnight to the day before.
	v.header, v.generatedAt = h, at
	return nil
}

// Finish reports a corpus that ended without a header. It is called
// once every line has been passed to Line.
func (v *Validator) Finish() error {
	if !v.headerSeen {
		return errNoHeader
	}
	return nil
}

// Header returns the corpus's header, once Line has read it.
func (v *Validator) Header() popularity.Header { return v.header }

// GeneratedAt returns the header's generated_at, in its own offset.
func (v *Validator) GeneratedAt() time.Time { return v.generatedAt }

// Entries returns how many entries Line has accepted.
func (v *Validator) Entries() int { return v.entries }
