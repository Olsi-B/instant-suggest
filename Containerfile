# syntax=docker/dockerfile:1

# --- base stage --------------------------------------------------------
# Shared by dev and build: toolchain plus downloaded modules.
FROM docker.io/library/golang:1.27 AS base
WORKDIR /src

# Cache module resolution separately from the source tree.
COPY go.mod ./
RUN go mod download

# --- dev stage ---------------------------------------------------------
# Live-reload container: compose.dev.yaml bind-mounts the source tree in
# here, and air rebuilds + restarts the binary on every .go change, so
# nothing in this stage ever gets baked into an image. Pinned so a new
# air release can't change dev behaviour without a deliberate bump.
FROM base AS dev
RUN go install github.com/air-verse/air@v1.67.4
ENTRYPOINT ["air"]

# --- build stage -----------------------------------------------------------
FROM base AS build
# Only the source: the corpora under _data/ are hundreds of megabytes the
# compiler never reads. They enter in the split and runtime stages below.
COPY cmd/ cmd/
COPY internal/ internal/

# Static binaries so they run on a scratch base with no libc.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/instant-suggest ./cmd/instant-router ./cmd/shard-corpus

# --- split stage -----------------------------------------------------------
# Cuts the corpora along shards/table.json (docs/DESIGN.md 10.5.2) into
# one file per shard, the short-prefix table and the manifest. Done in
# the build rather than on the host so the shard set is configured by
# the table alone: adding a range needs no generated files checked in
# or kept around. The split is a ~3 s streaming pass, and the layer is
# cached until the corpora or the table change, so the shard and router
# images built from one context all share the same manifest.
FROM build AS split
COPY _data/*.jsonl _data/
COPY shards/table.json shards/table.json
RUN /out/shard-corpus -data _data -table shards/table.json -out /out/shards

# --- shard stage -----------------------------------------------------------
# One shard of a split build (docs/DESIGN.md 10.5): the server binary,
# the manifest, and only this shard's slice of the corpus. Build with
# --build-arg SHARD=<id> for an id in shards/table.json, and run with
# `-manifest /app/data/manifest.json -shard <id>` — a build arg cannot
# reach CMD, so the runner names the shard (compose.shard.yaml does).
FROM scratch AS shard
ARG SHARD
WORKDIR /app

COPY --from=build /out/instant-suggest /app/instant-suggest
COPY --from=split /out/shards/manifest.json /app/data/manifest.json
COPY --from=split /out/shards/${SHARD}/ /app/data/${SHARD}/

EXPOSE 8080
ENTRYPOINT ["/app/instant-suggest"]

# --- router stage ----------------------------------------------------------
# The edge of a sharded deployment: the router binary, the manifest and
# the short-prefix table. Shard replicas are named at run time with one
# `-shard <id>=<url>[,<url>...]` per shard.
FROM scratch AS router
WORKDIR /app

COPY --from=build /out/instant-router /app/instant-router
COPY --from=split /out/shards/manifest.json /out/shards/short-prefix.json /app/data/

EXPOSE 8080
ENTRYPOINT ["/app/instant-router"]
CMD ["-addr", ":8080", "-manifest", "/app/data/manifest.json"]

# --- runtime stage ---------------------------------------------------------
# The default, unsharded image: the whole corpus in one process. Last so
# a plain `podman build .` still produces it.
FROM scratch
WORKDIR /app

COPY --from=build /out/instant-suggest /app/instant-suggest

# Baked in rather than mounted: the server streams every .jsonl in this
# directory into an in-memory radix tree at startup and never reads them
# again, so the corpora have to be present in the image for the process
# to start. The directory is copied whole so adding a corpus to _data/
# needs no Dockerfile change.
COPY _data/*.jsonl /app/data/

EXPOSE 8080

# Bind to all interfaces so the mapped port is reachable from the host.
ENTRYPOINT ["/app/instant-suggest"]
CMD ["-addr", ":8080", "-data", "/app/data"]
