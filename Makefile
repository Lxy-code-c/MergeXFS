BIN     := mdrive
GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build fuse check test race bench e2e stress audit crash clean dist

all: build

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/mdrive

fuse:
	$(GO) build -tags fuse -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-fuse ./cmd/mdrive

test:
	$(GO) test ./... -count=1

race:
	$(GO) test -race ./... -count=1

check:
	@test -z "$$(gofmt -l .)" || { echo "需要 gofmt："; gofmt -l .; exit 1; }
	$(GO) vet ./...
	$(GO) test ./... -count=1
	$(MAKE) e2e
	$(MAKE) audit
	$(MAKE) crash

e2e: build
	./tests/e2e.sh

bench: build
	./tests/bench.sh

# 随机压测：默认 1 个种子 200 步，可用 SEED/STEPS 调整
SEED ?= 1
STEPS ?= 200
stress: build
	python3 tests/stress.py $(SEED) $(STEPS)

# 全量行为审计：每个子命令的异常路径 + 坏镜像 + 边界参数，一次报全部问题
audit: build
	python3 tests/audit.py

# 真实断电演练：写到一半 kill -9，重开后内容只能是旧的或完整的新内容
ROUNDS ?= 10
crash: build
	ROUNDS=$(ROUNDS) ./tests/crash.sh

dist:
	./scripts/build-all.sh

clean:
	rm -f $(BIN) $(BIN)-fuse
	rm -rf dist
