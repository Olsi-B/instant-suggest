package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"instant-suggest/internal/event"
)

// startupLimit bounds how long a test waits for the server to answer.
const startupLimit = 10 * time.Second

func TestRunExitCodes(t *testing.T) {
	t.Parallel()

	// A file where the events directory should be, which fails the
	// writer as soon as it runs.
	notDir := filepath.Join(t.TempDir(), "events")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatalf("WriteFile(%q) error = %v, want none", notDir, err)
	}

	tests := map[string]struct {
		args     []string
		wantCode int
		// wantOut and wantErrOut are contained in the log and in what
		// the flag set prints.
		wantOut, wantErrOut string
	}{
		"help":              {args: []string{"-h"}, wantCode: 0, wantErrOut: "-flush"},
		"unknown flag":      {args: []string{"-nope"}, wantCode: 2, wantErrOut: "not defined: -nope"},
		"bad log level":     {args: []string{"-log-level", "loud"}, wantCode: 2, wantErrOut: "-log-level"},
		"empty queue":       {args: []string{"-queue", "0"}, wantCode: 2, wantOut: "queue size 0"},
		"no flush interval": {args: []string{"-flush", "0s"}, wantCode: 2, wantOut: "flush interval 0s"},
		"name with a slash": {args: []string{"-name", "a/b"}, wantCode: 2, wantOut: "writer name"},
		"unusable address":  {args: []string{"-addr", "127.0.0.1:-1"}, wantCode: 1, wantOut: "server exited"},
		"unusable debug address": {
			args:     []string{"-addr", "127.0.0.1:0", "-debug-addr", "127.0.0.1:-1"},
			wantCode: 1, wantOut: "server exited",
		},
		"writer fails": {
			args:     []string{"-addr", "127.0.0.1:0", "-dir", notDir},
			wantCode: 1, wantOut: "event writer failed",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Defaults a case's own flags override, so that none writes
			// into the package directory or depends on the host's name.
			args := append([]string{"-dir", t.TempDir(), "-name", "test"}, tc.args...)
			var out, errOut bytes.Buffer
			if got := run(t.Context(), args, &out, &errOut); got != tc.wantCode {
				t.Errorf("run(%q) = %d, want %d; log:\n%s%s", args, got, tc.wantCode, &out, &errOut)
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("run(%q) logged %q, want it to contain %q", args, &out, tc.wantOut)
			}
			if !strings.Contains(errOut.String(), tc.wantErrOut) {
				t.Errorf("run(%q) printed %q, want it to contain %q", args, &errOut, tc.wantErrOut)
			}
		})
	}
}

// TestRunWritesAcceptedEvents checks the wiring end to end: events
// accepted over HTTP are in files with their final names once a
// cancelled run has returned 0. The flush interval is far longer than
// the test, so only the shutdown can have written them.
func TestRunWritesAcceptedEvents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var out, errOut bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"-addr", addr, "-dir", dir, "-name", "test", "-flush", "1h"}, &out, &errOut)
	}()

	// Without keep-alives every connection carries one request. With them
	// the transport can dial a spare it never uses, and http.Server waits
	// over 5s, longer than shutdownGrace, before it treats one as idle.
	client := &http.Client{Timeout: startupLimit, Transport: &http.Transport{DisableKeepAlives: true}}
	if !waitHealthy(t, client, addr) {
		cancel()
		t.Fatalf("run() = %d without answering /healthz on %s; log:\n%s%s", <-code, addr, &out, &errOut)
	}

	body := `{"events":[{"type":"search","q":"car rental"},{"type":"click","q":"Cardigan"}]}`
	status, reply := do(t, client, http.MethodPost, "http://"+addr+"/v1/events", body)
	cancel()
	if got := <-code; got != 0 {
		t.Errorf("run() after cancel = %d, want 0; log:\n%s%s", got, &out, &errOut)
	}
	if status != http.StatusAccepted {
		t.Fatalf("POST /v1/events = %d %s, want %d", status, reply, http.StatusAccepted)
	}

	open, err := filepath.Glob(filepath.Join(dir, "*", "*", "*.open"))
	if err != nil || len(open) != 0 {
		t.Errorf("unfinished event files = %q, %v; want none", open, err)
	}
	want := []string{"search car rental", "click Cardigan"}
	if got := writtenEvents(t, dir); !slices.Equal(got, want) {
		t.Errorf("events written = %q, want %q", got, want)
	}
}

// freeAddr returns a loopback address nothing listened on a moment ago.
// run takes an address, not a listener, and does not report the port it
// got for :0, so the port has to be chosen before it starts.
func freeAddr(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen error = %v, want none", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing the listener on %s: %v", addr, err)
	}
	return addr
}

// waitHealthy polls /healthz on addr until it answers 200, and reports
// whether it did within startupLimit.
func waitHealthy(t *testing.T, client *http.Client, addr string) bool {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), startupLimit)
	defer cancel()
	retry := time.NewTicker(5 * time.Millisecond)
	defer retry.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/healthz", nil)
		if err != nil {
			t.Fatalf("NewRequest(/healthz) error = %v, want none", err)
		}
		// An error means the server is not listening yet.
		if resp, err := client.Do(req); err == nil {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("closing the /healthz body: %v", err)
			}
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-retry.C:
		}
	}
}

// do sends one request and returns the status and body of the answer.
func do(t *testing.T, client *http.Client, method, url, body string) (int, string) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest(%s %s) error = %v, want none", method, url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s error = %v, want none", method, url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("closing the body of %s %s: %v", method, url, err)
		}
	}()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the answer to %s %s: %v", method, url, err)
	}
	return resp.StatusCode, string(reply)
}

// writtenEvents returns "<type> <query>" for every event in the finished
// files under dir, in the order written.
func writtenEvents(t *testing.T, dir string) []string {
	t.Helper()

	// The paths sort by day, then hour, so a test that runs across the
	// top of an hour still reads its events in order.
	paths, err := filepath.Glob(filepath.Join(dir, "*", "*", "test-*.jsonl"))
	if err != nil {
		t.Fatalf("Glob error = %v, want none", err)
	}
	var got []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v, want none", path, err)
		}
		d := event.NewDecoder(bytes.NewReader(data))
		for {
			ev, err := d.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("decoding %s: error = %v, want none", path, err)
			}
			got = append(got, string(ev.Type)+" "+ev.Query)
		}
	}
	return got
}
