# Development tasks for instant-suggest.
#
# `make` lists the targets. `make check` is what runs before a change is
# presented.

GO ?= go

# Expanded only where it is used, so the other targets do not run Go for it.
MODULE = $(shell $(GO) list -m)

GOIMPORTS     ?= goimports
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK   ?= govulncheck

# The offline build `make corpus` runs. AS_OF, when set (YYYY-MM-DD),
# makes the build fail if that day's rollup is missing instead of
# building the newest day it has.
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

.DEFAULT_GOAL := help

# Under `make -j`, `check` would vet, lint and test files while `fmt`
# rewrites them.
.NOTPARALLEL:

.PHONY: help check fmt vet lint test cover vuln build clean corpus shards manifest prune

help: ## List the targets
	@awk -F ':.*## ' '/^[a-z]+:.*## / { printf "%-10s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

check: fmt vet lint test vuln ## Format, vet, lint, test and scan for vulnerabilities

fmt: ## Format the code in place
	gofmt -s -w .
	@command -v $(GOIMPORTS) >/dev/null 2>&1 || { echo '$(GOIMPORTS) not found on PATH; install with: $(GO) install golang.org/x/tools/cmd/goimports@latest' >&2; exit 1; }
	$(GOIMPORTS) -local $(MODULE) -w .

vet: ## Run go vet
	$(GO) vet ./...

lint: ## Run golangci-lint
	@command -v $(GOLANGCI_LINT) >/dev/null 2>&1 || { echo '$(GOLANGCI_LINT) not found on PATH; install it from https://golangci-lint.run' >&2; exit 1; }
	$(GOLANGCI_LINT) run

test: ## Run the tests with the race detector
	$(GO) test -race -shuffle=on -count=1 ./...

cover: ## Run the tests and print coverage by function
	$(GO) test -race -coverprofile=cover.out ./...
	$(GO) tool cover -func=cover.out

vuln: ## Scan for known vulnerabilities
	@command -v $(GOVULNCHECK) >/dev/null 2>&1 || { echo '$(GOVULNCHECK) not found on PATH; install with: $(GO) install golang.org/x/vuln/cmd/govulncheck@latest' >&2; exit 1; }
	$(GOVULNCHECK) ./...

build: ## Build the binaries into the repo root
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w" -o ./ ./cmd/...

# Rolls up $(DAY) of the events in $(EVENTS), scores the rollups in the
# window, and publishes the result through the release gate into
# $(BUILD_DIR)/builds, the directory every server and router reads,
# mounted or on the host. A rejected build stops here with the previous
# one still published. It ends with `shards`, so the new build can be
# served sharded too. Nothing is pruned: see `prune`.
corpus: ## Build and publish a corpus from captured events, then plan its shards
	mkdir -p $(EVENTS)
	$(BUILD_CMD) rollup -events $(EVENTS) -day $(DAY) -out $(BUILD_DIR)/rollups
	$(BUILD_CMD) build -rollups $(BUILD_DIR)/rollups -out $(BUILD_DIR)/popularity.jsonl $(if $(AS_OF),-as-of $(AS_OF))
	$(BUILD_CMD) publish -corpus $(BUILD_DIR)/popularity.jsonl -builds $(BUILD_DIR)/builds
	$(MAKE) --no-print-directory shards

# Plans the published build along $(TABLE): a manifest of each shard's
# byte spans of the corpus, and the short-prefix table, written beside
# the corpus in $(BUILD_DIR)/builds. Nothing is copied. Ends by printing
# the manifest's name, what the shards and the router are started with.
shards: ## Plan the shards of the published build
	$(SHARD_CMD)
	@name=$$($(MAKE) -s --no-print-directory manifest) && echo "MANIFEST=$$name"

# Prints the name of the published build's manifest for $(TABLE) and
# $(DEPTH), for MANIFEST in compose.yaml, as shard-corpus names it.
# It does not check that `make shards` has planned it; a shard started
# on a missing one fails at startup.
manifest: ## Print the name of the published build's manifest
	@$(SHARD_CMD) -print-manifest

# Deletes all but the $(KEEP) newest builds, always sparing the published
# one. Never run by `corpus`: a deployment pinned to an older build reads
# it at every restart, so prune only once nothing still serves the
# builds it would remove.
prune: ## Delete all but the newest KEEP builds
	$(BUILD_CMD) prune -builds $(BUILD_DIR)/builds -keep $(KEEP)

clean: ## Remove the binaries and the coverage profile
	rm -f cover.out instant-suggest shard-corpus instant-router build-popularity instant-events
