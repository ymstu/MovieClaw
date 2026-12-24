GO ?= go
PYTHON ?= ../.venv/bin/python
GOLANGCI_LINT ?= golangci-lint
VERSION ?= $(shell sed -n 's/^const Version = "\(.*\)"/\1/p' contracts/contracts.go | head -n 1)
LDFLAGS ?= -s -w -X github.com/movieclaw/movieclaw/server/internal/buildinfo.Version=$(VERSION)
DATA_DIR ?= ./data
ITEMS ?= 37000
FILES ?= 70000
CONCURRENCY ?= 8
DURATION ?= 3s

.PHONY: fmt fmt-check vet lint test contract seed bench bench-mattn bench-smoke diff cross web-static release-artifacts image ci

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

vet:
	$(GO) vet ./...

lint:
	$(GOLANGCI_LINT) run ./...

test:
	$(GO) test ./...

contract:
	$(PYTHON) scripts/export_openapi.py --check
	$(PYTHON) scripts/export_schema_baseline.py --check
	$(GO) test ./contracts ./internal/httpapi

seed:
	$(GO) run ./cmd/seeddb -data-dir $(DATA_DIR) -items $(ITEMS) -files $(FILES)

bench:
	$(GO) run ./cmd/bench -db $(DATA_DIR)/movieclaw.db -concurrency $(CONCURRENCY) -duration $(DURATION)

bench-mattn:
	$(GO) run -tags "sqlite_mattn sqlite_fts5" ./cmd/bench -db $(DATA_DIR)/movieclaw.db -concurrency $(CONCURRENCY) -duration $(DURATION)

bench-smoke:
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	$(GO) run ./cmd/seeddb -data-dir "$$tmp" -items 500 -files 900 >/dev/null; \
	$(GO) run ./cmd/bench -db "$$tmp/movieclaw.db" -concurrency 4 -duration 300ms

diff:
	$(PYTHON) scripts/diff_python_reference.py

cross:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/movieclaw-linux-amd64 ./cmd/movieclaw
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/movieclaw-linux-arm64 ./cmd/movieclaw

web-static:
	cd .. && node scripts/build-web-static.mjs dist/web-static

release-artifacts:
	cd .. && VERSION=$(VERSION) ./scripts/build-release-artifacts.sh dist/release

image:
	cd .. && TAG=$(VERSION) ./scripts/build-image.sh

ci: fmt-check vet lint test contract bench-smoke cross
