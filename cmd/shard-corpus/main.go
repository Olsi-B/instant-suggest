// Command shard-corpus plans how a published build is served sharded:
// it reads the build's corpus once and writes, beside it, a manifest
// giving the byte spans of every shard's entries along a boundary
// table, and the short-prefix table the router answers short prefixes
// from. Nothing is copied; each shard reads its spans of the one
// corpus. It runs offline, once per build and table; nothing here is
// on the serving path.
//
// The output is <builds>/<id>/shards-v<table version>-d<depth>/, and
// the manifest's name inside the builds directory is what the shards and
// the router are started with. -print-manifest prints that name without
// planning anything.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path"
	"syscall"
	"time"

	"instant-suggest/internal/release"
	"instant-suggest/internal/shard"
)

func main() {
	buildsDir := flag.String("builds", "", "published builds directory, as build-popularity publish writes it (required)")
	buildID := flag.String("build", "", "id of the build to plan (default the one LATEST names)")
	tablePath := flag.String("table", "", "boundary table to plan the shards by (required)")
	depth := flag.Int("depth", 0, "longest prefix the short-prefix table answers (default the table's depth, at least 1)")
	printManifest := flag.Bool("print-manifest", false, "print the manifest's name inside -builds and exit, without planning or checking that it was planned")
	flag.Parse()

	// Logs go to stderr so that stdout carries only what
	// -print-manifest prints, for a shell to capture.
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if *buildsDir == "" || *tablePath == "" {
		logger.Error("-builds and -table are required")
		os.Exit(2)
	}
	if *depth < 0 {
		logger.Error("-depth is negative", slog.Int("depth", *depth))
		os.Exit(2)
	}

	table, err := shard.ReadTable(*tablePath)
	if err != nil {
		logger.Error("reading boundary table", slog.Any("error", err))
		os.Exit(1)
	}

	if *printManifest {
		name, err := manifestName(*buildsDir, *buildID, table, *depth)
		if err != nil {
			logger.Error("naming the manifest", slog.Any("error", err))
			os.Exit(1)
		}
		if _, err := fmt.Println(name); err != nil {
			logger.Error("printing the manifest's name", slog.Any("error", err))
			os.Exit(1)
		}
		return
	}

	// Ctrl-C should reach the plan rather than kill the process, so it
	// stops between lines and leaves the previous manifest in place.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	id, result, err := run(ctx, *buildsDir, *buildID, table, *depth)
	if err != nil {
		logger.Error("planning shards", slog.Any("error", err))
		os.Exit(1)
	}

	perShard := make([]any, 0, len(result.PerShard))
	for _, sid := range table.Shards() {
		perShard = append(perShard, slog.Int(string(sid), result.PerShard[sid]))
	}
	level := slog.LevelInfo
	if result.Entries == 0 {
		// Planned all the same, so an empty build can be served; its
		// shards then answer nothing.
		level = slog.LevelWarn
	}
	logger.Log(ctx, level, "planned shards",
		slog.String("manifest", result.Manifest),
		slog.String("build_id", id),
		slog.Int("table_version", table.Version),
		slog.Int("entries", result.Entries),
		slog.Group("per_shard", perShard...),
		slog.String("elapsed", time.Since(start).String()),
	)
}

// run plans build id in dir, or the published build when id is empty,
// holding the builds directory's lock so a concurrent prune cannot
// remove the build part-way. It returns the id it planned.
func run(ctx context.Context, dir, id string, table shard.Table, depth int) (string, shard.PlanResult, error) {
	unlock, err := release.Lock(dir)
	if err != nil {
		return "", shard.PlanResult{}, err
	}
	defer unlock()

	id, err = resolveID(dir, id)
	if err != nil {
		return "", shard.PlanResult{}, err
	}
	corpus, err := release.CorpusName(id)
	if err != nil {
		return "", shard.PlanResult{}, err
	}

	result, err := shard.Plan(ctx, shard.PlanOptions{
		Table:   table,
		Dir:     dir,
		Corpus:  corpus,
		OutDir:  path.Join(id, shard.PlanDir(table, depth)),
		BuildID: id,
		Depth:   depth,
	})
	return id, result, err
}

// manifestName is the name inside dir of the manifest run writes for
// build id, or the published build when id is empty. It takes no lock
// and does not look for the manifest: a name printed before a publish
// finishes, or before run, names a plan that may not exist yet.
func manifestName(dir, id string, table shard.Table, depth int) (string, error) {
	id, err := resolveID(dir, id)
	if err != nil {
		return "", err
	}
	if _, err := release.CorpusName(id); err != nil {
		return "", err
	}
	return path.Join(id, shard.PlanDir(table, depth), shard.ManifestFile), nil
}

// resolveID is id, or the build LATEST names in dir when id is empty.
func resolveID(dir, id string) (string, error) {
	if id != "" {
		return id, nil
	}
	id, _, err := release.Latest(dir)
	if err != nil {
		return "", fmt.Errorf("read the published build: %w", err)
	}
	return id, nil
}
