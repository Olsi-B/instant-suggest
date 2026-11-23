package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"instant-suggest/internal/capture"
	"instant-suggest/internal/event"
)

const (
	// MaxEventBatch is the most events one request may carry.
	MaxEventBatch = 64

	// maxEventsBody bounds a request body. A full batch of the longest
	// queries, with non-ASCII escaped as JSON allows, fits with room.
	maxEventsBody = 64 << 10
)

// EventSink is what the events handler needs from the writer: queue an
// event without blocking, or say why it was not queued.
// capture.Writer is one; its capture.ErrQueueFull and capture.ErrStopped
// are the refusals the handler reports as dropped events.
type EventSink interface {
	Offer(typ event.Type, query string) error
}

// eventsRequest is a request body. The events are wrapped in an object
// rather than sent as a bare array so that fields about the request as
// a whole can be added beside them later without changing the events.
type eventsRequest struct {
	Events []eventRequest `json:"events"`
}

// eventRequest is one event in a request body. There is no time: the
// writer stamps it, so a client cannot place events in another day.
type eventRequest struct {
	Type  string `json:"type"`
	Query string `json:"q"`
}

type eventsResponse struct {
	Accepted int `json:"accepted"`
	// Dropped is how many valid events were not queued because the
	// writer is behind or shutting down. They are lost; a client need
	// not resend them.
	Dropped int `json:"dropped"`
}

type eventsHandler struct {
	sink   EventSink
	logger *slog.Logger
}

// NewEvents returns the handler that takes events into sink:
//
//   - POST /v1/events, a JSON object {"events":[...]} holding 1 to
//     MaxEventBatch objects {"type":"search"|"click","q":"..."}. The
//     batch is validated whole before any of it is queued: one invalid
//     event, an unknown field at either level or a body over 64 KiB
//     rejects it all with 400 or 413. Otherwise it is
//     202 with how many events were accepted and dropped; dropping
//     under load is not an error.
//   - GET /healthz.
//
// The handler never waits on the disk, only on sink.Offer.
func NewEvents(sink EventSink, logger *slog.Logger) http.Handler {
	h := &eventsHandler{sink: sink, logger: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/events", h.handleEvents)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(logger, w, r, http.StatusOK, statusResponse{Status: "ok"})
	})
	return mux
}

func (h *eventsHandler) handleEvents(w http.ResponseWriter, r *http.Request) {
	batch, status, err := decodeEvents(http.MaxBytesReader(w, r.Body, maxEventsBody))
	if err != nil {
		writeJSON(h.logger, w, r, status, errorResponse{Error: err.Error()})
		return
	}

	var resp eventsResponse
	for i, e := range batch {
		err := h.sink.Offer(event.Type(e.Type), e.Query)
		switch {
		case err == nil:
			resp.Accepted++
		case errors.Is(err, capture.ErrQueueFull), errors.Is(err, capture.ErrStopped):
			// Dropping under load or during shutdown is by design; the
			// writer counts and logs the drops.
			resp.Dropped++
		default:
			// decodeEvents validated the batch with the same rules the
			// sink applies, so this is a broken invariant. The events
			// before this one are already queued.
			h.logger.ErrorContext(r.Context(), "event sink refused a validated event",
				slog.Int("event", i),
				slog.Int("accepted", resp.Accepted),
				slog.Any("error", err),
			)
			writeBody(w, http.StatusInternalServerError, internalErrorBody)
			return
		}
	}
	writeJSON(h.logger, w, r, http.StatusAccepted, resp)
}

// decodeEvents reads and validates a whole batch, returning the status
// to answer with when it is rejected. Error messages never quote the
// body: encoding/json's would, and the body is what a user typed.
func decodeEvents(body io.Reader) ([]eventRequest, int, error) {
	dec := json.NewDecoder(body)
	// A field the endpoint does not know, such as a client's own "ts",
	// would otherwise be accepted and silently ignored. It applies to the
	// envelope as well as to each event, so a field added to either must
	// be deployed on the server before clients send it.
	dec.DisallowUnknownFields()

	var req eventsRequest
	err := dec.Decode(&req)
	if err == nil {
		// Anything but whitespace after the object is a malformed body,
		// not a second batch.
		if trailing := dec.Decode(new(json.RawMessage)); !errors.Is(trailing, io.EOF) {
			err = trailing
			if err == nil {
				err = errors.New("trailing data")
			}
		}
	}
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("body is over %d bytes", maxEventsBody)
		}
		return nil, http.StatusBadRequest, errors.New(`body must be one JSON object {"events":[...]} of {"type","q"} objects`)
	}

	// A missing "events", null and [] all decode to no events.
	batch := req.Events
	switch {
	case len(batch) == 0:
		return nil, http.StatusBadRequest, errors.New("batch holds no events")
	case len(batch) > MaxEventBatch:
		return nil, http.StatusBadRequest, fmt.Errorf("batch holds %d events, over %d", len(batch), MaxEventBatch)
	}
	for i, e := range batch {
		if err := event.ValidateType(event.Type(e.Type)); err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("event %d: %w", i, err)
		}
		if err := event.ValidateQuery(e.Query); err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("event %d: %w", i, err)
		}
	}
	return batch, 0, nil
}
