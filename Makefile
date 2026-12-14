BIN     := mxfs
GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build fuse check test race bench e2e clean dist

all: build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/mxfs

fuse:
	$(GO) build -tags fuse -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-fuse ./cmd/mxfs

test:
	$(GO) test ./... -count=1

race:
	$(GO) test -race ./... -count=1

check:
	@test -z "$$(gofmt -l .)" || { echo "需要 gofmt："; gofmt -l .; exit 1; }
	$(GO) vet ./...
	$(GO) test ./... -count=1
	$(MAKE) e2e

e2e: build
	./tests/e2e.sh

bench: build
	./tests/bench.sh

dist:
	./scripts/build-all.sh

clean:
	rm -f $(BIN) $(BIN)-fuse
	rm -rf dist
