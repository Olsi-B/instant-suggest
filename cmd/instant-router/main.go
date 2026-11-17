// Command instant-router is the edge of a sharded deployment. It serves
// the same HTTP API as instant-suggest, answering short prefixes from
// the build's short-prefix table and forwarding every other prefix to
// the shard that owns it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/diag"
	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/router"
	"instant-suggest/internal/shard"
)

// shutdownGrace bounds how long shutdown waits for in-flight requests.
const shutdownGrace = 5 * time.Second

// shardList collects -shard flags of the form id=url.
type shardList map[shard.ID]string

func (s shardList) String() string {
	parts := make([]string, 0, len(s))
	for id, u := range s {
		parts = append(parts, string(id)+"="+u)
	}
	return strings.Join(parts, " ")
}

// Set adds one shard's address; a shard given twice is an error, since
// the second is either a typo or a replica list the router does not
// keep.
func (s shardList) Set(v string) error {
	id, u, ok := strings.Cut(v, "=")
	if !ok || id == "" || u == "" {
		return fmt.Errorf("%q: want id=url", v)
	}
	if _, dup := s[shard.ID(id)]; dup {
		return fmt.Errorf("%q: shard %s given twice", v, id)
	}
	s[shard.ID(id)] = u
	return nil
}

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	debugAddr := flag.String("debug-addr", "", "address for the pprof and runtime-counter endpoints; off when empty")
	manifestPath := flag.String("manifest", "", "manifest of the build to route for (required)")
	shards := make(shardList)
	flag.Var(shards, "shard", "address of one shard as id=url; repeat for each shard")
	shardTimeout := flag.Duration("shard-timeout", 300*time.Millisecond, "bound on one call to a shard")
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	if *manifestPath == "" {
		logger.Error("-manifest is required")
		os.Exit(2)
	}

	m, err := shard.ReadManifest(*manifestPath)
	if err != nil {
		logger.Error("reading manifest", slog.Any("error", err))
		os.Exit(1)
	}
	short, err := shard.ReadShortPrefix(m.ShortPrefixPath())
	if err != nil {
		logger.Error("reading short-prefix table", slog.Any("error", err))
		os.Exit(1)
	}

	// One client for every shard call, so connections to the shards are
	// reused across keystrokes. Idle connections per host are raised
	// from the default because every shard is one host.
	client := &http.Client{
		Timeout: *shardTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: *shardTimeout}).DialContext,
			MaxIdleConns:          512 * len(shards),
			MaxIdleConnsPerHost:   512,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: *shardTimeout,
		},
	}
	rt, err := router.New(router.Config{
		Manifest: m,
		Short:    short,
		Shards:   shards,
		Client:   client,
		Logger:   logger,
	})
	if err != nil {
		logger.Error("configuring router", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("routing",
		slog.String("build_id", m.BuildID),
		slog.Int("table_version", m.Version),
		slog.Int("shards", len(m.Shards())),
		slog.Int("short_prefix_depth", short.Depth()),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling as soon as the first signal
	// lands, so a second Ctrl-C during a slow drain kills the process
	// instead of being swallowed.
	context.AfterFunc(ctx, stop)

	h := httpapi.New(rt, logger, httpapi.Identity{BuildID: m.BuildID, TableVersion: m.Version})
	servers := []func(context.Context) error{
		func(ctx context.Context) error { return httpapi.Serve(ctx, *addr, h, logger, shutdownGrace) },
	}
	if *debugAddr != "" {
		servers = append(servers, func(ctx context.Context) error { return diag.Serve(ctx, *debugAddr, logger, shutdownGrace) })
	}
	if err := httpapi.ServeAll(ctx, servers...); err != nil {
		logger.Error("server exited", slog.Any("error", err))
		os.Exit(1)
	}
}
