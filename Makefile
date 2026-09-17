# arkiv - build, test and local MinIO helpers

GO      ?= go
BIN     ?= bin/arkiv
MINIO   ?= ../.tools/bin/minio
MINIO_VERSION ?= RELEASE.2025-10-15T17-29-55Z

.PHONY: all build test test-integration test-all vet fmt lint minio clean help

all: build

## build: compile the arkiv binary into bin/
build:
	$(GO) build -o $(BIN) ./cmd/arkiv

## test: run the unit tests (no MinIO needed)
test:
	$(GO) test ./...

## test-integration: run the MinIO-backed integration tests
test-integration: $(MINIO)
	ARKIV_MINIO_BIN=$(abspath $(MINIO)) $(GO) test -tags integration -v -timeout 20m ./internal/integration/

## test-all: unit tests plus integration tests
test-all: test test-integration

## vet: run go vet over everything, integration tests included
vet:
	$(GO) vet ./...
	$(GO) vet -tags integration ./internal/integration/

## fmt: rewrite sources with gofmt
fmt:
	gofmt -w .

## minio: build a local MinIO server binary for the integration tests
minio: $(MINIO)

$(MINIO):
	@echo "building MinIO $(MINIO_VERSION) (this takes a few minutes)"
	@mkdir -p $(dir $(MINIO))
	GOBIN=$(abspath $(dir $(MINIO))) $(GO) install github.com/minio/minio@$(MINIO_VERSION)

## clean: remove build output
clean:
	rm -rf bin

## help: list the available targets
help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## /  /'
