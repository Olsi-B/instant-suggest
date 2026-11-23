// Package httpapi is the HTTP edge: it serves suggest.Suggester (New)
// and takes in search and click events (NewEvents).
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"instant-suggest/internal/shard"
	"instant-suggest/internal/suggest"
)

const defaultK = 5

// Suggester is what the handler needs from the domain: a ranked prefix
// lookup. suggest.Suggester answers it from memory and router.Router by
// asking a shard, which is why it takes the request's context.
type Suggester interface {
	TopK(ctx context.Context, prefix string, k int) []suggest.Completion
}

// Identity is what a process in a sharded deployment reports about the
// index it holds: on /readyz, so a rollout can wait for every shard to
// be serving a build, and as headers on every suggest response, so a
// router can refuse an answer from a shard on another table version.
// The zero value is an unsharded process and reports nothing.
type Identity struct {
	BuildID      string
	TableVersion int
	// Shard and Ranges are set on a shard; a router leaves them empty.
	Shard  string
	Ranges []shard.Range
}

// Response headers that carry the Identity a suggest answer came from.
const (
	HeaderBuildID      = "X-Build-Id"
	HeaderTableVersion = "X-Table-Version"
)

// suggestResponse is the body returned by a successful suggest call,
// and errorResponse the body returned by a failed one.
type suggestResponse struct {
	Prefix  string               `json:"prefix"`
	Results []suggest.Completion `json:"results"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// statusResponse is the body of /healthz and /readyz. Only /readyz sets
// the identity fields, and only those the process has.
type statusResponse struct {
	Status  string `json:"status"`
	BuildID string `json:"build_id,omitempty"`
	// TableVersion is a pointer so it is reported alongside a build id
	// even when the version is zero, and left out without one.
	TableVersion *int          `json:"table_version,omitempty"`
	Shard        string        `json:"shard,omitempty"`
	Ranges       []shard.Range `json:"ranges,omitempty"`
}

// internalErrorBody is written when a response cannot be encoded, so
// that path does not depend on the encoder that just failed.
var internalErrorBody = []byte("{\"error\":\"internal error\"}\n")

type handler struct {
	s      Suggester
	logger *slog.Logger
	id     Identity
}

// New returns the handler serving s. id describes the index it holds;
// pass the zero Identity for an unsharded process.
func New(s Suggester, logger *slog.Logger, id Identity) http.Handler {
	h := &handler{s: s, logger: logger, id: id}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/suggest", h.handleSuggest)
	mux.HandleFunc("GET /healthz", h.handleHealth)
	mux.HandleFunc("GET /readyz", h.handleReady)
	return mux
}

func (h *handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, r, http.StatusOK, statusResponse{Status: "ok"})
}

func (h *handler) handleReady(w http.ResponseWriter, r *http.Request) {
	body := statusResponse{Status: "ok", Shard: h.id.Shard, Ranges: h.id.Ranges}
	if h.id.BuildID != "" {
		body.BuildID = h.id.BuildID
		body.TableVersion = &h.id.TableVersion
	}
	h.writeJSON(w, r, http.StatusOK, body)
}

// GET /v1/suggest?q=<term>&k=<count>.
func (h *handler) handleSuggest(w http.ResponseWriter, r *http.Request) {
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
		h.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: "missing required query parameter \"q\""})
		return
	}

	k := defaultK
	if raw := query.Get("k"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			h.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: "parameter \"k\" must be a positive integer"})
			return
		}
		k = min(suggest.MaxK, parsed)
	}

	if h.id.BuildID != "" {
		header := w.Header()
		header.Set(HeaderBuildID, h.id.BuildID)
		header.Set(HeaderTableVersion, strconv.Itoa(h.id.TableVersion))
	}
	results := h.s.TopK(r.Context(), prefix, k)
	if results == nil {
		// encoding/json writes a nil slice as null; clients parse no
		// completions as an empty list.
		results = []suggest.Completion{}
	}
	h.writeJSON(w, r, http.StatusOK, suggestResponse{Prefix: prefix, Results: results})
}

// writeJSON writes v as the whole response body. The body is encoded in
// full before anything is sent, so Content-Length can be set and a value
// that cannot be encoded becomes a 500 instead of a truncated 200. The
// only such value today is a non-finite score, which JSON cannot express.
func (h *handler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	writeJSON(h.logger, w, r, status, v)
}

// writeJSON is handler.writeJSON for any handler in the package,
// logging an encoding failure to logger.
func writeJSON(logger *slog.Logger, w http.ResponseWriter, r *http.Request, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		logger.ErrorContext(r.Context(), "encoding response",
			slog.String("path", r.URL.Path),
			slog.Any("error", err),
		)
		writeBody(w, http.StatusInternalServerError, internalErrorBody)
		return
	}
	writeBody(w, status, buf.Bytes())
}

func writeBody(w http.ResponseWriter, status int, body []byte) {
	header := w.Header()
	header.Set("Content-Type", "application/json; charset=utf-8")
	header.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)

	// A failed write means the client has gone, and the status is
	// already sent; there is no one left to report it to.
	_, _ = w.Write(body)
}
