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

.DEFAULT_GOAL := check

.PHONY: check fmt vet lint test cover vuln build clean corpus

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

# Imports rollups from the corpora in $(DATA), scores them, and
# publishes the result through the release gate into
# $(BUILD_DIR)/builds, which is what the images are built from: run it
# before `podman build` on a fresh clone. A rejected build stops here
# with the previous one still published.
corpus:
	$(BUILD_CMD) import -data $(DATA) -out $(BUILD_DIR)/rollups
	$(BUILD_CMD) build -rollups $(BUILD_DIR)/rollups -out $(BUILD_DIR)/popularity.jsonl $(if $(AS_OF),-as-of $(AS_OF))
	$(BUILD_CMD) publish -corpus $(BUILD_DIR)/popularity.jsonl -builds $(BUILD_DIR)/builds

clean:
	rm -f cover.out instant-suggest shard-corpus instant-router build-popularity
