package shard

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/suggest"
)

// cancelEvery is how many lines pass between checks for cancellation:
// often enough to stop promptly, rare enough not to show up next to the
// work it guards.
const cancelEvery = 4096

// shardFile is the name of the popularity file written in each shard's
// directory.
const shardFile = "popularity.jsonl"

// writeBuffer is how much output is batched per shard file before it
// reaches disk. Every line of the corpus goes to one of the files, so
// without it a split is a write syscall per entry.
const writeBuffer = 1 << 20

// SplitOptions configures Split. Table, Inputs and OutDir are required.
type SplitOptions struct {
	// Table is the boundary table to cut the corpus with. It is
	// validated before anything is written.
	Table Table

	// Inputs are the popularity files to split, read in order.
	Inputs []string

	// OutDir receives one directory per shard, the short-prefix table
	// and the manifest. It is created if missing; existing shard files
	// in it are overwritten.
	OutDir string

	// BuildID names the split in the manifest. Required.
	BuildID string

	// Depth is how long a prefix the short-prefix table answers. Zero
	// means the table's depth, or 1 if the table has only a single
	// range, so single characters are always served without a shard
	// round trip.
	Depth int

	// K is how many completions the short-prefix table keeps per
	// prefix. Zero means suggest.MaxK.
	K int
}

// SplitResult reports what a Split did.
type SplitResult struct {
	// Entries is how many corpus entries were routed.
	Entries int
	// PerShard is how many each shard received.
	PerShard map[ID]int
	// Manifest is the path of the manifest written.
	Manifest string
}

// Split routes every entry of the input corpora to the shard owning its
// normalized key, writing one popularity file per shard under
// opts.OutDir, together with the short-prefix table and a manifest that
// ties them all to opts.BuildID.
//
// Lines are copied through byte for byte, so fields the index does not
// model survive. Duplicates across inputs land in the same shard file
// and keep the semantics the index gives them. The manifest is written
// last, so a run that fails or is cancelled leaves shard files that no
// manifest names.
func Split(ctx context.Context, opts SplitOptions) (SplitResult, error) {
	if err := opts.Table.Validate(); err != nil {
		return SplitResult{}, fmt.Errorf("boundary table: %w", err)
	}
	if len(opts.Inputs) == 0 {
		return SplitResult{}, errors.New("no input corpora")
	}
	if opts.OutDir == "" {
		return SplitResult{}, errors.New("no output directory")
	}
	if opts.BuildID == "" {
		return SplitResult{}, errors.New("no build id")
	}
	if opts.Depth == 0 {
		opts.Depth = max(opts.Table.Depth(), 1)
	}
	if opts.K == 0 {
		opts.K = suggest.MaxK
	}

	// The inputs describe one offline build, so the first header
	// stands for all of them, as it does when they are served.
	header, err := popularity.ReadHeader(opts.Inputs[0])
	if err != nil {
		return SplitResult{}, fmt.Errorf("read header of %s: %w", opts.Inputs[0], err)
	}
	if header.Format == "" {
		return SplitResult{}, fmt.Errorf("%s: corpus has no header line", opts.Inputs[0])
	}

	ids := opts.Table.Shards()
	outputs, err := openOutputs(opts.OutDir, ids, header)
	if err != nil {
		return SplitResult{}, err
	}

	short := NewShortPrefix(opts.Depth, opts.K)
	result := SplitResult{PerShard: make(map[ID]int, len(ids))}
	for _, path := range opts.Inputs {
		if err := route(ctx, path, opts.Table, outputs, short, &result); err != nil {
			// A dropped Close on a partial output is not a lost write
			// anyone wants; the routing error is the one to report.
			_ = outputs.close()
			return SplitResult{}, err
		}
	}
	if err := outputs.close(); err != nil {
		return SplitResult{}, err
	}

	if err := writeJSON(filepath.Join(opts.OutDir, ShortPrefixFile), short); err != nil {
		return SplitResult{}, fmt.Errorf("write short-prefix table: %w", err)
	}

	manifest := Manifest{
		BuildID:     opts.BuildID,
		GeneratedAt: header.GeneratedAt,
		Table:       opts.Table,
		Corpora:     make(map[ID]Files, len(ids)),
		ShortPrefix: ShortPrefixFile,
	}
	for _, id := range ids {
		manifest.Corpora[id] = Files{
			Files:   []string{filepath.ToSlash(filepath.Join(string(id), shardFile))},
			Entries: result.PerShard[id],
		}
	}
	result.Manifest = filepath.Join(opts.OutDir, ManifestFile)
	if err := writeJSON(result.Manifest, &manifest); err != nil {
		return SplitResult{}, fmt.Errorf("write manifest: %w", err)
	}
	return result, nil
}

// route copies the entries of one corpus to the shard files that own
// them and ranks each into the short-prefix table.
func route(ctx context.Context, path string, table Table, outputs outputs, short *ShortPrefix, result *SplitResult) error {
	lineNo := 0
	for line, err := range popularity.Lines(path) {
		if err != nil {
			return err
		}
		lineNo++
		if lineNo%cancelEvery == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		// One decode classifies the line and reads the two fields
		// routing needs; the line itself is what gets written.
		var probe struct {
			Format string  `json:"format"`
			Query  string  `json:"q"`
			Score  float64 `json:"score"`
		}
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			return fmt.Errorf("%s:%d: %w", path, lineNo, err)
		}
		if probe.Query == "" {
			if probe.Format != "" {
				continue // the header, already written to every output
			}
			return fmt.Errorf("%s:%d: entry has no %q field", path, lineNo, "q")
		}

		key := suggest.Normalize(probe.Query)
		id := table.ShardFor(key)
		if err := outputs[id].line(line); err != nil {
			return fmt.Errorf("write %s: %w", outputs[id].path, err)
		}
		short.Add(key, probe.Score)
		result.Entries++
		result.PerShard[id]++
	}
	return nil
}

// output is one shard's popularity file while it is being written.
type output struct {
	path string
	file *os.File
	buf  *bufio.Writer
}

// line writes one corpus line through unchanged.
func (o *output) line(s string) error {
	if _, err := o.buf.WriteString(s); err != nil {
		return err
	}
	return o.buf.WriteByte('\n')
}

type outputs map[ID]*output

// openOutputs creates every shard's directory and file under dir and
// writes the header to each. On failure, whatever was opened is closed
// again.
func openOutputs(dir string, ids []ID, header popularity.Header) (outputs, error) {
	outs := make(outputs, len(ids))
	for _, id := range ids {
		shardDir := filepath.Join(dir, string(id))
		if err := os.MkdirAll(shardDir, 0o755); err != nil {
			_ = outs.close() // the mkdir error is the one to report
			return nil, err
		}
		path := filepath.Join(shardDir, shardFile)
		f, err := os.Create(path)
		if err != nil {
			_ = outs.close() // as above
			return nil, err
		}
		o := &output{path: path, file: f, buf: bufio.NewWriterSize(f, writeBuffer)}
		outs[id] = o
		if err := json.NewEncoder(o.buf).Encode(header); err != nil {
			_ = outs.close() // as above
			return nil, fmt.Errorf("write header to %s: %w", path, err)
		}
	}
	return outs, nil
}

// close flushes and closes every output, reporting every failure: a
// dropped error on a writer's Close is a lost write.
func (o outputs) close() error {
	var errs []error
	for _, out := range o {
		if err := out.buf.Flush(); err != nil {
			errs = append(errs, fmt.Errorf("flush %s: %w", out.path, err))
		}
		if err := out.file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", out.path, err))
		}
	}
	return errors.Join(errs...)
}

// writeJSON writes v to path as indented JSON.
func writeJSON(path string, v any) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
