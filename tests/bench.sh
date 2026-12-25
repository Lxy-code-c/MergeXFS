#!/usr/bin/env bash
# 性能基准：4K / 64K / 1M 三种粒度
set -euo pipefail
cd "$(dirname "$0")/.."
MDRIVE=${MDRIVE:-./mdrive}
[ -x "$MDRIVE" ] || { echo "先 make build"; exit 1; }
MDRIVE=$(cd "$(dirname "$MDRIVE")" && pwd)/$(basename "$MDRIVE")
WORK=$(mktemp -d); trap 'rm -rf "$WORK"' EXIT; cd "$WORK"
"$MDRIVE" mkfs bench.mxfs --size 128M >/dev/null
"$MDRIVE" bench bench.mxfs --size 32M "$@"
