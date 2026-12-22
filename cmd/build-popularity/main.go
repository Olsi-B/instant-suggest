// Command build-popularity is the offline build that turns daily
// rollups of search and click activity into the popularity corpus the
// index is ranked by. Nothing here is on the serving path.
//
// It has five subcommands. rollup aggregates one UTC day of raw search
// and click events into that day's rollup, replacing any rollup the day
// already has:
//
//	build-popularity rollup -events events/2026-11-16 -day 2026-11-16 -out _build/rollups
//
// Events are bucketed by the hour their writer saw, so a few from just
// before midnight can sit in the next day's first hour. Passing that
// hour too (-events events/2026-11-17/00) counts them; events outside
// -day are skipped either way.
//
// import derives rollups from the per-day counts popularity corpora
// carry, so corpora built elsewhere, or before any events were
// captured, can be scored and published like captured activity:
//
//	build-popularity import -data corpora -out _build/rollups
//
// build scores the rollups inside a window of days, decaying each day
// by its age, and writes one popularity corpus:
//
//	build-popularity build -rollups _build/rollups -out _build/popularity.jsonl
//
// A scheduled build should pass the day it expects with -as-of: the
// build then fails if that day's rollup is missing, rather than quietly
// building from the days before it.
//
// The output is a corpus like any other, which instant-suggest can
// serve with -data. Once published, shard-corpus plans its shards and
// the servers read it from the builds directory.
//
// publish is the gate in front of serving. It validates a built corpus,
// compares it with the build currently published in a builds directory,
// and only if it passes makes it the published one; a rejected build
// leaves the previous one published and exits non-zero:
//
//	build-popularity publish -corpus _build/popularity.jsonl -builds _build/builds
//
// prune deletes all but the -keep newest builds, always sparing the
// published one. It is a step of its own, never part of a publish,
// because a deployment pinned to an older build reads it from the
// builds directory at every restart; prune only once nothing still
// serves the builds it would remove:
//
//	build-popularity prune -builds _build/builds -keep 3
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"instant-suggest/internal/event"
	"instant-suggest/internal/jsonlfile"
	"instant-suggest/internal/popularity"
	"instant-suggest/internal/rank"
	"instant-suggest/internal/release"
	"instant-suggest/internal/rollup"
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

const usage = `usage: build-popularity <command> [flags]

commands:
  rollup   aggregate one day of raw search and click events into its rollup
  import   derive daily rollups from the "days" counts in popularity corpora
  build    score rollups into a popularity corpus
  publish  check a built corpus against the published one and publish it if it passes
  prune    delete all but the newest published builds

Run build-popularity <command> -h for a command's flags.
`

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	// Every command writes by temp file and rename, so Ctrl-C should
	// reach them rather than kill the process: the temp file is removed
	// on the way out and the previous output stays in place.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	var code int
	switch os.Args[1] {
	case "rollup":
		code = runRollup(ctx, logger, os.Args[2:])
	case "import":
		code = runImport(ctx, logger, os.Args[2:])
	case "build":
		code = runBuild(ctx, logger, os.Args[2:])
	case "publish":
		code = runPublish(ctx, logger, os.Args[2:])
	case "prune":
		code = runPrune(ctx, logger, os.Args[2:])
	case "-h", "-help", "--help", "help":
		if _, err := fmt.Fprint(os.Stdout, usage); err != nil {
			fmt.Fprintf(os.Stderr, "write usage: %v\n", err)
			code = 1
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		code = 2
	}
	// os.Exit skips deferred calls, so the signal handler is released
	// here instead.
	stop()
	os.Exit(code)
}

// parseFlags parses args into fs and returns the exit code to stop
// with, or -1 to carry on.
func parseFlags(fs *flag.FlagSet, args []string) int {
	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		// The flag set has already printed the problem and its usage.
		return 2
	case fs.NArg() > 0:
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	return -1
}

// expand resolves each path to the .jsonl files it names: the file
// itself, or every one directly inside a directory.
func expand(paths []string) ([]string, error) {
	var files []string
	for _, path := range paths {
		found, err := popularity.Files(path)
		if err != nil {
			return nil, err
		}
		files = append(files, found...)
	}
	return files, nil
}

func runRollup(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("rollup", flag.ContinueOnError)
	var events pathList
	fs.Var(&events, "events", "event file, or a directory searched at any depth for .jsonl files; repeat for several (required)")
	dayFlag := fs.String("day", "", "UTC day to roll up, YYYY-MM-DD (required)")
	out := fs.String("out", "", "directory to write <day>.jsonl into (required)")
	partitions := fs.Int("partitions", rollup.DefaultPartitions, "spill files the events are hashed into; more of them means less memory per partition")
	workers := fs.Int("workers", 0, "partitions aggregated at once (default GOMAXPROCS, capped at -partitions)")
	spillDir := fs.String("spill-dir", "", "existing directory to spill under (default -out)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if len(events) == 0 || *dayFlag == "" || *out == "" {
		logger.Error("-events, -day and -out are required")
		return 2
	}
	day, err := time.Parse(time.DateOnly, *dayFlag)
	if err != nil {
		logger.Error("parsing -day", slog.String("day", *dayFlag), slog.Any("error", err))
		return 2
	}

	opts := rollup.EventOptions{
		Day:        day,
		Partitions: *partitions,
		Workers:    *workers,
		SpillDir:   *spillDir,
	}
	// Checked before any work, so a misconfigured run is a usage error a
	// scheduler will not retry.
	if err := opts.Validate(); err != nil {
		logger.Error("invalid -partitions or -workers", slog.Any("error", err))
		return 2
	}

	var files []string
	for _, path := range events {
		found, err := event.Files(path)
		// An empty directory is a day nothing was captured, which rolls
		// up to an empty rollup; a missing path is still an error.
		if errors.Is(err, jsonlfile.ErrNoFiles) {
			continue
		}
		if err != nil {
			logger.Error("finding event files", slog.Any("error", err))
			return 1
		}
		files = append(files, found...)
	}

	start := time.Now()
	stats, err := rollup.FromEvents(ctx, files, *out, opts)
	attrs := []any{
		slog.String("day", *dayFlag),
		slog.Int("files", stats.Files),
		slog.Int("workers", stats.Workers),
		slog.Int64("events", stats.Events),
		slog.Int64("other_day", stats.OtherDay),
	}
	var invalid int64
	if len(stats.Invalid) > 0 {
		reasons := make([]any, 0, len(stats.Invalid))
		for _, reason := range slices.Sorted(maps.Keys(stats.Invalid)) {
			invalid += stats.Invalid[reason]
			reasons = append(reasons, slog.Group(string(reason),
				slog.Int64("count", stats.Invalid[reason]),
				slog.String("first", stats.FirstInvalid[reason]),
			))
		}
		attrs = append(attrs, slog.Group("invalid", reasons...))
	}
	// Leftover spill files cost disk, not correctness, whichever way the
	// rollup went.
	if stats.CleanupErr != nil {
		logger.Warn("spill directory not removed; it is safe to delete", slog.Any("error", stats.CleanupErr))
	}
	if errors.Is(err, rollup.ErrUnsynced) {
		attrs = append(attrs, slog.String("path", stats.Path), slog.Any("error", err))
		logger.Error("rollup replaced but may not survive a crash; rerun to be sure", attrs...)
		return 1
	}
	if err != nil {
		attrs = append(attrs, slog.Any("error", err))
		logger.Error("rolling up events; any rollup the day had is unchanged", attrs...)
		return 1
	}

	attrs = append(attrs,
		slog.String("path", stats.Path),
		slog.Int("rows", stats.Rows),
		slog.String("elapsed", time.Since(start).String()),
	)
	switch {
	case stats.Events == 0:
		// Not an error, so a quiet day still has a rollup, but it is
		// also what the wrong -events or -day looks like.
		logger.Warn("no valid events on the day; wrote an empty rollup", attrs...)
	case invalid > 0:
		// Rejected lines are skipped rather than fatal, so they are the
		// one sign of a writer emitting a bad format.
		logger.Warn("rolled up events, skipping invalid lines", attrs...)
	default:
		logger.Info("rolled up events", attrs...)
	}
	return 0
}

func runImport(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	var data pathList
	fs.Var(&data, "data", "popularity corpus, or a directory of them, to import; repeat for several (required)")
	out := fs.String("out", "", "directory to write one rollup per day into (required)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if len(data) == 0 {
		logger.Error("-data is required")
		return 2
	}
	if *out == "" {
		logger.Error("-out is required")
		return 2
	}

	corpora, err := expand(data)
	if err != nil {
		logger.Error("finding corpora", slog.Any("error", err))
		return 1
	}

	start := time.Now()
	imported, err := rollup.FromCorpus(ctx, corpora, *out)
	if err != nil {
		logger.Error("importing rollups", slog.Any("error", err))
		return 1
	}

	rows := 0
	for _, i := range imported {
		rows += i.Rows
		logger.Debug("wrote rollup",
			slog.String("day", i.Day.Format(time.DateOnly)),
			slog.String("path", i.Path),
			slog.Int("rows", i.Rows),
		)
	}
	logger.Info("imported rollups",
		slog.Int("corpora", len(corpora)),
		slog.String("out", *out),
		slog.Int("days", len(imported)),
		slog.Int("rows", rows),
		slog.String("elapsed", time.Since(start).String()),
	)
	return 0
}

func runBuild(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	var rollups pathList
	fs.Var(&rollups, "rollups", "rollup file, or a directory of them, to score from; repeat for several (required)")
	out := fs.String("out", "", "popularity corpus to write (required)")
	asOf := fs.String("as-of", "", "day to score for, YYYY-MM-DD; its rollup must be among -rollups (default the newest rollup's day)")
	window := fs.Int("window", rank.DefaultWindow, "days, ending with -as-of, that contribute")
	decay := fs.Float64("decay", rank.DefaultDecayPerDay, "factor a day's activity is multiplied by per day of age, in (0, 1]")
	clickWeight := fs.Float64("click-weight", 0, "what one click counts for relative to one search")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *out == "" || len(rollups) == 0 {
		logger.Error("-rollups and -out are required")
		return 2
	}

	opts := rank.Options{
		Window:      *window,
		DecayPerDay: *decay,
		ClickWeight: *clickWeight,
	}
	if *asOf != "" {
		day, err := time.Parse(time.DateOnly, *asOf)
		if err != nil {
			logger.Error("parsing -as-of", slog.String("as_of", *asOf), slog.Any("error", err))
			return 2
		}
		opts.AsOf = day
	}

	files, err := expand(rollups)
	if err != nil {
		logger.Error("finding rollups", slog.Any("error", err))
		return 1
	}
	opts.Rollups = files

	start := time.Now()
	result, err := rank.Build(ctx, *out, opts)
	if err != nil {
		logger.Error("building popularity corpus", slog.Any("error", err))
		return 1
	}

	days := make([]string, len(result.Days))
	for i, d := range result.Days {
		days[i] = d.Format(time.DateOnly)
	}
	logger.Info("built popularity corpus",
		slog.String("out", *out),
		slog.String("as_of", result.AsOf.Format(time.DateOnly)),
		slog.Any("days", days),
		slog.Int("skipped_rollups", len(result.Skipped)),
		slog.Int("entries", result.Entries),
		slog.Int("dropped", result.Dropped),
		slog.String("elapsed", time.Since(start).String()),
	)
	return 0
}

// defaultKeep is prune's default -keep: the published build and two to
// roll back to. Each build is a whole corpus on disk.
const defaultKeep = 3

func runPublish(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	corpus := fs.String("corpus", "", "built popularity corpus to publish (required)")
	builds := fs.String("builds", "", "directory of published builds and their LATEST pointer (required)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *corpus == "" || *builds == "" {
		logger.Error("-corpus and -builds are required")
		return 2
	}

	start := time.Now()
	report, err := release.Publish(ctx, *corpus, *builds)
	if errors.Is(err, release.ErrLocked) {
		logger.Error("another publish is running against -builds; nothing was changed",
			slog.String("builds", *builds), slog.String("corpus", *corpus), slog.Any("error", err))
		return 1
	}
	if err != nil && !errors.Is(err, release.ErrRejected) {
		logger.Error("publishing build", slog.String("corpus", *corpus), slog.Any("error", err))
		return 1
	}
	attrs := reportAttrs(report)
	attrs = append(attrs, slog.String("corpus", *corpus), slog.String("elapsed", time.Since(start).String()))
	if err != nil {
		failures := make([]any, 0, len(report.Failures))
		for _, f := range report.Failures {
			failures = append(failures, slog.String(string(f.Check), f.Detail))
		}
		// err is ErrRejected, possibly joined with a failure to remove
		// the rejected copy, which only shows up here.
		attrs = append(attrs, slog.Group("failures", failures...), slog.Any("error", err))
		logger.Error("build rejected; the published build is unchanged", attrs...)
		return 1
	}

	switch {
	case report.Unchanged:
		logger.Info("build is already the published one", attrs...)
	case report.Entries == 0:
		// Allowed so a day without events still publishes a build to
		// serve, but every request against it gets no completions.
		logger.Warn("published an empty build; it serves no completions", attrs...)
	default:
		logger.Info("published build", attrs...)
	}
	return 0
}

func runPrune(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	builds := fs.String("builds", "", "directory of published builds and their LATEST pointer (required)")
	keep := fs.Int("keep", defaultKeep, "builds to keep, the published one included; at least 1")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *builds == "" {
		logger.Error("-builds is required")
		return 2
	}
	if *keep < 1 {
		logger.Error("-keep must be at least 1: the published build is always kept", slog.Int("keep", *keep))
		return 2
	}

	removed, err := release.Prune(ctx, *builds, *keep)
	// removed holds what went before a failure too, so it is logged
	// either way.
	attrs := []any{slog.String("builds", *builds), slog.Int("keep", *keep), slog.Any("pruned", removed)}
	if errors.Is(err, release.ErrLocked) {
		attrs = append(attrs, slog.Any("error", err))
		logger.Error("a publish or prune is running against -builds; nothing was removed", attrs...)
		return 1
	}
	if err != nil {
		attrs = append(attrs, slog.Any("error", err))
		logger.Error("pruning builds", attrs...)
		return 1
	}
	logger.Info("pruned builds", attrs...)
	return 0
}

// reportAttrs renders what a publish found as log attributes.
func reportAttrs(r release.Report) []any {
	attrs := []any{slog.String("build_id", r.BuildID), slog.Int("entries", r.Entries)}
	if c := r.Previous; c != nil {
		attrs = append(attrs, slog.Group("previous",
			slog.String("build_id", c.PreviousID),
			slog.Int("entries", c.PreviousEntries),
			slog.Float64("count_change", c.CountChange),
			slog.Any("vanished", c.Vanished),
		))
	}
	return attrs
}
