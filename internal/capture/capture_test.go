package capture_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"instant-suggest/internal/capture"
	"instant-suggest/internal/event"
)

// Inside a synctest bubble the clock starts at midnight UTC on
// 2000-01-01, so the first hour's files are under this directory.
const firstHour = "2000-01-01/00"

func newWriter(t *testing.T, dir string, queue int) *capture.Writer {
	t.Helper()
	w, err := capture.New(capture.Options{Dir: dir, Name: "w", Queue: queue, FlushEvery: time.Second}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("capture.New() error = %v, want none", err)
	}
	return w
}

// start runs w until the returned stop is called, which returns what
// Run returned.
func start(t *testing.T, w *capture.Writer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	return func() error {
		cancel()
		return <-done
	}
}

func offer(t *testing.T, w *capture.Writer, typ event.Type, query string) {
	t.Helper()
	if err := w.Offer(typ, query); err != nil {
		t.Fatalf("Offer(%q, %q) error = %v, want none", typ, query, err)
	}
}

// readEvents decodes every event in path, failing on any invalid line.
func readEvents(t *testing.T, path string) []event.Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open events file: %v", err)
	}
	defer func() {
		// Read-only, so nothing is lost if closing fails, but it is
		// still not expected.
		if err := f.Close(); err != nil {
			t.Errorf("close %s: %v", path, err)
		}
	}()
	var got []event.Event
	d := event.NewDecoder(f)
	for {
		ev, err := d.Next()
		if errors.Is(err, io.EOF) {
			return got
		}
		if err != nil {
			t.Fatalf("decoding %s: error = %v, want none", path, err)
		}
		got = append(got, ev)
	}
}

// files lists every file under dir, relative to it, in lexical order.
func files(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		got = append(got, filepath.ToSlash(rel))
		return err
	})
	if err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	return got
}

func TestRunWritesAndFinishesOnStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 8)
		stop := start(t, w)

		time.Sleep(90 * time.Second)
		offer(t, w, event.Search, "Car Rental")
		offer(t, w, event.Click, "car rental")
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}

		if got, want := files(t, dir), []string{firstHour + "/w-1.jsonl"}; !slices.Equal(got, want) {
			t.Fatalf("files after Run = %q, want %q", got, want)
		}
		at := time.Date(2000, 1, 1, 0, 1, 30, 0, time.UTC)
		want := []event.Event{
			{Time: at, Type: event.Search, Query: "Car Rental"},
			{Time: at, Type: event.Click, Query: "car rental"},
		}
		if got := readEvents(t, filepath.Join(dir, firstHour, "w-1.jsonl")); !slices.EqualFunc(got, want, sameEvent) {
			t.Errorf("events written = %+v, want %+v", got, want)
		}
		if got, want := w.Stats(), (capture.Stats{Written: 2}); got != want {
			t.Errorf("Stats() = %+v, want %+v", got, want)
		}
	})
}

func sameEvent(a, b event.Event) bool {
	return a.Time.Equal(b.Time) && a.Type == b.Type && a.Query == b.Query
}

func TestRunFlushesWhileOpen(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 8)
		stop := start(t, w)
		defer func() {
			if err := stop(); err != nil {
				t.Errorf("Run() error = %v, want none", err)
			}
		}()

		offer(t, w, event.Search, "car")
		synctest.Wait()
		open := filepath.Join(dir, firstHour, "w-1.jsonl.open")
		if got := readEvents(t, open); len(got) != 0 {
			t.Fatalf("events in %s before the flush interval = %+v, want none", open, got)
		}

		time.Sleep(time.Second)
		synctest.Wait()
		if got := readEvents(t, open); len(got) != 1 || got[0].Query != "car" {
			t.Errorf("events in %s after the flush interval = %+v, want the one offered", open, got)
		}
	})
}

func TestRunRollsOverEachHour(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 8)
		stop := start(t, w)

		offer(t, w, event.Search, "first")
		synctest.Wait()

		// No event arrives at the hour, and the file is finished anyway,
		// so a rollup of the hour never waits on traffic.
		time.Sleep(time.Hour)
		synctest.Wait()
		if got, want := files(t, dir), []string{firstHour + "/w-1.jsonl"}; !slices.Equal(got, want) {
			t.Fatalf("files after the hour = %q, want %q", got, want)
		}

		offer(t, w, event.Search, "second")
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}
		want := []string{firstHour + "/w-1.jsonl", "2000-01-01/01/w-1.jsonl"}
		if got := files(t, dir); !slices.Equal(got, want) {
			t.Fatalf("files after Run = %q, want %q", got, want)
		}
		if got := readEvents(t, filepath.Join(dir, "2000-01-01/01/w-1.jsonl")); len(got) != 1 || got[0].Query != "second" {
			t.Errorf("events in the second hour = %+v, want only %q", got, "second")
		}
	})
}

func TestRunCrossesMidnight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 8)
		time.Sleep(24*time.Hour - time.Minute)
		stop := start(t, w)

		offer(t, w, event.Search, "late")
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		offer(t, w, event.Search, "early")
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}

		want := []string{"2000-01-01/23/w-1.jsonl", "2000-01-02/00/w-1.jsonl"}
		if got := files(t, dir); !slices.Equal(got, want) {
			t.Errorf("files = %q, want %q", got, want)
		}
	})
}

func TestRunRecoversAndContinuesNumbering(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		hourDir := filepath.Join(dir, firstHour)
		if err := os.MkdirAll(hourDir, 0o755); err != nil {
			t.Fatal(err)
		}
		// What a crash leaves: this writer's open file, ending in a cut
		// line, and another writer's, which must be left alone.
		left := `{"ts":"2000-01-01T00:00:01Z","type":"search","q":"kept"}` + "\n" + `{"ts":"2000-01-0`
		for name, content := range map[string]string{
			"w-1.jsonl.open":     left,
			"other-1.jsonl.open": "",
			"w-x.jsonl.open":     "",
		} {
			if err := os.WriteFile(filepath.Join(hourDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		w := newWriter(t, dir, 8)
		stop := start(t, w)
		offer(t, w, event.Search, "new")
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}

		want := []string{
			firstHour + "/other-1.jsonl.open",
			firstHour + "/w-1.jsonl",
			firstHour + "/w-2.jsonl",
			firstHour + "/w-x.jsonl.open",
		}
		if got := files(t, dir); !slices.Equal(got, want) {
			t.Fatalf("files = %q, want %q", got, want)
		}
		if got := readEvents(t, filepath.Join(hourDir, "w-2.jsonl")); len(got) != 1 || got[0].Query != "new" {
			t.Errorf("events in the new file = %+v, want only %q", got, "new")
		}
	})
}

func TestOfferDropsWhenFull(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 1)

		offer(t, w, event.Search, "queued")
		if err := w.Offer(event.Search, "dropped"); !errors.Is(err, capture.ErrQueueFull) {
			t.Fatalf("Offer() on a full queue error = %v, want %v", err, capture.ErrQueueFull)
		}
		if err := start(t, w)(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}
		if got, want := w.Stats(), (capture.Stats{Written: 1, Dropped: 1}); got != want {
			t.Errorf("Stats() = %+v, want %+v", got, want)
		}
	})
}

func TestOfferRejectsInvalid(t *testing.T) {
	t.Parallel()

	w := newWriter(t, t.TempDir(), 8)
	tests := map[string]struct {
		typ   event.Type
		query string
	}{
		"unknown type": {typ: "view", query: "car"},
		"blank query":  {typ: event.Search, query: "  "},
		"invisible":    {typ: event.Search, query: "car\u200b"},
		"long query":   {typ: event.Click, query: strings.Repeat("a", event.MaxQueryBytes+1)},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := w.Offer(tc.typ, tc.query); err == nil || errors.Is(err, capture.ErrQueueFull) {
				t.Errorf("Offer(%q, %q) error = %v, want a validation error", tc.typ, tc.query, err)
			}
		})
	}
	if got := w.Stats(); got != (capture.Stats{}) {
		t.Errorf("Stats() after invalid offers = %+v, want zero", got)
	}
}

func TestRunFailsOnUnusableDir(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// A file where the directory should be.
		dir := filepath.Join(t.TempDir(), "events")
		if err := os.WriteFile(dir, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		w := newWriter(t, dir, 8)
		if err := w.Run(t.Context()); err == nil {
			t.Fatal("Run() with a file as Dir error = nil, want one")
		}
		if err := w.Offer(event.Search, "late"); !errors.Is(err, capture.ErrStopped) {
			t.Errorf("Offer() after a failed Run error = %v, want %v", err, capture.ErrStopped)
		}
	})
}

// An event offered once Run is stopping must be refused, not queued
// where nothing will ever write it.
func TestOfferAfterStopIsRefused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 8)
		stop := start(t, w)

		offer(t, w, event.Search, "in time")
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}
		if err := w.Offer(event.Search, "late"); !errors.Is(err, capture.ErrStopped) {
			t.Fatalf("Offer() after Run returned error = %v, want %v", err, capture.ErrStopped)
		}

		got := readEvents(t, filepath.Join(dir, firstHour, "w-1.jsonl"))
		if len(got) != 1 || got[0].Query != "in time" {
			t.Errorf("events written = %+v, want only %q", got, "in time")
		}
		if got, want := w.Stats(), (capture.Stats{Written: 1}); got != want {
			t.Errorf("Stats() = %+v, want %+v", got, want)
		}
	})
}

func TestNewRejectsOptions(t *testing.T) {
	t.Parallel()

	valid := capture.Options{Dir: "events", Name: "host-1.local", Queue: 1, FlushEvery: time.Second}
	tests := map[string]func(*capture.Options){
		"no dir":           func(o *capture.Options) { o.Dir = "" },
		"no name":          func(o *capture.Options) { o.Name = "" },
		"name with slash":  func(o *capture.Options) { o.Name = "a/b" },
		"dot name":         func(o *capture.Options) { o.Name = ".w" },
		"long name":        func(o *capture.Options) { o.Name = strings.Repeat("w", 65) },
		"zero queue":       func(o *capture.Options) { o.Queue = 0 },
		"zero flush":       func(o *capture.Options) { o.FlushEvery = 0 },
		"negative flush":   func(o *capture.Options) { o.FlushEvery = -time.Second },
		"non-ASCII letter": func(o *capture.Options) { o.Name = "wé" },
	}

	if _, err := capture.New(valid, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("capture.New(%+v) error = %v, want none", valid, err)
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := valid
			mutate(&opts)
			if _, err := capture.New(opts, slog.New(slog.DiscardHandler)); err == nil {
				t.Errorf("capture.New(%+v) error = nil, want one", opts)
			}
		})
	}
}

// Every offer from many goroutines is either written or counted as
// dropped, never lost between the two.
func TestOfferConcurrent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		w := newWriter(t, dir, 16)
		stop := start(t, w)

		const offerers, each = 8, 200
		var wg sync.WaitGroup
		for range offerers {
			wg.Go(func() {
				for range each {
					if err := w.Offer(event.Search, "car"); err != nil && !errors.Is(err, capture.ErrQueueFull) {
						t.Errorf("Offer() error = %v, want none or %v", err, capture.ErrQueueFull)
					}
				}
			})
		}
		wg.Wait()
		if err := stop(); err != nil {
			t.Fatalf("Run() error = %v, want none", err)
		}

		stats := w.Stats()
		if got := stats.Written + stats.Dropped; got != offerers*each {
			t.Errorf("Stats() = %+v, written + dropped = %d, want %d", stats, got, offerers*each)
		}
		if got := len(readEvents(t, filepath.Join(dir, firstHour, "w-1.jsonl"))); int64(got) != stats.Written {
			t.Errorf("events in the file = %d, want Stats().Written = %d", got, stats.Written)
		}
	})
}
