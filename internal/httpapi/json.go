package httpapi

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"unicode/utf8"
)

// responseBuffers hands out scratch space for building a response body.
// Bodies run to a few hundred bytes and every request builds one, so
// they are reused rather than allocated per request.
var responseBuffers = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 512)
		return &buf
	},
}

// writeSuggest writes body as JSON. A nil Results writes an empty
// array, the same as an empty one.
func writeSuggest(w http.ResponseWriter, body suggestResponse) {
	held := responseBuffers.Get().(*[]byte)
	buf := (*held)[:0]

	buf = append(buf, `{"prefix":`...)
	buf = appendJSONString(buf, body.Prefix)
	buf = append(buf, `,"results":[`...)
	for i, c := range body.Results {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, `{"query":`...)
		buf = appendJSONString(buf, c.Query)
		buf = append(buf, `,"score":`...)
		buf = appendJSONFloat(buf, c.Score)
		buf = append(buf, '}')
	}
	buf = append(buf, "]}\n"...)

	writeBody(w, http.StatusOK, buf)

	*held = buf
	responseBuffers.Put(held)
}

func writeError(w http.ResponseWriter, status int, message string) {
	held := responseBuffers.Get().(*[]byte)
	buf := (*held)[:0]

	buf = append(buf, `{"error":`...)
	buf = appendJSONString(buf, message)
	buf = append(buf, "}\n"...)

	writeBody(w, status, buf)

	*held = buf
	responseBuffers.Put(held)
}

func writeBody(w http.ResponseWriter, status int, body []byte) {
	header := w.Header()
	header.Set("Content-Type", "application/json; charset=utf-8")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)

	// The status line is already committed, so a short or failed write
	// means the client went away mid-response. Nothing here can act on
	// that, and the connection is the server's to tear down.
	_, _ = w.Write(body)
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s to dst as a quoted JSON string, byte for
// byte what encoding/json produces: quote, backslash and the control
// characters escaped, HTML's <, > and & escaped as well, invalid UTF-8
// replaced with the U+FFFD character, and U+2028/U+2029 escaped so the
// result stays valid JavaScript.
//
// Escaping is rare in query text, so the loop copies in runs and a
// string that needs none is appended in one go.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')

	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xf])
			}
			i++
			start = i
			continue
		}

		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			// encoding/json substitutes the replacement character
			// itself here, not a \ufffd escape.
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\uFFFD"...)
			i += size
			start = i
		case r == '\u2028' || r == '\u2029':
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigits[r&0xf])
			i += size
			start = i
		default:
			i += size
		}
	}

	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// appendJSONFloat appends f the way encoding/json formats a float64:
// plain decimal, switching to an exponent outside [1e-6, 1e21).
//
// A score is always finite, because JSON has no literal for NaN or
// infinity and every score is decoded from the corpus.
func appendJSONFloat(dst []byte, f float64) []byte {
	format := byte('f')
	if abs := math.Abs(f); abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}

	dst = strconv.AppendFloat(dst, f, format, -1, 64)

	if format == 'e' {
		// Drop the leading zero of a two-digit exponent: 1e-09 -> 1e-9.
		if n := len(dst); n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}
