# syntax=docker/dockerfile:1

# --- base stage --------------------------------------------------------
# The toolchain plus downloaded modules, for the build stage.
FROM docker.io/library/golang:1.27 AS base
WORKDIR /src

# Cache module resolution separately from the source tree.
COPY go.mod ./
RUN go mod download

# --- build stage -----------------------------------------------------------
FROM base AS build
# Only the source. No image holds a corpus: every one that serves reads
# the published builds from a directory mounted at run time.
COPY cmd/ cmd/
COPY internal/ internal/

# Static binaries so they run on a scratch base with no libc.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/instant-suggest ./cmd/instant-router ./cmd/instant-events

# --- router stage ----------------------------------------------------------
# The edge of a sharded deployment: the router binary alone. It reads
# the manifest and the short-prefix table at startup from the builds
# directory mounted read-only at /app/builds, so run it with
# `-builds /app/builds -manifest <name shard-corpus printed>` and one
# `-shard <id>=<url>` per shard. There is no CMD: the manifest names a
# build, which the runner picks, not the image.
FROM scratch AS router
WORKDIR /app

COPY --from=build /out/instant-router /app/instant-router

EXPOSE 8080
ENTRYPOINT ["/app/instant-router"]

# --- events stage ----------------------------------------------------------
# Event capture (cmd/instant-events): the binary alone. It holds no
# corpus and never reads one, so it builds from the build stage only and
# needs no published build. It writes the hourly event files under
# /app/events, which the runner mounts from wherever
# `build-popularity rollup` reads them; without a mount they are lost
# with the container. Run it with a fixed -name, since the default, the
# host name, is a new container id after every recreate and a crashed
# writer's unfinished file is only finished by a writer of the same
# name.
FROM scratch AS events
WORKDIR /app

COPY --from=build /out/instant-events /app/instant-events

EXPOSE 8080
ENTRYPOINT ["/app/instant-events"]
CMD ["-addr", ":8080", "-dir", "/app/events", "-name", "events"]

# --- runtime stage ---------------------------------------------------------
# The default image: the server binary alone, for one process holding a
# whole build or one shard of it. Last so a plain `podman build .`
# produces it. It reads the published builds directory
# (`build-popularity publish -builds`) mounted read-only at /app/builds,
# once at startup, and never again:
#
#   whole build:  -builds /app/builds -build <id>
#   one shard:    -builds /app/builds -manifest <name> -shard <id>
#
# where <id> is a build id (LATEST names the published one) and <name>
# what `shard-corpus` printed. The runner pins the build, not the image,
# so a new build is a restart with new flags, not a new image, and every
# process of a deployment is started on the same one. There is no CMD,
# since no default build would be right.
FROM scratch
WORKDIR /app

COPY --from=build /out/instant-suggest /app/instant-suggest

EXPOSE 8080
ENTRYPOINT ["/app/instant-suggest"]
