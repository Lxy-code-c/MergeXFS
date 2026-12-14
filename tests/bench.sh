#!/usr/bin/env bash
# 性能基准：4K / 64K / 1M 三种粒度
set -euo pipefail
cd "$(dirname "$0")/.."
MXFS=${MXFS:-./mxfs}
[ -x "$MXFS" ] || { echo "先 make build"; exit 1; }
MXFS=$(cd "$(dirname "$MXFS")" && pwd)/$(basename "$MXFS")
WORK=$(mktemp -d); trap 'rm -rf "$WORK"' EXIT; cd "$WORK"
"$MXFS" mkfs bench.mxfs --size 128M >/dev/null
"$MXFS" bench bench.mxfs --size 32M "$@"
