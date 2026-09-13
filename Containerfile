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
COPY . .

# Static binary so it runs on a scratch base with no libc.
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/instant-suggest ./cmd/instant-suggest

# --- runtime stage ---------------------------------------------------------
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
