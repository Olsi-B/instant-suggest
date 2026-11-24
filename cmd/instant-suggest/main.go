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
	"io/fs"
	"iter"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/diag"
	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/popularity"
	"instant-suggest/internal/release"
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

	var flags sourceFlags
	flag.Var(&flags.data, "data", "path to a JSONL popularity file, or a directory of them; repeat to index several (default "+defaultData.String()+" when -builds is not given)")
	flag.StringVar(&flags.builds, "builds", "", "published builds directory to serve from, as build-popularity publish writes it; read-only. Needs -build, or -manifest and -shard")
	flag.StringVar(&flags.build, "build", "", "id of the build in -builds to serve whole")
	flag.StringVar(&flags.manifest, "manifest", "", "name inside -builds of a shard manifest, as shard-corpus prints it; requires -shard")
	flag.StringVar(&flags.shard, "shard", "", "which shard of -manifest this process holds")
	// Info level by default. Make it Debug so per-request lines are shown.
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "minimum log level: debug, info, warn, or error")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))

	if err := flags.check(); err != nil {
		logger.Error("invalid flags", slog.Any("error", err))
		os.Exit(2)
	}
	if flags.builds == "" && len(flags.data) == 0 {
		flags.data = defaultData
	}

	logger.Info("building the index...")
	loaded, err := loadIndex(flags)
	if err != nil {
		logger.Error("loading the index", slog.Any("error", err))
		os.Exit(1)
	}
	logLoaded(logger, loaded)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore default signal handling as soon as the first signal
	// lands, so a second Ctrl-C during a slow drain kills the process
	// instead of being swallowed.
	context.AfterFunc(ctx, stop)

	h := httpapi.New(loaded.suggester, logger, loaded.identity)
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

// logLoaded reports what was indexed: at Info normally, at Warn when it
// is nothing. An empty index is served, so a day without activity still
// has a build, but every request then gets no completions, and it is
// also what the wrong files or the wrong shard look like.
func logLoaded(logger *slog.Logger, loaded *loadedIndex) {
	attrs := []any{
		slog.Any("data_paths", loaded.corpora),
		slog.Int("count", loaded.suggester.Len()),
		slog.String("generated_at", loaded.header.GeneratedAt),
		slog.String("elapsed", loaded.elapsed.String()),
		slog.String("build_id", loaded.identity.BuildID),
		slog.String("shard", loaded.identity.Shard),
	}
	if loaded.suggester.Len() == 0 {
		logger.Warn("indexed no queries; every request gets no completions", attrs...)
		return
	}
	logger.Info("indexed queries", attrs...)
}

// sourceFlags are the flags that say what to index: local corpora with
// -data, or a published build in -builds, whole with -build or one
// shard of it with -manifest and -shard.
type sourceFlags struct {
	data     pathList
	builds   string
	build    string
	manifest string
	shard    string
}

// check rejects combinations that name no source, or more than one.
func (f sourceFlags) check() error {
	if f.builds == "" {
		if f.build != "" || f.manifest != "" || f.shard != "" {
			return errors.New("-build, -manifest and -shard need -builds")
		}
		return nil
	}
	switch {
	case len(f.data) > 0:
		return errors.New("-data and -builds cannot be given together")
	case (f.manifest == "") != (f.shard == ""):
		return errors.New("-manifest and -shard must be given together")
	case f.build != "" && f.manifest != "":
		return errors.New("-build and -manifest cannot be given together: the manifest names its build")
	case f.build == "" && f.manifest == "":
		return errors.New("-builds needs -build, or -manifest and -shard")
	}
	return nil
}

// loadedIndex is one complete load of the corpora: the index built from
// them and what an operator wants to know about it.
type loadedIndex struct {
	suggester *suggest.Suggester
	// corpora names what went into the index, in the order it was read:
	// local paths, or names inside the builds directory.
	corpora []string
	// header is the corpus's metadata. The files describe one offline
	// build, so one header stands for all of them.
	header popularity.Header
	// identity is what /readyz and the response headers report.
	identity httpapi.Identity
	// elapsed is how long the build took, excluding resolving and
	// checking the files.
	elapsed time.Duration
}

// source is a corpus resolved and checked, ready to be streamed into
// the index.
type source struct {
	corpora  []string
	header   popularity.Header
	identity httpapi.Identity
	entries  iter.Seq2[popularity.Entry, error]
}

// loadIndex builds a Suggester from the source flags name. The returned
// error names what failed. Nothing is served from a partial load: the
// first unreadable file or bad entry fails the whole call.
func loadIndex(flags sourceFlags) (*loadedIndex, error) {
	var (
		src source
		err error
	)
	if flags.builds == "" {
		src, err = localSource(flags.data)
	} else {
		var root *os.Root
		root, err = os.OpenRoot(flags.builds)
		if err != nil {
			return nil, fmt.Errorf("open builds directory: %w", err)
		}
		// Read-only, and every file under it is closed by the time the
		// index is built, so closing it loses nothing.
		defer func() { _ = root.Close() }()
		if flags.build != "" {
			src, err = buildSource(root.FS(), flags.build)
		} else {
			src, err = shardSource(root.FS(), flags.manifest, shard.ID(flags.shard))
		}
	}
	if err != nil {
		return nil, err
	}

	// Streamed rather than loaded into a slice first: the corpus is
	// only ever one entry plus the index being built.
	start := time.Now()
	suggester, err := suggest.NewFromSeq(src.entries)
	if err != nil {
		return nil, fmt.Errorf("index popularity data: %w", err)
	}

	return &loadedIndex{
		suggester: suggester,
		corpora:   src.corpora,
		header:    src.header,
		identity:  src.identity,
		elapsed:   time.Since(start),
	}, nil
}

// localSource is every popularity file under dataPaths, for a run from
// local corpora rather than a published build.
func localSource(dataPaths []string) (source, error) {
	// A -data entry may name a directory, which stands for the .jsonl
	// files in it, so the paths to index are resolved before anything
	// reads them.
	var corpora []string
	for _, path := range dataPaths {
		found, err := popularity.Files(path)
		if err != nil {
			return source{}, fmt.Errorf("find popularity files under %s: %w", path, err)
		}
		corpora = append(corpora, found...)
	}

	// Every corpus is opened up front, so an unreadable one fails now
	// rather than part-way through indexing.
	var header popularity.Header
	for i, path := range corpora {
		h, err := popularity.ReadHeader(path)
		if err != nil {
			return source{}, fmt.Errorf("read popularity header of %s: %w", path, err)
		}
		if i == 0 {
			header = h
		}
	}
	return source{corpora: corpora, header: header, entries: popularity.AllFiles(corpora...)}, nil
}

// buildSource is the whole corpus of build id in fsys, the builds
// directory.
func buildSource(fsys fs.FS, id string) (source, error) {
	name, err := release.CorpusName(id)
	if err != nil {
		return source{}, err
	}
	header, err := popularity.ReadHeaderFS(fsys, name)
	if err != nil {
		return source{}, fmt.Errorf("read popularity header: %w", err)
	}
	return source{
		corpora:  []string{name},
		header:   header,
		identity: httpapi.Identity{BuildID: id},
		entries:  popularity.AllFS(fsys, name),
	}, nil
}

// shardSource is shard id's spans of the corpus the manifest called
// name in fsys names. Every entry is checked against the manifest's
// table as it is read: one the table gives another shard means the
// wrong manifest or a corpus it was not planned for, and fails the
// load rather than being served. A shard the table does not have fails
// the load too, when Manifest.Entries is first read.
func shardSource(fsys fs.FS, name string, id shard.ID) (source, error) {
	m, err := shard.ReadManifest(fsys, name)
	if err != nil {
		return source{}, fmt.Errorf("read manifest: %w", err)
	}
	header, err := popularity.ReadHeaderFS(fsys, m.Corpus)
	if err != nil {
		return source{}, fmt.Errorf("read popularity header: %w", err)
	}
	return source{
		corpora: []string{m.Corpus},
		header:  header,
		identity: httpapi.Identity{
			BuildID:      m.BuildID,
			TableVersion: m.Version,
			Shard:        string(id),
			Ranges:       m.RangesOf(id),
		},
		entries: m.Assert(id, m.Entries(fsys, id)),
	}, nil
}
