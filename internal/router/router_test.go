package router

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"instant-suggest/internal/httpapi"
	"instant-suggest/internal/popularity"
	"instant-suggest/internal/shard"
	"instant-suggest/internal/suggest"
)

// table splits the alphabet in two with a cut inside "s", so "s" itself
// spans shards and must come from the short-prefix table.
var table = shard.Table{
	Version: 7,
	Ranges: []shard.Assignment{
		{Range: shard.Range{Lo: "", Hi: "sn"}, Shard: "lo"},
		{Range: shard.Range{Lo: "sn", Hi: ""}, Shard: "hi"},
	},
}

var corpus = []popularity.Entry{
	{Query: "car rental", Score: 98213},
	{Query: "cardigan", Score: 74110},
	{Query: "smoke", Score: 5000},
	{Query: "snow", Score: 6000},
	{Query: "sofa", Score: 7000},
}

// manifest returns a manifest over table with placeholder spans; the
// router never reads the corpus.
func manifest() *shard.Manifest {
	return &shard.Manifest{
		BuildID: "b1",
		Table:   table,
		Corpus:  "b1/popularity.jsonl",
		Parts: map[shard.ID]shard.Part{
			"lo": {Spans: []shard.Span{{Offset: 100, Length: 50}}, Entries: 2},
			"hi": {Spans: []shard.Span{{Offset: 150, Length: 50}}, Entries: 3},
		},
		ShortPrefix: "b1/shards-v1/" + shard.ShortPrefixFile,
	}
}

// short builds the short-prefix table the split would have.
func short(depth int) *shard.ShortPrefix {
	p := shard.NewShortPrefix(depth, suggest.MaxK)
	for _, e := range corpus {
		p.Add(suggest.Normalize(e.Query), e.Score)
	}
	return p
}

// shardServer serves the entries of corpus the table gives id, exactly
// as a shard process would, and counts the requests it answers.
func shardServer(t testing.TB, id shard.ID, version int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	return shardServerFor(t, corpus, id, version)
}

func shardServerFor(t testing.TB, entries []popularity.Entry, id shard.ID, version int) (*httptest.Server, *atomic.Int64) {
	t.Helper()

	var own []popularity.Entry
	for _, e := range entries {
		if table.ShardFor(suggest.Normalize(e.Query)) == id {
			own = append(own, e)
		}
	}
	h := httpapi.New(suggest.New(own), slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)),
		httpapi.Identity{BuildID: "b1", TableVersion: version, Shard: string(id)})

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/suggest") {
			hits.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func newRouter(t testing.TB, shards map[shard.ID]string, logs *bytes.Buffer) *Router {
	t.Helper()

	client := &http.Client{Timeout: time.Second}
	t.Cleanup(client.CloseIdleConnections)
	r, err := New(Config{
		Manifest: manifest(),
		Short:    short(table.Depth()),
		Shards:   shards,
		Client:   client,
		Logger:   slog.New(slog.NewJSONHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("New() = %v, want no error", err)
	}
	return r
}

func TestRouterTopK(t *testing.T) {
	t.Parallel()

	lo, loHits := shardServer(t, "lo", table.Version)
	hi, hiHits := shardServer(t, "hi", table.Version)
	var logs bytes.Buffer
	r := newRouter(t, map[shard.ID]string{"lo": lo.URL, "hi": hi.URL}, &logs)

	whole := suggest.New(corpus)
	tests := map[string]struct {
		prefix    string
		k         int
		wantShard shard.ID // "" when the short-prefix table answers
	}{
		"routes to the low shard":          {prefix: "car", k: 5, wantShard: "lo"},
		"routes to the high shard":         {prefix: "sof", k: 5, wantShard: "hi"},
		"normalizes before routing":        {prefix: "  Snow ", k: 5, wantShard: "hi"},
		"a prefix at the cut":              {prefix: "sn", k: 5, wantShard: ""},
		"a prefix spanning shards":         {prefix: "s", k: 5, wantShard: ""},
		"a miss on a shard":                {prefix: "zzz", k: 5, wantShard: "hi"},
		"k is passed through":              {prefix: "car", k: 1, wantShard: "lo"},
		"non-positive k asks nothing":      {prefix: "car", k: 0, wantShard: ""},
		"a short prefix with no hits":      {prefix: "q", k: 5, wantShard: ""},
		"a long prefix with a short match": {prefix: "smoke", k: 5, wantShard: "lo"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// Sequential: the hit counters are shared.
			before := map[shard.ID]int64{"lo": loHits.Load(), "hi": hiHits.Load()}

			got := r.TopK(t.Context(), tc.prefix, tc.k)
			if want := whole.TopK(t.Context(), tc.prefix, tc.k); !slices.Equal(got, want) {
				t.Errorf("TopK(%q, %d) = %v, want %v", tc.prefix, tc.k, got, want)
			}

			for id, hits := range map[shard.ID]*atomic.Int64{"lo": loHits, "hi": hiHits} {
				asked := hits.Load() - before[id]
				wantAsked := int64(0)
				if id == tc.wantShard {
					wantAsked = 1
				}
				if asked != wantAsked {
					t.Errorf("TopK(%q, %d) asked shard %s %d times, want %d", tc.prefix, tc.k, id, asked, wantAsked)
				}
			}
		})
	}
	if logs.Len() != 0 {
		t.Errorf("healthy routing logged:\n%s", logs.String())
	}
}

func TestRouterDegradesWhenShardIsDown(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		shard   func(t *testing.T) string
		wantLog string
	}{
		"connection refused": {
			shard: func(t *testing.T) string {
				srv := httptest.NewServer(http.NotFoundHandler())
				srv.Close()
				return srv.URL
			},
			wantLog: "shard unavailable",
		},
		"non-200 status": {
			shard: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusServiceUnavailable)
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			},
			wantLog: "status 503",
		},
		"another table version": {
			shard: func(t *testing.T) string {
				srv, _ := shardServer(t, "lo", table.Version+1)
				return srv.URL
			},
			wantLog: "table version mismatch",
		},
		"unsharded process": {
			shard: func(t *testing.T) string {
				h := httpapi.New(suggest.New(corpus), slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)), httpapi.Identity{})
				srv := httptest.NewServer(h)
				t.Cleanup(srv.Close)
				return srv.URL
			},
			wantLog: "table version mismatch",
		},
		"malformed body": {
			shard: func(t *testing.T) string {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set(httpapi.HeaderTableVersion, "7")
					if _, err := w.Write([]byte(`{"results":[`)); err != nil {
						t.Errorf("writing body: %v", err)
					}
				}))
				t.Cleanup(srv.Close)
				return srv.URL
			},
			wantLog: "decode response",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hi, _ := shardServer(t, "hi", table.Version)
			var logs bytes.Buffer
			r := newRouter(t, map[shard.ID]string{"lo": tc.shard(t), "hi": hi.URL}, &logs)

			if got := r.TopK(t.Context(), "car", 5); got != nil {
				t.Errorf("TopK(car) with the shard down = %v, want nil", got)
			}
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("log does not mention %q:\n%s", tc.wantLog, logs.String())
			}
			// The other shard is unaffected.
			if got := r.TopK(t.Context(), "sof", 5); len(got) == 0 {
				t.Errorf("TopK(sof) = %v, want the high shard's answer", got)
			}
		})
	}
}

func TestRouterHonoursContext(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	hi, _ := shardServer(t, "hi", table.Version)

	var logs bytes.Buffer
	r := newRouter(t, map[shard.ID]string{"lo": slow.URL, "hi": hi.URL}, &logs)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan []suggest.Completion, 1)
	go func() { done <- r.TopK(ctx, "car", 5) }()
	cancel()

	select {
	case got := <-done:
		if got != nil {
			t.Errorf("TopK with a cancelled context = %v, want nil", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TopK did not return after its context was cancelled")
	}
	if strings.Contains(logs.String(), "shard unavailable") {
		t.Errorf("a cancelled request was blamed on the shard:\n%s", logs.String())
	}
}

func TestNewErrors(t *testing.T) {
	t.Parallel()

	ok := Config{
		Manifest: manifest(),
		Short:    short(table.Depth()),
		Shards:   map[shard.ID]string{"lo": "http://lo:8080", "hi": "http://hi:8080"},
		Client:   &http.Client{Timeout: time.Second},
		Logger:   slog.New(slog.NewTextHandler(bytes.NewBuffer(nil), nil)),
	}

	tests := map[string]struct {
		change  func(c *Config)
		wantErr string
	}{
		"no manifest":           {change: func(c *Config) { c.Manifest = nil }, wantErr: "no manifest"},
		"no short-prefix table": {change: func(c *Config) { c.Short = nil }, wantErr: "no short-prefix"},
		"no client":             {change: func(c *Config) { c.Client = nil }, wantErr: "no http client"},
		"no logger":             {change: func(c *Config) { c.Logger = nil }, wantErr: "no logger"},
		"invalid manifest":      {change: func(c *Config) { c.Manifest.BuildID = "" }, wantErr: "manifest"},
		"short table too shallow": {
			change:  func(c *Config) { c.Short = short(table.Depth() - 1) },
			wantErr: "less than the boundary table",
		},
		"shard without address": {
			change:  func(c *Config) { c.Shards = map[shard.ID]string{"lo": "http://lo:8080"} },
			wantErr: "shard hi has no address",
		},
		"relative shard url": {
			change:  func(c *Config) { c.Shards["lo"] = "lo:8080" },
			wantErr: "not an absolute URL",
		},
		"unparsable shard url": {
			change:  func(c *Config) { c.Shards["lo"] = "http://[::1" },
			wantErr: "address",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cfg := ok
			cfg.Manifest = manifest()
			cfg.Shards = map[shard.ID]string{"lo": "http://lo:8080", "hi": "http://hi:8080"}
			tc.change(&cfg)
			_, err := New(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("New() error = %v, want one containing %q", err, tc.wantErr)
			}
		})
	}

	if _, err := New(ok); err != nil {
		t.Errorf("New(ok) = %v, want no error", err)
	}
}
