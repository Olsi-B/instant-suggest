# Design

How instant-suggest works and why it is built this way. The
[README](../README.md) covers running it.

## Overview

The system has two halves that share one directory and nothing else.

- **Serving** loads a published build at startup, keeps it in memory and never
  writes. This is `instant-suggest`, with `instant-router` in front of it when
  the index is sharded.
- **Building** turns search events into a new published build. This is
  `instant-events`, `build-popularity` and `shard-corpus`.

Published builds are never modified, so serving needs no locks, no leader and no
replication protocol. Replicas are simply processes started on the same build.

## The index

The index is a radix tree: a prefix tree in which a run of nodes with only one
child is stored as a single edge. Each node also keeps the ten best completions
below it, best first.

- **Insert** walks from the root to the query's place and offers the query to the
  list of every node on the way. All ranking happens here.
- **Lookup** walks to the prefix and copies that node's list. A prefix that ends
  partway along an edge gets the list of the node at the end of that edge.

What this costs:

- **Memory.** Every node carries a list. In the 5-million-query test build that
  comes to roughly 450 bytes per query.
- **A fixed maximum.** Nodes keep ten entries, so no request can ask for more.
- **No lowering of scores.** A query that dropped out of a full list is forgotten
  there and cannot come back when another score falls. New scores therefore mean
  a new tree, never an update to the live one.

Queries are trimmed and lowercased by one function, `suggest.Normalize`. The
index, the builds and the shard boundaries all use it, because a query that is
stored under one form and looked up under another is silently lost.

## Building

| Step | Command | Result |
| --- | --- | --- |
| Capture | `instant-events` | Hourly event files |
| Roll up | `build-popularity rollup` | One day's counts, sorted by query |
| Score | `build-popularity build` | One sorted file of queries and scores |
| Publish | `build-popularity publish` | An immutable build, checked by the gate |
| Plan | `shard-corpus` | Which bytes of the build each shard reads |

`make corpus` runs everything after capture.

### Capture

Handlers put events into a bounded queue, and a single goroutine writes them to
disk. A full queue drops the event and counts it: one lost event does not change
a ranking, but a slow disk must not slow down a client.

The server sets the time on each event, so clients cannot write into another day.
A file has the extension `.jsonl.open` until its hour is over, which keeps a
rollup from reading half a file.

### Rollup

A day of events may not fit in memory. Events are split by hash into partition
files, each partition is counted and sorted on its own, and the sorted results
are merged. Lines that are not valid events are skipped and counted.

Because every rollup is sorted, scoring can merge all the days in a single pass
while holding one row of each.

### Scoring

```text
score = Σ (searches + click_weight × clicks) × decay ^ age_in_days
```

By default the window is 14 days, the decay is 0.5 and clicks count for nothing.
Clicks on suggestions mostly reward what is already being suggested, so using
them is a deliberate choice.

The reference day is an input and defaults to the newest rollup. The clock is
never read, so the same rollups always produce the same scores.

### The gate

A build is published only if:

- every query is normalized, unique and in order;
- every score is finite and not negative;
- every first character in use in the current build is still in use, since a
  missing one usually means that part of the data is missing.

A rejected build changes nothing, and the current one stays published. A build's
ID is its date plus the start of its content hash, so publishing the same data
twice has no effect.

## Sharding

### Ranges

Each shard owns ranges of the alphabet, listed in
[`shards/table.json`](../shards/table.json). With a boundary at `cl`, `car` lives
on one shard and `cloud` on the next.

Ranges keep all completions of a prefix together, so a shard can rank them
exactly on its own. Hashing would spread the load more evenly, but it would
scatter those completions and force every request to ask every shard.

The table must cover every possible key, including digits, punctuation and
non-ASCII text, or it is refused.

### Short prefixes

The exception is a prefix shorter than the boundaries. With a boundary at `cl`,
the completions of `c` are on two shards. The planning step computes the answers
to all prefixes up to the length of the longest boundary, two bytes in the
current table, and the router serves them from memory. Every other prefix goes to
exactly one shard.

These are also the prefixes that match the most queries, and the router answers
them without a network call.

### One file, many readers

A published build is sorted, so each range is one continuous run of lines. The
plan records only where each run starts and how long it is. A shard seeks there
and reads its part.

The alternative was one file per shard. That means a second copy of every build,
rewritten whenever a boundary moves. Now a new table needs only a new plan.

### Changing the table

Tables are versioned. Shards send their version with every answer, and the router
rejects an answer from any version but its own, because that shard may hold
different ranges.

- **New scores, same table:** restart replicas one by one. Two builds may be live
  for a while, which is harmless.
- **New table:** start a complete new set of shards and a router beside the old
  one, then move traffic over.

## When something fails

| Failure | What happens |
| --- | --- |
| A shard is down or slow | The router gives up after 300 ms by default, returns an empty list and logs an error. Other prefixes are unaffected. |
| A shard is on another table version | Its answers are rejected and treated the same way. |
| A shard finds data outside its range while loading | It refuses to start. |
| A new build is bad | The gate rejects it and the current build stays. |
| A day's rollup is missing | The build fails if it was given that day with `-as-of`. |
| Two publishes run at once | The second fails immediately and changes nothing. |
| Event capture crashes | About one second of events is lost by default. The next start under the same name finishes the open file. |

## Not built yet

- **Swapping builds without a restart.** The index is already immutable, so this
  means loading the new tree beside the old one and switching a pointer.
- **Privacy and safety filters.** A minimum number of distinct users per query and
  a blocklist are needed before real searches are shown to other people.
- **A ranking check in the gate.** It catches malformed builds, but not
  well-formed builds that rank badly. A useful threshold needs real traffic.
- **Trending queries.** Scores are daily, so a sudden spike shows up only in the
  next build.
