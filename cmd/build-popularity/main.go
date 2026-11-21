// Command build-popularity is the offline build that turns daily
// rollups of search and click activity into the popularity corpus the
// index is ranked by. Nothing here is on the serving path.
//
// It has three subcommands. import derives rollups from the per-day
// counts the generated corpora in _data carry, which is how the build
// is exercised before real activity exists:
//
//	build-popularity import -data _data -out _build/rollups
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
// The output is a corpus like any other: instant-suggest serves it with
// -data, and shard-corpus splits it with -data.
//
// publish is the gate in front of serving. It validates a built corpus,
// compares it with the build currently published in a builds directory,
// and only if it passes makes it the published one; a rejected build
// leaves the previous one published and exits non-zero. After a
// successful publish it deletes all but the -keep newest builds,
// always sparing the published one:
//
//	build-popularity publish -corpus _build/popularity.jsonl -builds _build/builds
//
// The images are built from the corpus LATEST names (see Containerfile).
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
  import   derive daily rollups from the "days" counts in popularity corpora
  build    score rollups into a popularity corpus
  publish  check a built corpus against the published one and publish it if it passes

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
	case "import":
		code = runImport(ctx, logger, os.Args[2:])
	case "build":
		code = runBuild(ctx, logger, os.Args[2:])
	case "publish":
		code = runPublish(ctx, logger, os.Args[2:])
	case "-h", "-help", "--help", "help":
		fmt.Fprint(os.Stdout, usage)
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

func runImport(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	var data pathList
	fs.Var(&data, "data", "popularity corpus, or a directory of them, to import; repeat for several (default _data)")
	out := fs.String("out", "", "directory to write one rollup per day into (required)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *out == "" {
		logger.Error("-out is required")
		return 2
	}
	if len(data) == 0 {
		data = pathList{"_data"}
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

// defaultKeep is publish's default -keep: the published build and two
// to roll back to. Each build is a whole corpus, and the image build
// sends every kept one as context, so keeping more costs on both.
const defaultKeep = 3

func runPublish(ctx context.Context, logger *slog.Logger, args []string) int {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	corpus := fs.String("corpus", "", "built popularity corpus to publish (required)")
	builds := fs.String("builds", "", "directory of published builds and their LATEST pointer (required)")
	maxCountChange := fs.Float64("max-count-change", release.DefaultMaxCountChange, "largest relative change in entry count allowed; 0 allows none")
	keep := fs.Int("keep", defaultKeep, "builds to keep after a successful publish, the published one included; 0 keeps every build")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if *corpus == "" || *builds == "" {
		logger.Error("-corpus and -builds are required")
		return 2
	}
	if *keep < 0 {
		logger.Error("-keep is negative", slog.Int("keep", *keep))
		return 2
	}

	start := time.Now()
	report, err := release.Publish(ctx, *corpus, *builds, release.Thresholds{MaxCountChange: *maxCountChange})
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

	// Pruning runs only once the build is published, so a rejected or
	// failed publish never costs a rollback target. Its outcome goes on
	// the same log line, which stays the one record of the run.
	if *keep > 0 {
		removed, err := release.Prune(ctx, *builds, *keep)
		attrs = append(attrs, slog.Any("pruned", removed))
		if err != nil {
			attrs = append(attrs, slog.Any("error", err))
			logger.Error("published build, but pruning old builds failed", attrs...)
			return 1
		}
	}
	if report.Unchanged {
		logger.Info("build is already the published one", attrs...)
	} else {
		logger.Info("published build", attrs...)
	}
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
