package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/release"
	"instant-suggest/internal/shard"
	"instant-suggest/internal/suggest"
)

// buildsDir is the builds directory `make corpus` publishes into,
// relative to this package. The handler benchmark runs over the
// published build so the lookup under it has the shape it has in
// production.
const buildsDir = "../../_build/builds"

// minBenchQueries is the smallest build BenchmarkHandler benchmarks. The
// quick start publishes a handful of queries, against which its "wide"
// and "mid" targets miss, so it would time three misses and say nothing
// about the README's figures, which come from a 5-million-query build the
// repo does not ship. It matches the suggest package's benchmark.
const minBenchQueries = 100_000

// handlerLoggingAt builds a handler over a small fixed corpus, with its
// logger writing to the returned buffer at the given level.
func handlerLoggingAt(t *testing.T, level slog.Level) (http.Handler, *bytes.Buffer) {
	t.Helper()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level}))
	s := suggest.New([]popularity.Entry{
		{Query: "car rental", Score: 98213},
		{Query: "cardigan", Score: 74110},
	})
	return New(s, logger, Identity{}), &logs
}

// TestHandlerLogsPerRequestOnlyAtDebug pins the serving default: the
// per-request line is a write per keystroke, so it stays off unless the
// operator asks for it.
func TestHandlerLogsPerRequestOnlyAtDebug(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		level   slog.Level
		wantLog bool
	}{
		"info suppresses the per-request line": {level: slog.LevelInfo, wantLog: false},
		"warn suppresses the per-request line": {level: slog.LevelWarn, wantLog: false},
		"debug emits the per-request line":     {level: slog.LevelDebug, wantLog: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, logs := handlerLoggingAt(t, tc.level)

			req := httptest.NewRequest(http.MethodGet, "/v1/suggest?q=car&k=2", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/suggest?q=car&k=2 = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := logs.Len() > 0; got != tc.wantLog {
				t.Errorf("handler logged = %v at %v, want %v (log: %s)",
					got, tc.level, tc.wantLog, logs.String())
			}
		})
	}
}

// TestHandlerDebugLineFields checks the line still carries what an
// operator turns debug on for.
func TestHandlerDebugLineFields(t *testing.T) {
	t.Parallel()

	h, logs := handlerLoggingAt(t, slog.LevelDebug)

	req := httptest.NewRequest(http.MethodGet, "/v1/suggest?q=car&k=2", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)

	var line struct {
		Msg     string `json:"msg"`
		Method  string `json:"method"`
		Query   string `json:"query"`
		Latency string `json:"latency"`
	}
	if err := json.Unmarshal(logs.Bytes(), &line); err != nil {
		t.Fatalf("parsing log line %q = %v, want no error", logs.String(), err)
	}

	if line.Msg == "" {
		t.Errorf("log line has no message: %s", logs.String())
	}
	if line.Method != http.MethodGet {
		t.Errorf("log line method = %q, want %q", line.Method, http.MethodGet)
	}
	if line.Query != "q=car&k=2" {
		t.Errorf("log line query = %q, want %q", line.Query, "q=car&k=2")
	}
	if line.Latency == "" {
		t.Errorf("log line has no latency: %s", logs.String())
	}
}

func TestHandlerResponseHeaders(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		target     string
		wantStatus int
	}{
		"a hit":           {target: "/v1/suggest?q=car&k=2", wantStatus: http.StatusOK},
		"a miss":          {target: "/v1/suggest?q=zebra", wantStatus: http.StatusOK},
		"a missing q":     {target: "/v1/suggest", wantStatus: http.StatusBadRequest},
		"an invalid k":    {target: "/v1/suggest?q=car&k=0", wantStatus: http.StatusBadRequest},
		"a non-numeric k": {target: "/v1/suggest?q=car&k=lots", wantStatus: http.StatusBadRequest},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, _ := handlerLoggingAt(t, slog.LevelInfo)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))

			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s = %d, want %d", tc.target, rec.Code, tc.wantStatus)
			}
			if got, want := rec.Header().Get("Content-Type"), "application/json; charset=utf-8"; got != want {
				t.Errorf("GET %s Content-Type = %q, want %q", tc.target, got, want)
			}
			if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(rec.Body.Len()); got != want {
				t.Errorf("GET %s Content-Length = %q, want %q for a %d-byte body", tc.target, got, want, rec.Body.Len())
			}
			if !json.Valid(rec.Body.Bytes()) {
				t.Errorf("GET %s wrote invalid JSON: %s", tc.target, rec.Body.String())
			}
		})
	}
}

// TestHandlerMissWritesEmptyArray guards the shape a client parses: no
// completions is an empty list, never a null.
func TestHandlerMissWritesEmptyArray(t *testing.T) {
	t.Parallel()

	h, _ := handlerLoggingAt(t, slog.LevelInfo)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/suggest?q=zebra", nil))

	var body struct {
		Prefix  string `json:"prefix"`
		Results []any  `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parsing %q = %v, want no error", rec.Body.String(), err)
	}
	if body.Prefix != "zebra" {
		t.Errorf("prefix = %q, want %q", body.Prefix, "zebra")
	}
	if body.Results == nil {
		t.Errorf("results = null, want [] (body: %s)", rec.Body.String())
	}
}

// fixedSuggester answers every prefix with the same completions.
type fixedSuggester []suggest.Completion

func (f fixedSuggester) TopK(context.Context, string, int) []suggest.Completion { return f }

// TestHandlerUnencodableScoreIs500 covers the one value JSON cannot
// express: a non-finite score must fail the request loudly, not reach the
// client as a 200 with a body it cannot parse.
func TestHandlerUnencodableScoreIs500(t *testing.T) {
	t.Parallel()

	tests := map[string]float64{
		"NaN":               math.NaN(),
		"positive infinity": math.Inf(1),
		"negative infinity": math.Inf(-1),
	}

	for name, score := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var logs bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logs, nil))
			h := New(fixedSuggester{{Query: "car rental", Score: score}}, logger, Identity{})

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/suggest?q=car", nil))

			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("GET /v1/suggest?q=car with score %v = %d, want %d", score, rec.Code, http.StatusInternalServerError)
			}
			var body errorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("parsing %q = %v, want no error", rec.Body.String(), err)
			}
			if body.Error == "" {
				t.Errorf("GET /v1/suggest?q=car with score %v body = %s, want an error message", score, rec.Body.String())
			}
			if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(rec.Body.Len()); got != want {
				t.Errorf("GET /v1/suggest?q=car with score %v Content-Length = %q, want %q", score, got, want)
			}
			if !strings.Contains(logs.String(), `"level":"ERROR"`) {
				t.Errorf("GET /v1/suggest?q=car with score %v logged %q, want an ERROR line", score, logs.String())
			}
		})
	}
}

// BenchmarkHandler measures a whole request: routing, query parsing,
// the ranked lookup, and writing the body.
//
// Logs go to io.Discard, so the debug case is the floor for that
// setting — a real destination costs a write syscall on top.
func BenchmarkHandler(b *testing.B) {
	id, corpus, err := release.Latest(buildsDir)
	if err != nil {
		b.Fatalf("release.Latest(%q) = %v, want no error; run make corpus to publish a build", buildsDir, err)
	}
	s, err := suggest.NewFromSeq(popularity.All(corpus))
	if err != nil {
		b.Fatalf("suggest.NewFromSeq(All(%q)) = %v, want no error", corpus, err)
	}
	if n := s.Len(); n < minBenchQueries {
		b.Skipf("build %s has %d queries, fewer than the %d this benchmark needs; publish a larger build to reproduce the README's figures",
			id, n, minBenchQueries)
	}

	levels := []struct {
		name  string
		level slog.Level
	}{
		{"info, the serving default", slog.LevelInfo},
		{"debug, opted in", slog.LevelDebug},
	}
	targets := []struct {
		name   string
		target string
	}{
		{"full k over a wide subtree", "/v1/suggest?q=b&k=10"},
		{"default k over a mid subtree", "/v1/suggest?q=car"},
		{"a miss", "/v1/suggest?q=zqx"},
	}

	for _, lv := range levels {
		for _, tg := range targets {
			b.Run(lv.name+"/"+tg.name, func(b *testing.B) {
				h := New(s, slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: lv.level})), Identity{})
				req := httptest.NewRequest(http.MethodGet, tg.target, nil)

				b.ReportAllocs()
				for b.Loop() {
					h.ServeHTTP(httptest.NewRecorder(), req)
				}
			})
		}
	}
}

func TestProbeEndpoints(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		method     string
		target     string
		wantStatus int
	}{
		"health":                {method: http.MethodGet, target: "/healthz", wantStatus: http.StatusOK},
		"ready":                 {method: http.MethodGet, target: "/readyz", wantStatus: http.StatusOK},
		"health rejects a POST": {method: http.MethodPost, target: "/healthz", wantStatus: http.StatusMethodNotAllowed},
		"ready rejects a POST":  {method: http.MethodPost, target: "/readyz", wantStatus: http.StatusMethodNotAllowed},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, logs := handlerLoggingAt(t, slog.LevelDebug)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.target, nil))

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.target, rec.Code, tc.wantStatus)
			}
			if tc.wantStatus != http.StatusOK {
				return
			}

			var body struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("parsing %q = %v, want no error", rec.Body.String(), err)
			}
			if body.Status != "ok" {
				t.Errorf("%s %s status = %q, want %q", tc.method, tc.target, body.Status, "ok")
			}
			if got, want := rec.Header().Get("Content-Type"), "application/json; charset=utf-8"; got != want {
				t.Errorf("%s %s Content-Type = %q, want %q", tc.method, tc.target, got, want)
			}
			if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(rec.Body.Len()); got != want {
				t.Errorf("%s %s Content-Length = %q, want %q", tc.method, tc.target, got, want)
			}
			// Probes fire every few seconds for the life of the process;
			// they must not fill the log even when per-request lines are on.
			if logs.Len() > 0 {
				t.Errorf("%s %s logged at debug: %s", tc.method, tc.target, logs.String())
			}
		})
	}
}

func TestIdentity(t *testing.T) {
	t.Parallel()

	s := suggest.New([]popularity.Entry{{Query: "car rental", Score: 98213}})
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	tests := map[string]struct {
		id          Identity
		wantReady   string
		wantHeaders map[string]string
	}{
		"unsharded reports nothing": {
			id:          Identity{},
			wantReady:   `{"status":"ok"}`,
			wantHeaders: map[string]string{HeaderBuildID: "", HeaderTableVersion: ""},
		},
		"a shard reports build, table, shard and ranges": {
			id: Identity{BuildID: "b1", TableVersion: 7, Shard: "s0",
				Ranges: []shard.Range{{Lo: "a", Hi: "e"}, {Lo: "\u0080", Hi: ""}}},
			wantReady:   `{"status":"ok","build_id":"b1","table_version":7,"shard":"s0","ranges":[{"lo":"a","hi":"e"},{"lo":"` + "\u0080" + `","hi":""}]}`,
			wantHeaders: map[string]string{HeaderBuildID: "b1", HeaderTableVersion: "7"},
		},
		"a router reports build and table only": {
			id:          Identity{BuildID: "b1", TableVersion: 7},
			wantReady:   `{"status":"ok","build_id":"b1","table_version":7}`,
			wantHeaders: map[string]string{HeaderBuildID: "b1", HeaderTableVersion: "7"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h := New(s, logger, tc.id)

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if got := strings.TrimSpace(rec.Body.String()); got != tc.wantReady {
				t.Errorf("GET /readyz body = %s, want %s", got, tc.wantReady)
			}
			if !json.Valid(rec.Body.Bytes()) {
				t.Errorf("GET /readyz body is not valid JSON: %s", rec.Body.String())
			}

			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/suggest?q=car", nil))
			for header, want := range tc.wantHeaders {
				if got := rec.Header().Get(header); got != want {
					t.Errorf("GET /v1/suggest header %s = %q, want %q", header, got, want)
				}
			}
		})
	}
}
