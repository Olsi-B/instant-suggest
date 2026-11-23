package capture

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"instant-suggest/internal/event"
)

// The rollover timer runs on the monotonic clock, so a wall clock that
// falls behind fires it before the hour is over. The writer must keep
// the hour's file open until the wall clock says the hour has ended,
// rather than finishing it and opening a second file for the same hour.
// Inside a synctest bubble both clocks are one fake clock, so the wall
// clock's lag is injected through w.now.
func TestRunEndsHourByWallClock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w, err := New(Options{Dir: dir, Name: "w", Queue: 8, FlushEvery: time.Second}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("New() error = %v, want none", err)
		}
		// lag is how far the wall clock is behind the monotonic one.
		var lag atomic.Int64
		w.now = func() time.Time { return time.Now().Add(-time.Duration(lag.Load())) }

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- w.Run(ctx) }()
		hourDir := filepath.Join(dir, "2000-01-01", "00")

		if err := w.Offer(event.Search, "early"); err != nil {
			t.Fatalf("Offer() error = %v, want none", err)
		}
		synctest.Wait() // the hour's file is open and its timer set
		lag.Store(int64(200 * time.Millisecond))

		// The timer fires at 01:00 monotonic, when the wall clock reads
		// 00:59:59.8; this event is stamped 00:59:59.9.
		time.Sleep(time.Hour + 100*time.Millisecond)
		synctest.Wait()
		if err := w.Offer(event.Search, "late"); err != nil {
			t.Fatalf("Offer() error = %v, want none", err)
		}
		// Past 01:00 by the wall clock, the hour's file is finished by
		// the timer, not by stopping.
		time.Sleep(time.Second)
		synctest.Wait()
		entries, err := os.ReadDir(hourDir)
		if err != nil {
			t.Fatalf("list %s: %v", hourDir, err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if want := []string{"w-1.jsonl"}; !slices.Equal(names, want) {
			t.Fatalf("files in hour 00 = %q, want %q", names, want)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}
		f, err := os.Open(filepath.Join(hourDir, "w-1.jsonl"))
		if err != nil {
			t.Fatalf("open events file: %v", err)
		}
		t.Cleanup(func() {
			// Read-only, so a failed close loses nothing.
			if err := f.Close(); err != nil {
				t.Errorf("close events file: %v", err)
			}
		})
		var got []string
		d := event.NewDecoder(f)
		for {
			ev, err := d.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("decoding w-1.jsonl: error = %v, want none", err)
			}
			got = append(got, ev.Query)
		}
		if want := []string{"early", "late"}; !slices.Equal(got, want) {
			t.Errorf("events in w-1.jsonl = %q, want %q", got, want)
		}
	})
}
