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
	buildsDir := flag.String("builds", "", "published builds directory the manifest is in, read-only (required)")
	manifestName := flag.String("manifest", "", "name inside -builds of the shard manifest to route for, as shard-corpus prints it (required)")
	shards := make(shardList)
	flag.Var(shards, "shard", "address of one shard as id=url; repeat for each shard")
	shardTimeout := flag.Duration("shard-timeout", 300*time.Millisecond, "bound on one call to a shard")
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	if *buildsDir == "" || *manifestName == "" {
		logger.Error("-builds and -manifest are required")
		os.Exit(2)
	}

	m, short, err := readBuild(*buildsDir, *manifestName)
	if err != nil {
		logger.Error("reading the build", slog.Any("error", err))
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
	logRouting(logger, m, short)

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

// logRouting reports the build the router serves: at Info normally, at
// Warn when the build holds no entries. An empty build is served, so a
// day without activity still has one, but every request then gets no
// completions.
func logRouting(logger *slog.Logger, m *shard.Manifest, short *shard.ShortPrefix) {
	var entries int
	for _, part := range m.Parts {
		entries += part.Entries
	}
	attrs := []any{
		slog.String("build_id", m.BuildID),
		slog.Int("table_version", m.Version),
		slog.Int("shards", len(m.Shards())),
		slog.Int("entries", entries),
		slog.Int("short_prefix_depth", short.Depth()),
	}
	if entries == 0 {
		logger.Warn("routing an empty build; every request gets no completions", attrs...)
		return
	}
	logger.Info("routing", attrs...)
}

// readBuild reads the manifest called name in the builds directory dir
// and the short-prefix table it names. Both are read once, at startup;
// the router never reads the directory again.
func readBuild(dir, name string) (*shard.Manifest, *shard.ShortPrefix, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open builds directory: %w", err)
	}
	// Read-only, and both files are closed by the time it returns, so
	// closing it loses nothing.
	defer func() { _ = root.Close() }()

	m, err := shard.ReadManifest(root.FS(), name)
	if err != nil {
		return nil, nil, fmt.Errorf("read manifest: %w", err)
	}
	short, err := shard.ReadShortPrefix(root.FS(), m.ShortPrefix)
	if err != nil {
		return nil, nil, fmt.Errorf("read short-prefix table: %w", err)
	}
	return m, short, nil
}
