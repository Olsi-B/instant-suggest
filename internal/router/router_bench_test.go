package router

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"instant-suggest/internal/popularity"
	"instant-suggest/internal/shard"
	"instant-suggest/internal/suggest"
)

// benchCorpus gives the low shard more than suggest.MaxK completions of
// "car", so a shard hit carries a full body, and "sof" its usual one.
func benchCorpus() []popularity.Entry {
	entries := make([]popularity.Entry, 0, 2*suggest.MaxK+1)
	for i := range 2 * suggest.MaxK {
		entries = append(entries, popularity.Entry{Query: "car rental " + strconv.Itoa(i), Score: float64(1000 + i)})
	}
	return append(entries, popularity.Entry{Query: "sofa", Score: 7000})
}

// benchRouter routes to lo and hi over the client cmd/instant-router
// builds, so connection reuse matches production. The shards are real
// httpapi handlers on loopback, so what the benchmark leaves out is
// only the network between router and shard.
func benchRouter(b *testing.B, entries []popularity.Entry) (*Router, *bytes.Buffer) {
	b.Helper()

	lo, _ := shardServerFor(b, entries, "lo", table.Version)
	hi, _ := shardServerFor(b, entries, "hi", table.Version)

	client := &http.Client{
		Timeout: time.Second,
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: time.Second}).DialContext,
			MaxIdleConns:          256,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: time.Second,
		},
	}
	b.Cleanup(client.CloseIdleConnections)

	short := shard.NewShortPrefix(table.Depth(), suggest.MaxK)
	for _, e := range entries {
		short.Add(suggest.Normalize(e.Query), e.Score)
	}
	var logs bytes.Buffer
	r, err := New(Config{
		Manifest: manifest(),
		Short:    short,
		Shards:   map[shard.ID]string{"lo": lo.URL, "hi": hi.URL},
		Client:   client,
		Logger:   slog.New(slog.NewJSONHandler(&logs, nil)),
	})
	if err != nil {
		b.Fatalf("New() = %v, want no error", err)
	}
	return r, &logs
}

func BenchmarkRouterTopK(b *testing.B) {
	entries := benchCorpus()
	cases := map[string]struct {
		prefix string
		k      int
		want   int // completions a correct answer holds
	}{
		"short prefix":  {prefix: "s", k: suggest.MaxK, want: 1},
		"shard hit":     {prefix: "car", k: suggest.MaxK, want: suggest.MaxK},
		"shard hit k=1": {prefix: "car", k: 1, want: 1},
		"shard miss":    {prefix: "zzz", k: suggest.MaxK, want: 0},
	}

	for name, tc := range cases {
		b.Run(name, func(b *testing.B) {
			r, logs := benchRouter(b, entries)
			ctx := b.Context()
			if got := r.TopK(ctx, tc.prefix, tc.k); len(got) != tc.want {
				b.Fatalf("TopK(%q, %d) = %v, want %d completions", tc.prefix, tc.k, got, tc.want)
			}

			b.ReportAllocs()
			for b.Loop() {
				r.TopK(ctx, tc.prefix, tc.k)
			}
			b.StopTimer()
			if logs.Len() != 0 {
				b.Fatalf("routing logged during the benchmark, so the numbers include failures:\n%s", logs.String())
			}
		})
	}

	// Parallel is the shape the router runs in: many keystrokes in
	// flight, sharing the connection pool.
	b.Run("shard hit parallel", func(b *testing.B) {
		r, logs := benchRouter(b, entries)
		ctx := b.Context()
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if got := r.TopK(ctx, "car", suggest.MaxK); len(got) != suggest.MaxK {
					b.Errorf("TopK(car) = %d completions, want %d", len(got), suggest.MaxK)
				}
			}
		})
		if logs.Len() != 0 {
			b.Fatalf("routing logged during the benchmark, so the numbers include failures:\n%s", logs.String())
		}
	})
}

// BenchmarkDecodeShardResponse isolates the one step of ask that the
// full benchmark cannot separate from the hop: decoding a full-k body
// as ask does. Its share of BenchmarkRouterTopK/shard_hit is what a
// hand-rolled decoder or a byte passthrough could win back.
func BenchmarkDecodeShardResponse(b *testing.B) {
	lo, _ := shardServerFor(b, benchCorpus(), "lo", table.Version)
	req, err := http.NewRequestWithContext(b.Context(), http.MethodGet,
		lo.URL+"/v1/suggest?q=car&k="+strconv.Itoa(suggest.MaxK), nil)
	if err != nil {
		b.Fatal(err)
	}
	resp, err := lo.Client().Do(req)
	if err != nil {
		b.Fatalf("asking the shard: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	if closeErr := resp.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		b.Fatalf("reading the shard's body: %v", err)
	}

	var body struct {
		Results []suggest.Completion `json:"results"`
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		body.Results = nil
		if err := json.NewDecoder(io.LimitReader(bytes.NewReader(raw), maxBody)).Decode(&body); err != nil {
			b.Fatalf("decode: %v", err)
		}
	}
	if len(body.Results) != suggest.MaxK {
		b.Fatalf("decoded %d results, want %d", len(body.Results), suggest.MaxK)
	}
}
