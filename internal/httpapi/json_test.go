package httpapi

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"instant-suggest/internal/suggest"
)

// encodeJSON is what the handler used to do, and remains the definition
// of the bytes it must still produce.
func encodeJSON(t *testing.T, v any) []byte {
	t.Helper()

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		t.Fatalf("json.Encode(%#v) = %v, want no error", v, err)
	}
	return buf.Bytes()
}

// trickyStrings exercises every branch of appendJSONString.
var trickyStrings = []string{
	"",
	"car rental",
	"m&m recipes",
	"a<b>c",
	`quote"inside`,
	`back\slash`,
	"tab\there",
	"new\nline",
	"carriage\rreturn",
	"\x00\x01\x1f",
	"\x08\x0c",
	"\x7f",
	"café",
	"日本語",
	"\u2028 and \u2029",
	"emoji 🍰",
	string([]byte{0xff, 0xfe}),
	"ok" + string([]byte{0x80}) + "tail",
	"mixed <&> café \x01 end",
}

// TestResponseBytesMatchEncodingJSON is the contract that makes the
// hand-written writers a performance change and nothing more.
func TestResponseBytesMatchEncodingJSON(t *testing.T) {
	t.Parallel()

	t.Run("suggest bodies", func(t *testing.T) {
		t.Parallel()

		for _, s := range trickyStrings {
			body := suggestResponse{
				Prefix: s,
				Results: []suggest.Completion{
					{Query: s, Score: 98213},
					{Query: "plain", Score: 0.5},
				},
			}

			rec := httptest.NewRecorder()
			writeSuggest(rec, body)

			if got, want := rec.Body.Bytes(), encodeJSON(t, body); !bytes.Equal(got, want) {
				t.Errorf("writeSuggest with prefix %q wrote\n %q\nwant %q", s, got, want)
			}
		}
	})

	t.Run("error bodies", func(t *testing.T) {
		t.Parallel()

		for _, s := range trickyStrings {
			rec := httptest.NewRecorder()
			writeError(rec, http.StatusBadRequest, s)

			want := encodeJSON(t, errorResponse{Error: s})
			if got := rec.Body.Bytes(); !bytes.Equal(got, want) {
				t.Errorf("writeError(%q) wrote\n %q\nwant %q", s, got, want)
			}
		}
	})

	t.Run("scores", func(t *testing.T) {
		t.Parallel()

		scores := []float64{
			0, -0, 1, -1, 0.5, -3.25, 98213, 1e-7, 1e-6, 1e20, 1e21,
			math.MaxFloat64, math.SmallestNonzeroFloat64, 1.0 / 3.0,
		}

		for _, score := range scores {
			body := suggestResponse{Prefix: "p", Results: []suggest.Completion{{Query: "q", Score: score}}}

			rec := httptest.NewRecorder()
			writeSuggest(rec, body)

			if got, want := rec.Body.Bytes(), encodeJSON(t, body); !bytes.Equal(got, want) {
				t.Errorf("writeSuggest with score %v wrote\n %q\nwant %q", score, got, want)
			}
		}
	})

	t.Run("nil results write an empty array", func(t *testing.T) {
		t.Parallel()

		rec := httptest.NewRecorder()
		writeSuggest(rec, suggestResponse{Prefix: "car"})

		want := encodeJSON(t, suggestResponse{Prefix: "car", Results: []suggest.Completion{}})
		if got := rec.Body.Bytes(); !bytes.Equal(got, want) {
			t.Errorf("writeSuggest with nil Results wrote %q, want %q", got, want)
		}
	})
}

// TestAppendJSONStringAppends checks the writers can build a body in
// one buffer: the helper must extend what it is given, not replace it.
func TestAppendJSONStringAppends(t *testing.T) {
	t.Parallel()

	got := appendJSONString([]byte("prefix:"), "car")
	if want := `prefix:"car"`; string(got) != want {
		t.Errorf("appendJSONString([]byte(%q), %q) = %q, want %q", "prefix:", "car", got, want)
	}
}

// FuzzAppendJSONString is the real guard on the escaper: for any input,
// including invalid UTF-8, it must agree with encoding/json.
func FuzzAppendJSONString(f *testing.F) {
	for _, s := range trickyStrings {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, s string) {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(%q) = %v, want no error", s, err)
		}
		if got := appendJSONString(nil, s); !bytes.Equal(got, want) {
			t.Fatalf("appendJSONString(nil, %q) = %q, want %q", s, got, want)
		}
	})
}

// FuzzWriteSuggest covers the whole body, so field order and separators
// are held to encoding/json too, not just the escaping.
func FuzzWriteSuggest(f *testing.F) {
	f.Add("car", "car rental", 98213.0)
	f.Add("", "", 0.0)
	f.Add("<&>", "caf\u00e9", 1e-7)

	f.Fuzz(func(t *testing.T, prefix, query string, score float64) {
		if math.IsNaN(score) || math.IsInf(score, 0) {
			t.Skip("JSON has no literal for these, and a score never is one")
		}

		body := suggestResponse{Prefix: prefix, Results: []suggest.Completion{{Query: query, Score: score}}}

		rec := httptest.NewRecorder()
		writeSuggest(rec, body)

		var want bytes.Buffer
		if err := json.NewEncoder(&want).Encode(body); err != nil {
			t.Fatalf("json.Encode = %v, want no error", err)
		}
		if got := rec.Body.Bytes(); !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("writeSuggest(%q, %q, %v) wrote\n %q\nwant %q", prefix, query, score, got, want.Bytes())
		}
	})
}
