// Package router answers prefix lookups for a sharded deployment. It
// serves the short prefixes that could span shards from the build's
// short-prefix table and forwards every other prefix to the one shard
// that owns it, so the hot path never fans out.
//
// The router holds no index. What it holds — the boundary table, the
// short-prefix table and the shard addresses — is fixed at
// construction, so lookups read it without locking.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"

	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/shard"
	"instant-suggest/internal/suggest"
)

// maxBody bounds what is read of a shard's answer. A response is at
// most suggest.MaxK completions, so anything near the bound is not a
// suggest response.
const maxBody = 64 << 10

// Config configures New. Every field is required.
type Config struct {
	// Manifest is the build being served. Its table decides which shard
	// owns a prefix, and its version is checked against every answer.
	Manifest *shard.Manifest

	// Short is the manifest's short-prefix table.
	Short *shard.ShortPrefix

	// Shards gives each shard's base URL, such as "http://shard-s0:8080".
	// Every shard in the manifest's table needs one.
	Shards map[shard.ID]string

	// Client makes the calls to shards. Its Timeout is the bound on one
	// attempt; set it to a fraction of the per-keystroke budget.
	Client *http.Client

	Logger *slog.Logger
}

// Router routes lookups to shards. It satisfies httpapi.Suggester.
type Router struct {
	table   shard.Table
	short   *shard.ShortPrefix
	buildID string
	// endpoints holds each shard's suggest URL.
	endpoints map[shard.ID]string
	client    *http.Client
	logger    *slog.Logger
}

// New validates cfg and returns a router over it.
func New(cfg Config) (*Router, error) {
	switch {
	case cfg.Manifest == nil:
		return nil, errors.New("no manifest")
	case cfg.Short == nil:
		return nil, errors.New("no short-prefix table")
	case cfg.Client == nil:
		return nil, errors.New("no http client")
	case cfg.Logger == nil:
		return nil, errors.New("no logger")
	}
	if err := cfg.Manifest.Validate(); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	// A prefix shorter than the table's depth may span shards, and only
	// the short-prefix table can answer it whole.
	if got, want := cfg.Short.Depth(), cfg.Manifest.Depth(); got < want {
		return nil, fmt.Errorf("short-prefix table depth %d is less than the boundary table's %d", got, want)
	}

	r := &Router{
		table:     cfg.Manifest.Table,
		short:     cfg.Short,
		buildID:   cfg.Manifest.BuildID,
		endpoints: make(map[shard.ID]string),
		client:    cfg.Client,
		logger:    cfg.Logger,
	}
	for _, id := range cfg.Manifest.Shards() {
		base, ok := cfg.Shards[id]
		if !ok {
			return nil, fmt.Errorf("shard %s has no address", id)
		}
		u, err := url.Parse(base)
		if err != nil {
			return nil, fmt.Errorf("shard %s address %q: %w", id, base, err)
		}
		if u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("shard %s address %q: not an absolute URL", id, base)
		}
		r.endpoints[id] = u.JoinPath("/v1/suggest").String()
	}
	return r, nil
}

// TopK returns the best k completions of prefix. Short prefixes are
// answered locally; the rest are asked of the owning shard. A shard
// that does not answer yields no completions rather than an error: a
// shorter suggestion list is an acceptable answer, a failed request is
// not. There is no retry — the keystroke budget does not allow a
// second attempt, and the next keystroke is one anyway.
func (r *Router) TopK(ctx context.Context, prefix string, k int) []suggest.Completion {
	if k <= 0 {
		return nil
	}
	key := suggest.Normalize(prefix)
	if results, ok := r.short.TopK(key, k); ok {
		return results
	}

	id := r.table.ShardFor(key)
	results, err := r.ask(ctx, r.endpoints[id], key, k)
	if err == nil {
		return results
	}
	if ctx.Err() != nil {
		// The client is gone; nothing to answer and no shard to blame.
		return nil
	}
	r.logger.ErrorContext(ctx, "shard unavailable, answering without it",
		slog.String("shard", string(id)),
		slog.Any("error", err),
	)
	return nil
}

// errTableVersion is the failure of an answer from a shard serving a
// different boundary table than the router routes by.
var errTableVersion = errors.New("table version mismatch")

// ask makes one suggest call and decodes its results.
func (r *Router) ask(ctx context.Context, endpoint, key string, k int) (_ []suggest.Completion, err error) {
	query := url.Values{"q": {key}, "k": {strconv.Itoa(k)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Drained so the connection goes back to the pool: a keystroke
		// must not pay for a new handshake to the shard.
		_, _ = io.Copy(io.Discard, resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	// A shard on another table may own a different range than the one
	// this router sent it, so its answer can be wrong. Refusing it turns
	// a botched rollout into a loud failure instead of misrouted hits.
	if got := resp.Header.Get(httpapi.HeaderTableVersion); got != strconv.Itoa(r.table.Version) {
		return nil, fmt.Errorf("%w: shard reports %q, router has %d", errTableVersion, got, r.table.Version)
	}

	var body struct {
		Results []suggest.Completion `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return body.Results, nil
}
