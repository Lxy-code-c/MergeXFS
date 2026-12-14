#!/usr/bin/env bash
# 六平台交叉编译：Linux / macOS / Windows × amd64 / arm64
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION=${VERSION:-$(git describe --tags --always 2>/dev/null || echo dev)}
OUT=dist
rm -rf "$OUT" && mkdir -p "$OUT"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${target%/*}; arch=${target#*/}
  name="mxfs-$os-$arch"
  ext=""
  [ "$os" = windows ] && ext=".exe"
  echo "编译 $name$ext (v$VERSION)"
  GOOS=$os GOARCH=$arch CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
    -o "$OUT/$name$ext" ./cmd/mxfs
done
# 校验和随产物一起发，下载后可直接核对
( cd "$OUT" && { command -v sha256sum >/dev/null && sha256sum mxfs-* || shasum -a 256 mxfs-*; } > SHA256SUMS )
echo "--- 产物 ---"
ls -lh "$OUT"
