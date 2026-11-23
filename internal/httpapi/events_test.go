package httpapi_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"instant-suggest/internal/capture"
	"instant-suggest/internal/event"
	"instant-suggest/internal/httpapi"
)

// fakeSink records what it queues and, once it holds capacity events,
// refuses everything with refusal, or capture.ErrQueueFull if that is
// nil.
type fakeSink struct {
	capacity int
	refusal  error

	mu     sync.Mutex // guards queued
	queued []string
}

func (s *fakeSink) Offer(typ event.Type, query string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queued) >= s.capacity {
		if s.refusal != nil {
			return s.refusal
		}
		return capture.ErrQueueFull
	}
	s.queued = append(s.queued, string(typ)+":"+query)
	return nil
}

// batch returns a request body holding events, the JSON objects joined
// into the "events" array.
func batch(events ...string) string {
	return `{"events":[` + strings.Join(events, ",") + `]}`
}

func TestEventsHandler(t *testing.T) {
	t.Parallel()

	tooMany := batch(slices.Repeat([]string{`{"type":"search","q":"car"}`}, httpapi.MaxEventBatch+1)...)
	tooLarge := batch(`{"type":"search","q":"` + strings.Repeat("a", 70<<10) + `"}`)

	tests := map[string]struct {
		body       string
		capacity   int
		refusal    error
		wantStatus int
		wantQueued []string
		// wantBody is checked only for a 202.
		wantBody string
	}{
		"batch": {
			body:       batch(`{"type":"search","q":"Car Rental"}`, `{"type":"click","q":"car rental"}`),
			capacity:   10,
			wantStatus: http.StatusAccepted,
			wantQueued: []string{"search:Car Rental", "click:car rental"},
			wantBody:   `{"accepted":2,"dropped":0}`,
		},
		"full sink drops, still 202": {
			body:       batch(`{"type":"search","q":"a"}`, `{"type":"search","q":"b"}`),
			capacity:   1,
			wantStatus: http.StatusAccepted,
			wantQueued: []string{"search:a"},
			wantBody:   `{"accepted":1,"dropped":1}`,
		},
		"stopped sink drops, still 202": {
			body:       batch(`{"type":"search","q":"a"}`, `{"type":"search","q":"b"}`),
			capacity:   1,
			refusal:    capture.ErrStopped,
			wantStatus: http.StatusAccepted,
			wantQueued: []string{"search:a"},
			wantBody:   `{"accepted":1,"dropped":1}`,
		},
		"unexpected refusal is a 500": {
			body:       batch(`{"type":"search","q":"a"}`, `{"type":"search","q":"b"}`),
			capacity:   1,
			refusal:    errors.New("disk on fire"),
			wantStatus: http.StatusInternalServerError,
			wantQueued: []string{"search:a"},
		},
		"trailing whitespace": {
			body:       batch(`{"type":"search","q":"a"}`) + "\n\t ",
			capacity:   10,
			wantStatus: http.StatusAccepted,
			wantQueued: []string{"search:a"},
			wantBody:   `{"accepted":1,"dropped":0}`,
		},
		"one invalid rejects all": {
			body:       batch(`{"type":"search","q":"ok"}`, `{"type":"search","q":"car\u200b"}`),
			capacity:   10,
			wantStatus: http.StatusBadRequest,
		},
		"unknown type":     {body: batch(`{"type":"view","q":"car"}`), capacity: 10, wantStatus: http.StatusBadRequest},
		"missing query":    {body: batch(`{"type":"search"}`), capacity: 10, wantStatus: http.StatusBadRequest},
		"client timestamp": {body: batch(`{"type":"search","q":"car","ts":"2001-01-01T00:00:00Z"}`), capacity: 10, wantStatus: http.StatusBadRequest},
		"unknown envelope field": {
			body:       `{"events":[{"type":"search","q":"car"}],"sent_at":"2026-11-23T10:00:00Z"}`,
			capacity:   10,
			wantStatus: http.StatusBadRequest,
		},
		"bare array":         {body: `[{"type":"search","q":"car"}]`, capacity: 10, wantStatus: http.StatusBadRequest},
		"bare event":         {body: `{"type":"search","q":"car"}`, capacity: 10, wantStatus: http.StatusBadRequest},
		"events not array":   {body: `{"events":{"type":"search","q":"car"}}`, capacity: 10, wantStatus: http.StatusBadRequest},
		"no events field":    {body: `{}`, capacity: 10, wantStatus: http.StatusBadRequest},
		"null events":        {body: `{"events":null}`, capacity: 10, wantStatus: http.StatusBadRequest},
		"null body":          {body: `null`, capacity: 10, wantStatus: http.StatusBadRequest},
		"null element":       {body: batch(`null`), capacity: 10, wantStatus: http.StatusBadRequest},
		"number query":       {body: batch(`{"type":"search","q":7}`), capacity: 10, wantStatus: http.StatusBadRequest},
		"empty batch":        {body: batch(), capacity: 10, wantStatus: http.StatusBadRequest},
		"empty body":         {body: ``, capacity: 10, wantStatus: http.StatusBadRequest},
		"second batch":       {body: batch(`{"type":"search","q":"a"}`) + batch(), capacity: 10, wantStatus: http.StatusBadRequest},
		"trailing garbage":   {body: batch(`{"type":"search","q":"a"}`) + "x", capacity: 10, wantStatus: http.StatusBadRequest},
		"invalid UTF-8":      {body: batch("{\"type\":\"search\",\"q\":\"car\xff\"}"), capacity: 10, wantStatus: http.StatusBadRequest},
		"too many events":    {body: tooMany, capacity: 100, wantStatus: http.StatusBadRequest},
		"body over the cap":  {body: tooLarge, capacity: 10, wantStatus: http.StatusRequestEntityTooLarge},
		"control in a query": {body: batch(`{"type":"click","q":"car\u0007"}`), capacity: 10, wantStatus: http.StatusBadRequest},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sink := &fakeSink{capacity: tc.capacity, refusal: tc.refusal}
			h := httpapi.NewEvents(sink, slog.New(slog.DiscardHandler))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(tc.body)))

			if rec.Code != tc.wantStatus {
				t.Fatalf("POST /v1/events status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if !slices.Equal(sink.queued, tc.wantQueued) {
				t.Errorf("POST /v1/events queued %q, want %q", sink.queued, tc.wantQueued)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("POST /v1/events body %q is not JSON: %v", rec.Body, err)
			}
			if tc.wantStatus == http.StatusAccepted {
				if got := strings.TrimSpace(rec.Body.String()); got != tc.wantBody {
					t.Errorf("POST /v1/events body = %s, want %s", got, tc.wantBody)
				}
			} else if _, ok := body["error"]; !ok {
				t.Errorf("POST /v1/events body = %s, want an \"error\" field", rec.Body)
			}
		})
	}
}

// A rejected body must not be echoed back: it is what a user typed.
func TestEventsHandlerErrorHidesBody(t *testing.T) {
	t.Parallel()

	const secret = "my-home-address"
	for _, body := range []string{
		batch(`{"type":"search","q":"`+secret+`"}`, `{"type":"view","q":"x"}`),
		`{"events":[{"type":"search","q":"` + secret + `"`,
		batch(`{"type":"search","q":"x","` + secret + `":1}`),
		`{"events":[],"` + secret + `":1}`,
	} {
		rec := httptest.NewRecorder()
		httpapi.NewEvents(&fakeSink{capacity: 10}, slog.New(slog.DiscardHandler)).
			ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST /v1/events %s status = %d, want %d", body, rec.Code, http.StatusBadRequest)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("POST /v1/events %s body = %s, which quotes the request", body, rec.Body)
		}
	}
}

func TestEventsHandlerRoutes(t *testing.T) {
	t.Parallel()

	h := httpapi.NewEvents(&fakeSink{capacity: 10}, slog.New(slog.DiscardHandler))
	tests := map[string]struct {
		method, path string
		want         int
	}{
		"health":          {method: http.MethodGet, path: "/healthz", want: http.StatusOK},
		"GET events":      {method: http.MethodGet, path: "/v1/events", want: http.StatusMethodNotAllowed},
		"no suggest here": {method: http.MethodGet, path: "/v1/suggest?q=car", want: http.StatusNotFound},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.want {
				t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
			}
		})
	}
}
