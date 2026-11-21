# syntax=docker/dockerfile:1

# --- base stage --------------------------------------------------------
# The toolchain plus downloaded modules, for the build stage.
FROM docker.io/library/golang:1.27 AS base
WORKDIR /src

# Cache module resolution separately from the source tree.
COPY go.mod ./
RUN go mod download

# --- corpus stage ----------------------------------------------------------
# Picks the corpus every image serves: the build _build/builds/LATEST
# names, which `build-popularity publish` moves only after a build has
# passed the release gate. Run the offline build and publish before
# `podman build` (CLAUDE.md, "The offline build"); without a LATEST
# this stage fails rather than build an image with nothing to serve.
#
# Only the chosen corpus leaves this stage, so each image holds one
# corpus however many builds are kept for rollback, but every kept build
# is sent as context: publish's -keep is what bounds it. The builds are
# COPYed rather than bind-mounted so that a new LATEST is a changed
# layer, which every stage after this one rebuilds from; a mount's
# contents are not reliably part of the cache key.
FROM docker.io/library/golang:1.27 AS corpus
COPY _build/builds/ /builds/
# The id is checked before it is used as a path, as release.Latest does.
RUN set -eu; \
    id="$(cat /builds/LATEST)"; \
    if ! printf '%s\n' "$id" | grep -Eqx '[0-9]{8}-[0-9a-f]{12}'; then \
        echo "_build/builds/LATEST holds \"$id\", not a build id" >&2; \
        exit 1; \
    fi; \
    mkdir -p /out/corpus; \
    cp "/builds/$id/popularity.jsonl" /out/corpus/popularity.jsonl; \
    printf '%s\n' "$id" >/out/BUILD_ID

# --- build stage -----------------------------------------------------------
FROM base AS build
# Only the source: the corpus is hundreds of megabytes the compiler
# never reads. It enters in the split and runtime stages below.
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
# cached until the published build, the table or the source change, so
# the shard and router images built from one context all share the
# same manifest. Its build id is the release's, so /readyz on every
# shard names the published build it serves.
FROM build AS split
COPY --from=corpus /out/ /in/
COPY shards/table.json shards/table.json
RUN /out/shard-corpus -data /in/corpus -table shards/table.json -out /out/shards -build-id "$(cat /in/BUILD_ID)"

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
# again, so the corpus has to be present in the image for the process
# to start. It is the published build, picked in the corpus stage.
COPY --from=corpus /out/corpus/ /app/data/

EXPOSE 8080

# Bind to all interfaces so the mapped port is reachable from the host.
ENTRYPOINT ["/app/instant-suggest"]
CMD ["-addr", ":8080", "-data", "/app/data"]
