# instant-suggest

[![CI](https://github.com/Olsi-B/instant-suggest/actions/workflows/ci.yml/badge.svg)](https://github.com/Olsi-B/instant-suggest/actions/workflows/ci.yml)
![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-2ea44f)
![Container image: scratch](https://img.shields.io/badge/image-scratch-555)

**Search-as-you-type completions, ranked by popularity and served from memory.**

It covers the whole path: capturing search events, turning them into scores,
checking and publishing the result, and serving it from memory, on one machine
or sharded behind a router. It is written in Go with the standard library only.

```console
$ curl 'localhost:8080/v1/suggest?q=sun&k=3'
{"prefix":"sun","results":[{"query":"sunglasses","score":3},{"query":"sunrise time","score":2},{"query":"sunflower","score":1}]}
```

## The idea

**Do the ranking once, at build time.**

Queries go into a radix tree, and every node stores its ten best completions in
order. A request walks to a node and copies its list, so a prefix with a million
matches costs about the same as a prefix with one. Nothing on that path scans,
sorts, locks or touches the disk.

## Numbers

Measured on an Apple M4 Pro with 5 million synthetic queries. That dataset is
not in the repo, and the in-process benchmarks skip any build of fewer than
100,000 queries, the quick start's included.

| In process | Time |
| --- | --- |
| Look up the top 10 for a prefix, however many queries match | 144–197 ns |
| Handle a whole HTTP request, JSON included | 1.0–2.4 µs |

| Over HTTP at 10,000 requests/s | p50 | p95 | p99 |
| --- | --- | --- | --- |
| One server holding everything | 43 µs | 63 µs | 147 µs |
| Router and six shards | 96 µs | 177 µs | 478 µs |

| Startup | Load time | Memory (RSS) |
| --- | --- | --- |
| One server holding everything | 6.5 s | 2.1 GiB |
| Each of six shards | 1.2–1.3 s | 360–410 MiB |

The HTTP figures come from 8-second runs with the load generator and all servers
on the same machine, so they include no real network. No request failed. For the
1,954 sampled prefixes, the router's answers were identical to the single
server's.

## Architecture

```mermaid
flowchart TB
    client(["Client"])

    subgraph serve ["Serving: read-only, in memory"]
        router["instant-router<br/>answers short prefixes"]
        shards["instant-suggest<br/>one per key range"]
        router -->|"longer prefixes"| shards
    end

    subgraph capture ["Capture: always on"]
        events["instant-events"]
        files[("hourly event files")]
        events --> files
    end

    subgraph build ["Offline build"]
        rollup["build-popularity rollup<br/>one day of events"]
        score["build-popularity build<br/>decayed popularity scores"]
        gate{{"build-popularity publish<br/>release gate"}}
        plan["shard-corpus<br/>shard plan"]
        rollup --> score --> gate --> plan
    end

    builds[("Published builds<br/>one immutable<br/>directory per build")]

    client -->|"GET /v1/suggest"| router
    client -->|"POST /v1/events"| events
    files --> rollup
    gate -->|"corpus"| builds
    plan -->|"manifest, short-prefix table"| builds
    router -.-> builds
    shards -.->|"read once at startup"| builds
```

Serving shares nothing with the other two parts but the directory of published
builds, so neither a slow build nor busy event capture can slow down a
suggestion. Without shards, one `instant-suggest` serves a whole build and
needs no router.

| Binary | Job |
| --- | --- |
| `instant-suggest` | Serves completions for a whole build or for one shard of it |
| `instant-router` | Fronts the shards and answers the shortest prefixes itself |
| `instant-events` | Accepts search and click events and writes hourly files |
| `build-popularity` | Rolls up events, scores them, and publishes or prunes builds |
| `shard-corpus` | Works out which part of a build each shard reads |

## Design decisions

- **Shard by key range, not by hash.** All completions of a prefix stay together,
  so a shard ranks them exactly and a lookup goes to at most one shard.
- **The router answers the shortest prefixes.** Those can span shards, so their
  answers are computed at build time. No request fans out.
- **Shards are byte ranges of one file.** A published build is sorted, so moving a
  boundary writes a small new manifest and copies no data.
- **Strict at startup, forgiving at request time.** A shard refuses to start on
  data outside its range. If it goes down later, its prefixes get an empty list
  instead of an error.
- **Every build passes a gate.** A malformed or incomplete build is rejected, and
  the current one stays published.
- **Drop events rather than block clients.** Capture uses a bounded queue and
  counts what it drops.

[docs/DESIGN.md](docs/DESIGN.md) explains how each part works, the alternatives,
and what happens when something fails.

## Quick start

You need Go 1.27 and `make`. This captures a few searches, builds an index from
them and serves it:

```sh
make build

# 1. Capture some searches. Stopping the server completes the current file.
./instant-events & sleep 1
curl localhost:8081/v1/events -d '{"events":[
  {"type":"search","q":"sunglasses"},
  {"type":"search","q":"sunglasses"},
  {"type":"search","q":"sunglasses"},
  {"type":"search","q":"sunrise time"},
  {"type":"search","q":"sunrise time"},
  {"type":"search","q":"sunflower"}]}'
kill $! && wait $!

# 2. Roll up, score, publish and plan the shards.
make corpus

# 3. Serve the published build, then try it from another terminal:
#    curl 'localhost:8080/v1/suggest?q=sun&k=3'
./instant-suggest -builds _build/builds -build "$(cat _build/builds/LATEST)"
```

### Run it sharded

[`compose.yaml`](compose.yaml) starts six shards, the router and event capture on
the build from step 2:

```sh
MANIFEST=$(make -s manifest) podman compose up -d
curl 'localhost:18080/v1/suggest?q=sun'
```

The router listens on 18080 and event capture on 18081. `.env.example` lists the
settings you can change.

## API

| Endpoint | Served by | Notes |
| --- | --- | --- |
| `GET /v1/suggest?q=<prefix>&k=<n>` | server, router | `k` defaults to 5 and is capped at 10 |
| `POST /v1/events` | events | 1–64 events, each a `search` or a `click`; returns `202` |
| `GET /readyz` | server, router | Reports the build, table version and shard being served |
| `GET /healthz` | all three | Liveness |

Every binary documents its flags with `-h`. The three servers also take
`-debug-addr`, which serves pprof and runtime counters on a separate port and is
off by default.

## Development

```sh
make check   # format, vet, lint, race-enabled tests, vulnerability scan
make test    # only the tests
```

`make check` needs `goimports`, `golangci-lint` and `govulncheck`, and tells you
how to install any that are missing. CI runs vet, lint, the race-enabled
tests on Linux and macOS, and the vulnerability scan for every push to `main`
and every pull request, and again every week.

There is more test code than production code. The central test is a fuzz target
that compares the tree's cached rankings with a brute-force scan and sort. Others
feed malformed input to the event decoder and the build file readers.

```text
cmd/                 the five binaries
internal/index       radix tree with a ranking cached at every node
internal/suggest     query normalization and lookup
internal/httpapi     HTTP handlers and server lifecycle
internal/router      routing and degradation when a shard is down
internal/shard       boundary table, manifest and shard planning
internal/capture     non-blocking event writer
internal/rollup      daily aggregation of events, larger than memory
internal/rank        decayed scores
internal/release     release gate, publishing and pruning
```

## Limits

- **New data needs a restart.** Servers read a build once, at startup, so
  suggestions are only as fresh as the last build and restart.
- **Prefixes match exactly.** There is no typo tolerance or personalization.
- **Not ready for real users' searches.** There is no blocklist and no minimum
  number of distinct users per query, so a private search could become a
  suggestion. Both should come first.

## Supported platforms

Linux and macOS. The container images are Linux only.

Windows is not supported. The three servers (`instant-suggest`,
`instant-router` and `instant-events`) do not compile there, because their
diagnostics use `getrusage`. The offline tools (`build-popularity` and
`shard-corpus`) compile, but `publish`, `prune` and shard planning fail
because they lock the builds directory with `flock`.

## License

[MIT](LICENSE)
