#!/usr/bin/env bash
# 六平台交叉编译：Linux / macOS / Windows × amd64 / arm64
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION=${VERSION:-$(git describe --tags --always 2>/dev/null || echo dev)}
OUT=dist
rm -rf "$OUT" && mkdir -p "$OUT"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  os=${target%/*}; arch=${target#*/}
  name="mdrive-$os-$arch"
  ext=""
  [ "$os" = windows ] && ext=".exe"
  echo "编译 $name$ext (v$VERSION)"
  GOOS=$os GOARCH=$arch CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
    -o "$OUT/$name$ext" ./cmd/mdrive
done
# Windows 另出一个"常规 exe"：GUI 子系统（双击不弹黑窗）、带图标、一启动直接开 Studio。
# 跟命令行版同一个源码，只是链接参数不同：-H=windowsgui 决定子系统，bootStudio=1 让它
# 不靠"有没有终端"来判断（GUI 版本根本没有控制台）。
for arch in amd64 arm64; do
  echo "编译 MergeDrive-Studio-$arch.exe (v$VERSION, GUI 子系统)"
  GOOS=windows GOARCH=$arch CGO_ENABLED=0 \
    go build -trimpath \
    -ldflags "-s -w -H=windowsgui -X main.version=$VERSION -X main.bootStudio=1" \
    -o "$OUT/MergeDrive-Studio-$arch.exe" ./cmd/mdrive
done

# 校验和随产物一起发，下载后可直接核对
( cd "$OUT" && { command -v sha256sum >/dev/null && sha256sum mdrive-* MergeDrive-Studio-*.exe || shasum -a 256 mdrive-* MergeDrive-Studio-*.exe; } > SHA256SUMS )
echo "--- 产物 ---"
ls -lh "$OUT"
