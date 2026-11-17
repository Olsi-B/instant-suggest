// Command shard-corpus splits popularity corpora along a boundary
// table: one popularity file per shard, the short-prefix table the
// router answers short prefixes from, and a manifest tying them to one
// build id. It runs offline, once per build; nothing here is on the
// serving path.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/shard"
)

// pathList collects a flag given more than once.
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
	var dataPaths pathList
	flag.Var(&dataPaths, "data", "JSONL popularity file, or a directory of them, to split; repeat for several (default _data)")
	tablePath := flag.String("table", "", "boundary table to cut the corpus with (required)")
	outDir := flag.String("out", "", "directory to write the shard files, short-prefix table and manifest into (required)")
	buildID := flag.String("build-id", "", "name of this build in the manifest (default the current UTC time)")
	depth := flag.Int("depth", 0, "longest prefix the short-prefix table answers (default the table's depth, at least 1)")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *tablePath == "" || *outDir == "" {
		logger.Error("-table and -out are required")
		os.Exit(2)
	}
	if len(dataPaths) == 0 {
		dataPaths = pathList{"_data"}
	}
	if *buildID == "" {
		*buildID = time.Now().UTC().Format("20060102T150405Z")
	}

	table, err := shard.ReadTable(*tablePath)
	if err != nil {
		logger.Error("reading boundary table", slog.Any("error", err))
		os.Exit(1)
	}
	var inputs []string
	for _, path := range dataPaths {
		found, err := popularity.Files(path)
		if err != nil {
			logger.Error("finding popularity files", slog.String("path", path), slog.Any("error", err))
			os.Exit(1)
		}
		inputs = append(inputs, found...)
	}

	// Ctrl-C should reach the split rather than kill the process, so it
	// stops between lines and the caller sees a manifest-less output.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	result, err := shard.Split(ctx, shard.SplitOptions{
		Table:   table,
		Inputs:  inputs,
		OutDir:  *outDir,
		BuildID: *buildID,
		Depth:   *depth,
	})
	if err != nil {
		logger.Error("splitting corpus", slog.Any("error", err))
		os.Exit(1)
	}

	perShard := make([]any, 0, 2*len(result.PerShard))
	for _, id := range table.Shards() {
		perShard = append(perShard, slog.Int(string(id), result.PerShard[id]))
	}
	logger.Info("split corpus",
		slog.String("manifest", result.Manifest),
		slog.String("build_id", *buildID),
		slog.Int("table_version", table.Version),
		slog.Int("entries", result.Entries),
		slog.Group("per_shard", perShard...),
		slog.String("elapsed", time.Since(start).String()),
	)
}
