# Development tasks for instant-suggest.
#
# The target list is the one CLAUDE.local.md Appendix A specifies, plus
# `corpus`. `make check` is what runs before a change is presented.

MODULE := $(shell go list -m)
GO ?= go

GOIMPORTS     ?= goimports
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK   ?= govulncheck

# The offline build `make corpus` runs. AS_OF, when set (YYYY-MM-DD),
# makes the build fail if that day's rollup is missing instead of
# building the newest day it has.
DATA      ?= _data
BUILD_DIR ?= _build
AS_OF     ?=
BUILD_CMD = $(GO) run ./cmd/build-popularity

# The captured events `make corpus` rolls up, and the UTC day it rolls
# up. A day rolled up before it ends gives a partial rollup, since the
# open hour's file is skipped; rerunning replaces it. A day without
# events, EVENTS empty or not yet created included, rolls up empty and
# builds an empty corpus, which the gate publishes unless the build
# before it had entries.
EVENTS ?= _events
DAY    ?= $(or $(AS_OF),$(shell date -u +%Y-%m-%d))

# The boundary table `make shards` plans the published build along, and
# the short-prefix depth, when set; shard-corpus defaults it to the
# table's. Both are part of the manifest's name.
TABLE ?= shards/table.json
DEPTH ?=
SHARD_CMD = $(GO) run ./cmd/shard-corpus -builds $(BUILD_DIR)/builds -table $(TABLE) $(if $(DEPTH),-depth $(DEPTH))

# How many builds `make prune` keeps, the published one included.
KEEP ?= 3

.DEFAULT_GOAL := check

.PHONY: check fmt vet lint test cover vuln build clean corpus shards manifest prune

check: fmt vet lint test vuln

fmt:
	gofmt -s -w .
	@command -v $(GOIMPORTS) >/dev/null 2>&1 || { echo '$(GOIMPORTS) not found on PATH; install with: $(GO) install golang.org/x/tools/cmd/goimports@latest' >&2; exit 1; }
	$(GOIMPORTS) -local $(MODULE) -w .

vet:
	$(GO) vet ./...

lint:
	@command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { echo '$(GOLANGCI_LINT) not found on PATH; install it from https://golangci-lint.run' >&2; exit 1; }
	$(GOLANGCI_LINT) run

test:
	$(GO) test -race -shuffle=on -count=1 ./...

cover:
	$(GO) test -race -coverprofile=cover.out ./...
	$(GO) tool cover -func=cover.out

vuln:
	@command -v $(GOVULNCHECK) >/dev/null 2>&1 || { echo '$(GOVULNCHECK) not found on PATH; install with: $(GO) install golang.org/x/vuln/cmd/govulncheck@latest' >&2; exit 1; }
	$(GOVULNCHECK) ./...

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o ./ ./cmd/...

# Rolls up $(DAY) of the events in $(EVENTS), scores the rollups in the
# window, and publishes the result through the release gate into
# $(BUILD_DIR)/builds, the directory every server and router reads,
# mounted or on the host. A rejected build stops here with the previous
# one still published. It ends with `shards`, so the new build can be
# served sharded too. Nothing is pruned: see `prune`. The commented-out
# import builds from the synthetic corpora in $(DATA) instead.
corpus:
	mkdir -p $(EVENTS)
	$(BUILD_CMD) rollup -events $(EVENTS) -day $(DAY) -out $(BUILD_DIR)/rollups
	#$(BUILD_CMD) import -data $(DATA) -out $(BUILD_DIR)/rollups
	$(BUILD_CMD) build -rollups $(BUILD_DIR)/rollups -out $(BUILD_DIR)/popularity.jsonl $(if $(AS_OF),-as-of $(AS_OF))
	$(BUILD_CMD) publish -corpus $(BUILD_DIR)/popularity.jsonl -builds $(BUILD_DIR)/builds
	$(MAKE) --no-print-directory shards

# Plans the published build along $(TABLE): a manifest of each shard's
# byte spans of the corpus, and the short-prefix table, written beside
# the corpus in $(BUILD_DIR)/builds. Nothing is copied. Ends by printing
# the manifest's name, what the shards and the router are started with.
shards:
	$(SHARD_CMD)
	@echo "MANIFEST=$$($(MAKE) -s --no-print-directory manifest)"

# Prints the name of the published build's manifest for $(TABLE) and
# $(DEPTH), for MANIFEST in compose.shard.yaml, as shard-corpus names it.
# It does not check that `make shards` has planned it; a shard started
# on a missing one fails at startup.
manifest:
	@$(SHARD_CMD) -print-manifest

# Deletes all but the $(KEEP) newest builds, always sparing the published
# one. Never run by `corpus`: a deployment pinned to an older build reads
# it at every restart, so prune only once nothing still serves the
# builds it would remove.
prune:
	$(BUILD_CMD) prune -builds $(BUILD_DIR)/builds -keep $(KEEP)

clean:
	rm -f cover.out instant-suggest shard-corpus instant-router build-popularity instant-events
