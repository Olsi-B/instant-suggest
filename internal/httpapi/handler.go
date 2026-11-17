// Package httpapi serves suggest.Suggester over HTTP.
package httpapi

import (
	"context"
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
	s      Suggester
	logger *slog.Logger
	id     Identity
	// readyBody is the /readyz answer, built once: the identity never
	// changes while the process runs.
	readyBody []byte
}

// New returns the handler serving s. id describes the index it holds;
// pass the zero Identity for an unsharded process.
func New(s Suggester, logger *slog.Logger, id Identity) http.Handler {
	h := &handler{s: s, logger: logger, id: id, readyBody: readyBody(id)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/suggest", h.handleSuggest)
	mux.HandleFunc("GET /healthz", handleHealth)
	mux.HandleFunc("GET /readyz", h.handleReady)
	return mux
}

var okBody = []byte("{\"status\":\"ok\"}\n")

// readyBody is okBody with the identity's set fields added, in the
// same hand-built form the other bodies use.
func readyBody(id Identity) []byte {
	buf := []byte(`{"status":"ok"`)
	if id.BuildID != "" {
		buf = append(buf, `,"build_id":`...)
		buf = appendJSONString(buf, id.BuildID)
		buf = append(buf, `,"table_version":`...)
		buf = strconv.AppendInt(buf, int64(id.TableVersion), 10)
	}
	if id.Shard != "" {
		buf = append(buf, `,"shard":`...)
		buf = appendJSONString(buf, id.Shard)
	}
	if len(id.Ranges) > 0 {
		buf = append(buf, `,"ranges":[`...)
		for i, r := range id.Ranges {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = append(buf, `{"lo":`...)
			buf = appendJSONString(buf, r.Lo)
			buf = append(buf, `,"hi":`...)
			buf = appendJSONString(buf, r.Hi)
			buf = append(buf, '}')
		}
		buf = append(buf, ']')
	}
	return append(buf, "}\n"...)
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeBody(w, http.StatusOK, okBody)
}

func (h *handler) handleReady(w http.ResponseWriter, _ *http.Request) {
	writeBody(w, http.StatusOK, h.readyBody)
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

	if h.id.BuildID != "" {
		header := w.Header()
		header.Set(HeaderBuildID, h.id.BuildID)
		header.Set(HeaderTableVersion, strconv.Itoa(h.id.TableVersion))
	}
	writeSuggest(w, suggestResponse{Prefix: prefix, Results: h.s.TopK(r.Context(), prefix, k)})
}
