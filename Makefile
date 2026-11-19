# Development tasks for instant-suggest.
#
# The target list is the one CLAUDE.local.md Appendix A specifies.
# `make check` is what runs before a change is presented.

MODULE := $(shell go list -m)
GO ?= go

GOIMPORTS     ?= goimports
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK   ?= govulncheck

.DEFAULT_GOAL := check

.PHONY: check fmt vet lint test cover vuln build clean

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

clean:
	rm -f cover.out instant-suggest shard-corpus instant-router build-popularity
