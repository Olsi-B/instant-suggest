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
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/diag"
	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/popularity"
	"instant-suggest/internal/shard"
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
	debugAddr := flag.String("debug-addr", "", "address for the pprof and runtime-counter endpoints; off when empty")
	defaultData := pathList{"_data"}

	var dataPaths pathList
	flag.Var(&dataPaths, "data", "path to a JSONL popularity file, or a directory of them; repeat to index several (default "+defaultData.String()+", or the shard's files from -manifest)")
	manifestPath := flag.String("manifest", "", "manifest of a sharded build; requires -shard")
	shardID := flag.String("shard", "", "which shard of -manifest this process holds")
	// Info level by default. Make it Debug so per-request lines are shown.
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))

	var (
		identity httpapi.Identity
		table    *shard.Table
	)
	if (*manifestPath == "") != (*shardID == "") {
		logger.Error("-manifest and -shard must be given together")
		os.Exit(2)
	}
	if *manifestPath != "" {
		m, err := shard.ReadManifest(*manifestPath)
		if err != nil {
			logger.Error("reading manifest", slog.Any("error", err))
			os.Exit(1)
		}
		files, err := m.ShardFiles(shard.ID(*shardID))
		if err != nil {
			logger.Error("resolving shard files", slog.Any("error", err))
			os.Exit(1)
		}
		table = &m.Table
		identity = httpapi.Identity{
			BuildID:      m.BuildID,
			TableVersion: m.Version,
			Shard:        *shardID,
			Ranges:       m.RangesOf(shard.ID(*shardID)),
		}
		if len(dataPaths) == 0 {
			dataPaths = files
		}
	}
	if len(dataPaths) == 0 {
		dataPaths = defaultData
	}

	logger.Info("building the index...")
	loaded, err := loadIndex(dataPaths, table, shard.ID(*shardID))
	if err != nil {
		logger.Error("loading the index", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("indexed queries",
		slog.Any("data_paths", loaded.corpora),
		slog.Int("count", loaded.suggester.Len()),
		slog.String("generated_at", loaded.header.GeneratedAt),
		slog.String("elapsed", loaded.elapsed.String()),
		slog.String("build_id", identity.BuildID),
		slog.String("shard", identity.Shard),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling as soon as the first signal
	// lands, so a second Ctrl-C during a slow drain kills the process
	// instead of being swallowed.
	context.AfterFunc(ctx, stop)

	h := httpapi.New(loaded.suggester, logger, identity)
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
//
// table, when set, is the boundary table the files were split with and
// id the shard this process holds; an entry the table gives to another
// shard fails the load the same way, because it means the process was
// started with the wrong files or the wrong table.
func loadIndex(dataPaths []string, table *shard.Table, id shard.ID) (*loadedIndex, error) {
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
	entries := popularity.AllFiles(corpora...)
	if table != nil {
		entries = table.Assert(id, entries)
	}
	suggester, err := suggest.NewFromSeq(entries)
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
