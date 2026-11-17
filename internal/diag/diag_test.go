package diag_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"instant-suggest/internal/diag"
)

func TestHandlerRoutes(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		target     string
		wantStatus int
		wantCT     string // prefix of Content-Type
		wantInBody string
	}{
		"pprof index":        {target: "/debug/pprof/", wantStatus: http.StatusOK, wantCT: "text/html", wantInBody: "heap"},
		"heap profile":       {target: "/debug/pprof/heap?debug=1", wantStatus: http.StatusOK, wantCT: "text/plain", wantInBody: "HeapAlloc"},
		"goroutine profile":  {target: "/debug/pprof/goroutine?debug=1", wantStatus: http.StatusOK, wantCT: "text/plain", wantInBody: "goroutine"},
		"runtime counters":   {target: "/debug/runtime", wantStatus: http.StatusOK, wantCT: "application/json", wantInBody: `"heap_live_bytes"`},
		"unknown path":       {target: "/v1/suggest?q=car", wantStatus: http.StatusNotFound},
		"runtime wrong verb": {target: "POST /debug/runtime", wantStatus: http.StatusMethodNotAllowed},
	}

	h := diag.Handler()
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			method, target := http.MethodGet, tc.target
			if m, rest, ok := strings.Cut(tc.target, " "); ok {
				method, target = m, rest
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, target, nil))

			if rec.Code != tc.wantStatus {
				t.Fatalf("%s %s status = %d, want %d; body: %s", method, target, rec.Code, tc.wantStatus, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, tc.wantCT) {
				t.Errorf("%s %s Content-Type = %q, want prefix %q", method, target, ct, tc.wantCT)
			}
			if !strings.Contains(rec.Body.String(), tc.wantInBody) {
				t.Errorf("%s %s body does not contain %q:\n%s", method, target, tc.wantInBody, rec.Body)
			}
		})
	}
}

func TestRuntimeSnapshot(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	diag.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/runtime", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /debug/runtime status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body)
	}

	var snap diag.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("decode /debug/runtime body: %v\n%s", err, rec.Body)
	}

	// Only what holds for any running process: the readings themselves
	// depend on the test binary and what else is running in it.
	if snap.Time.IsZero() {
		t.Error("snapshot time is zero")
	}
	if snap.GOMAXPROCS < 1 {
		t.Errorf("gomaxprocs = %d, want >= 1", snap.GOMAXPROCS)
	}
	if snap.GOMEMLimitBytes == 0 {
		t.Error("gomemlimit_bytes = 0, want the unset sentinel or a limit")
	}
	// heap_live_bytes is what the last collection found, so it is zero
	// until one has run; memory_total_bytes is not.
	if snap.MemoryTotalBytes == 0 {
		t.Error("memory_total_bytes = 0, want > 0 in a running process")
	}
	if snap.HeapGoalBytes < snap.HeapLiveBytes {
		t.Errorf("heap_goal_bytes = %d < heap_live_bytes = %d", snap.HeapGoalBytes, snap.HeapLiveBytes)
	}
	if snap.MemoryTotalBytes < snap.HeapLiveBytes {
		t.Errorf("memory_total_bytes = %d < heap_live_bytes = %d", snap.MemoryTotalBytes, snap.HeapLiveBytes)
	}
	if snap.AllocBytesTotal == 0 {
		t.Error("alloc_bytes_total = 0, want > 0")
	}
	if snap.Goroutines < 1 {
		t.Errorf("goroutines = %d, want >= 1 (the one handling the request)", snap.Goroutines)
	}
	if snap.MaxRSSBytes == 0 {
		t.Error("max_rss_bytes = 0, want > 0")
	}
	if snap.UserCPUSeconds+snap.SystemCPUSeconds <= 0 {
		t.Errorf("user+system cpu = %v, want > 0", snap.UserCPUSeconds+snap.SystemCPUSeconds)
	}
}

func TestReadIsMonotonic(t *testing.T) {
	t.Parallel()

	before, err := diag.Read()
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	// Allocate something the collector cannot elide, so the cumulative
	// counters have to move between the readings.
	sink := make([][]byte, 0, 1024)
	for range 1024 {
		sink = append(sink, make([]byte, 1024))
	}
	after, err := diag.Read()
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if len(sink) != 1024 {
		t.Fatalf("sink has %d entries, want 1024", len(sink))
	}

	if !after.Time.After(before.Time) {
		t.Errorf("second Read time %v is not after first %v", after.Time, before.Time)
	}
	if after.AllocBytesTotal <= before.AllocBytesTotal {
		t.Errorf("alloc_bytes_total did not grow: %d then %d", before.AllocBytesTotal, after.AllocBytesTotal)
	}
	if after.GCCycles < before.GCCycles {
		t.Errorf("gc_cycles went backwards: %d then %d", before.GCCycles, after.GCCycles)
	}
	if after.UserCPUSeconds < before.UserCPUSeconds {
		t.Errorf("user_cpu_seconds went backwards: %v then %v", before.UserCPUSeconds, after.UserCPUSeconds)
	}
}

// TestServeBindFailure holds a port and asks Serve for it: the error
// must come back at once, rather than the process running without
// its debug listener.
func TestServeBindFailure(t *testing.T) {
	t.Parallel()

	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() {
		if err := held.Close(); err != nil {
			t.Errorf("close held listener: %v", err)
		}
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err = diag.Serve(t.Context(), held.Addr().String(), logger, time.Second)
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("Serve(%s) error = %v, want %v", held.Addr(), err, syscall.EADDRINUSE)
	}
}

// TestServeStopsOnCancel starts the debug listener, confirms it answers,
// then cancels and expects a clean return.
func TestServeStopsOnCancel(t *testing.T) {
	t.Parallel()

	// Reserve a free port, then release it for Serve. The window in
	// which something else could take it is the same one every
	// ListenAndServe-based test has.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatalf("close probe listener: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	done := make(chan error, 1)
	go func() { done <- diag.Serve(ctx, addr, logger, time.Second) }()

	client := &http.Client{Timeout: 5 * time.Second}
	var resp *http.Response
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/debug/runtime", nil)
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		resp, err = client.Do(req)
		if err == nil {
			break
		}
		// Not up yet: the listener is opened in Serve's goroutine. Any
		// other failure surfaces as the test deadline.
		select {
		case err := <-done:
			t.Fatalf("Serve returned before answering a request: %v", err)
		default:
		}
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close response body: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /debug/runtime status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve after cancel returned %v, want nil", err)
	}
}
