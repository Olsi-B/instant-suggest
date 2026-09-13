// Package httpapi serves suggest.Suggester over HTTP. It is the
// process's edge: it parses the request, clamps k to what the index can
// answer, and writes the body. No ranking or lookup logic lives here.
package httpapi

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"instant-suggest/internal/suggest"
)

const defaultK = 5

// suggester is what the handler needs from the domain: a ranked
// prefix lookup. suggest.Suggester satisfies it.
type suggester interface {
	TopK(prefix string, k int) []suggest.Completion
}

// suggestResponse is the body returned by a successful suggest call,
// and errorResponse the body returned by a failed one.
//
// Neither is marshalled at request time: writeSuggest and writeError
// append the same bytes directly, because reflection costs latency.
// The structs stay as the declarative definition of the
// wire format, and TestResponseBytesMatchEncodingJSON holds the writers
// to whatever encoding/json would have produced from them.
type suggestResponse struct {
	Prefix  string               `json:"prefix"`
	Results []suggest.Completion `json:"results"`
}

type errorResponse struct {
	Error string `json:"error"`
}

type handler struct {
	s      suggester
	logger *slog.Logger
}

func New(s suggester, logger *slog.Logger) http.Handler {
	h := &handler{s: s, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/suggest", h.handleSuggest)
	mux.HandleFunc("GET /healthz", handleHealth)
	mux.HandleFunc("GET /readyz", handleReady)
	return mux
}

var okBody = []byte("{\"status\":\"ok\"}\n")

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeBody(w, http.StatusOK, okBody)
}

func handleReady(w http.ResponseWriter, _ *http.Request) {
	writeBody(w, http.StatusOK, okBody)
}

// GET /v1/suggest?q=<term>&k=<count>.
func (h *handler) handleSuggest(w http.ResponseWriter, r *http.Request) {
	// Requests are logged one line each at Debug, so the level of
	// logger decides whether serving costs a write per keystroke.
	if h.logger.Enabled(r.Context(), slog.LevelDebug) {
		start := time.Now()
		defer func() {
			h.logger.DebugContext(r.Context(), "suggest request handled",
				slog.String("method", r.Method),
				slog.String("query", r.URL.RawQuery),
				slog.String("latency", time.Since(start).String()),
			)
		}()
	}

	query := r.URL.Query()

	prefix := query.Get("q")
	if prefix == "" {
		prefix = query.Get("term")
	}
	if strings.TrimSpace(prefix) == "" {
		writeError(w, http.StatusBadRequest, "missing required query parameter \"q\"")
		return
	}

	k := defaultK
	if raw := query.Get("k"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			writeError(w, http.StatusBadRequest, "parameter \"k\" must be a positive integer")
			return
		}
		k = min(suggest.MaxK, parsed)
	}

	writeSuggest(w, suggestResponse{Prefix: prefix, Results: h.s.TopK(prefix, k)})
}
