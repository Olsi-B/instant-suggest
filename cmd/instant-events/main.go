// Command instant-events takes in search and click events over HTTP and
// writes them to the hourly files build-popularity rolls up:
//
//	<dir>/<YYYY-MM-DD>/<HH>/<name>-<n>.jsonl
//
// It is its own process so the suggest path stays read-only (DESIGN.md
// §7.2): nothing here is loaded by instant-suggest, and an overloaded
// writer drops events rather than slowing anyone down.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"instant-suggest/internal/capture"
	"instant-suggest/internal/diag"
	"instant-suggest/internal/httpapi"
)

// shutdownGrace bounds how long shutdown waits for in-flight requests.
// The queued events are written after that, however long it takes.
const shutdownGrace = 5 * time.Second

func main() {
	addr := flag.String("addr", ":8081", "address to listen on")
	debugAddr := flag.String("debug-addr", "", "address for the pprof and runtime-counter endpoints; off when empty")
	dir := flag.String("dir", "_events", "directory the hourly event files are written under")
	name := flag.String("name", "", "this writer's name in its file names; unique among writers sharing -dir (default the host name)")
	queue := flag.Int("queue", 8192, "events that may wait for the disk before new ones are dropped")
	flushEvery := flag.Duration("flush", time.Second, "longest an event is buffered before it is written to its file")
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))

	if *name == "" {
		host, err := os.Hostname()
		if err != nil {
			logger.Error("no -name given and the host name is unavailable", slog.Any("error", err))
			os.Exit(2)
		}
		*name = host
	}
	w, err := capture.New(capture.Options{Dir: *dir, Name: *name, Queue: *queue, FlushEvery: *flushEvery}, logger)
	if err != nil {
		logger.Error("invalid flags", slog.Any("error", err))
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling as soon as the first signal
	// lands, so a second Ctrl-C during a slow drain kills the process.
	context.AfterFunc(ctx, stop)

	// The writer outlives the listeners: it is stopped only once they
	// have shut down, so it takes events for as long as the grace lets
	// requests finish. A handler still running past the grace has its
	// events refused (capture.ErrStopped) and reports them dropped. A
	// writer that fails stops the listeners instead of leaving them to
	// drop every event.
	serveCtx, stopServing := context.WithCancel(ctx)
	defer stopServing()
	writerCtx, stopWriter := context.WithCancel(context.Background())
	defer stopWriter()
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- w.Run(writerCtx)
		stopServing()
	}()

	// The same bounds as the suggest server's: a request is one small
	// body, and the limits are there to cap slow clients.
	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.NewEvents(w, logger),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	logger.Info("listening (POST /v1/events; probe at /healthz)",
		slog.String("addr", *addr),
		slog.String("dir", *dir),
		slog.String("name", *name),
	)
	servers := []func(context.Context) error{
		func(ctx context.Context) error { return httpapi.Run(ctx, srv, logger, shutdownGrace) },
	}
	if *debugAddr != "" {
		servers = append(servers, func(ctx context.Context) error { return diag.Serve(ctx, *debugAddr, logger, shutdownGrace) })
	}
	serveErr := httpapi.ServeAll(serveCtx, servers...)

	stopWriter()
	writeErr := <-writerDone
	stats := w.Stats()
	logger.Info("stopped",
		slog.Int64("written", stats.Written),
		slog.Int64("dropped", stats.Dropped),
	)
	if serveErr != nil {
		logger.Error("server exited", slog.Any("error", serveErr))
	}
	if writeErr != nil {
		logger.Error("event writer failed", slog.Any("error", writeErr))
	}
	if serveErr != nil || writeErr != nil {
		os.Exit(1)
	}
}
