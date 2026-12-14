BIN     := mxfs
GO      ?= go
LDFLAGS := -s -w

.PHONY: all build fuse test race bench e2e clean dist

all: build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/mxfs

fuse:
	$(GO) build -tags fuse -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-fuse ./cmd/mxfs

test:
	$(GO) test ./... -count=1

race:
	$(GO) test -race ./... -count=1

e2e: build
	./tests/e2e.sh

bench: build
	./tests/bench.sh

dist:
	./scripts/build-all.sh

clean:
	rm -f $(BIN) $(BIN)-fuse
	rm -rf dist
