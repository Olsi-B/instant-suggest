// Command instant-suggest serves typeahead completions over HTTP.
//
// The corpus is streamed into a radix tree in memory at startup and
// ranked as it is inserted, so a request is a prefix walk plus a copy of
// an already-ordered list — no ranking, disk, or database work on the
// request path.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

// shutdownGrace bounds how long shutdown waits for in-flight requests.
const shutdownGrace = 5 * time.Second

// pathList collects a flag given more than once. Package flag prints
// String as the value's default, and a flag.Value cannot carry a
// multi-value one, so the real default is applied after Parse instead —
// which also makes an explicit -data replace the defaults rather than
// add to them.
type pathList []string

func (p *pathList) String() string { return strings.Join(*p, ", ") }

// Set appends one occurrence of the flag.
func (p *pathList) Set(v string) error {
	if v == "" {
		return errors.New("path is empty")
	}
	*p = append(*p, v)
	return nil
}

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	defaultData := pathList{"_data"}

	var dataPaths pathList
	flag.Var(&dataPaths, "data", "path to a JSONL popularity file, or a directory of them; repeat to index several (default "+defaultData.String()+")")
	// Info level by default. Make it Debug so per-request lines are shown.
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	if len(dataPaths) == 0 {
		dataPaths = defaultData
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	logger.Info("building the index...")
	loaded, err := loadIndex(dataPaths)
	if err != nil {
		logger.Error("loading the index", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("indexed queries",
		slog.Any("data_paths", loaded.corpora),
		slog.Int("count", loaded.suggester.Len()),
		slog.String("generated_at", loaded.header.GeneratedAt),
		slog.String("elapsed", loaded.elapsed.String()),
	)
	suggester := loaded.suggester

	// IdleTimeout is set explicitly because a zero value falls back to
	// ReadTimeout: without it, adding ReadTimeout below would quietly
	// cut keep-alive to 5s, and typeahead leans on connection reuse —
	// a pause between keystrokes should not cost a new handshake.
	//
	// Read and write bounds are generous for what this endpoint actually does.
	// They exist to cap slow clients.
	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.New(suggester, logger),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Buffered so the goroutine can report and exit even when the
	// select below has already left on the signal branch.
	serveErr := make(chan error, 1)
	logger.Info("listening (try GET /v1/suggest?q=car; probes at /healthz and /readyz)", slog.String("addr", *addr))
	go func() { serveErr <- srv.ListenAndServe() }()

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("server exited", slog.Any("error", err))
			os.Exit(1)
		}

	case <-ctx.Done():
		// Restore default signal handling first, so a second Ctrl-C
		// during a slow drain kills the process instead of being
		// swallowed.
		stop()
		logger.Info("shutting down", slog.String("grace", shutdownGrace.String()))

		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("shutdown", slog.Any("error", err))
			os.Exit(1)
		}
		logger.Info("stopped")
	}
}

// loadedIndex is one complete load of the corpora: the index built from
// them and what an operator wants to know about it.
type loadedIndex struct {
	suggester *suggest.Suggester
	// corpora is every file that went into the index, in the order it
	// was read.
	corpora []string
	// header is the first corpus's metadata. The files describe one
	// offline build, so one header stands for all of them.
	header popularity.Header
	// elapsed is how long the build took, excluding resolving and
	// checking the files.
	elapsed time.Duration
}

// loadIndex builds a Suggester from every popularity file under dataPaths.
// The returned error names the path that failed. Nothing is served
// from a partial load: the first unreadable file fails the whole call.
func loadIndex(dataPaths []string) (*loadedIndex, error) {
	// A -data entry may name a directory, which stands for the .jsonl
	// files in it, so the paths to index are resolved before anything
	// reads them.
	var corpora []string
	for _, path := range dataPaths {
		found, err := popularity.Files(path)
		if err != nil {
			return nil, fmt.Errorf("find popularity files under %s: %w", path, err)
		}
		corpora = append(corpora, found...)
	}

	// Every corpus is opened up front, so an unreadable one fails now
	// rather than part-way through indexing.
	var header popularity.Header
	for i, path := range corpora {
		h, err := popularity.ReadHeader(path)
		if err != nil {
			return nil, fmt.Errorf("read popularity header of %s: %w", path, err)
		}
		if i == 0 {
			header = h
		}
	}

	// Streamed rather than loaded into a slice first: the corpus is
	// only ever one entry plus the index being built.
	start := time.Now()
	suggester, err := suggest.NewFromSeq(popularity.AllFiles(corpora...))
	if err != nil {
		return nil, fmt.Errorf("index popularity data: %w", err)
	}

	return &loadedIndex{
		suggester: suggester,
		corpora:   corpora,
		header:    header,
		elapsed:   time.Since(start),
	}, nil
}
