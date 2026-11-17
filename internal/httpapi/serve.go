package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Serve runs h on addr until ctx is done, then shuts down gracefully,
// waiting up to grace for in-flight requests.
func Serve(ctx context.Context, addr string, h http.Handler, logger *slog.Logger, grace time.Duration) error {
	// IdleTimeout is set explicitly because a zero value falls back to
	// ReadTimeout: without it, adding ReadTimeout below would quietly
	// cut keep-alive to 5s, and typeahead leans on connection reuse —
	// a pause between keystrokes should not cost a new handshake.
	//
	// Read and write bounds are generous for what this endpoint actually
	// does. They exist to cap slow clients.
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
	logger.Info("listening (try GET /v1/suggest?q=car; probes at /healthz and /readyz)", slog.String("addr", addr))
	return Run(ctx, srv, logger, grace)
}

// Run serves srv until ctx is done, then shuts it down gracefully,
// waiting up to grace for in-flight requests. It returns nil after a
// clean shutdown and the listen or shutdown error otherwise.
func Run(ctx context.Context, srv *http.Server, logger *slog.Logger, grace time.Duration) error {
	serveErr := make(chan error, 1)

	go func() { serveErr <- srv.ListenAndServe() }()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err

	case <-ctx.Done():
		logger.Info("shutting down", slog.String("addr", srv.Addr), slog.String("grace", grace.String()))
		shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		logger.Info("stopped", slog.String("addr", srv.Addr))
		return nil
	}
}

// ServeAll runs every server concurrently and returns once all have
// stopped. The first to return, with or without an error, cancels the
// context the others were given, so one listener failing to bind takes
// the process down rather than leaving it half up. The returned error
// joins every non-nil result.
func ServeAll(ctx context.Context, servers ...func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		wg sync.WaitGroup
		// mu guards errs.
		mu   sync.Mutex
		errs []error
	)
	for _, serve := range servers {
		wg.Go(func() {
			defer cancel()
			if err := serve(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
