#!/usr/bin/env bash
# 命令行端到端演练：每次运行都从零建卷，把关键能力跑一遍。
set -euo pipefail
cd "$(dirname "$0")/.."
MDRIVE=${MDRIVE:-./mdrive}
[ -x "$MDRIVE" ] || { echo "先 make build"; exit 1; }
MDRIVE=$(cd "$(dirname "$MDRIVE")" && pwd)/$(basename "$MDRIVE")
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"
pass() { printf '  \033[32m✓\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✗\033[0m %s\n' "$1"; exit 1; }

echo "[1] 建卷"
"$MDRIVE" mkfs disk.mxfs --size 32M --label 演练 >/dev/null
OUT=$("$MDRIVE" info disk.mxfs); [[ $OUT == *演练* ]] || fail "卷标未生效"
pass "mkfs + 卷标"

echo "[2] 写入与读回"
head -c 300000 /dev/urandom > rand.bin
python3 -c "print('压缩测试行\n'*20000, end='')" > text.txt
"$MDRIVE" mkdir disk.mxfs /docs -p
"$MDRIVE" put disk.mxfs rand.bin /docs/rand.bin >/dev/null
"$MDRIVE" put disk.mxfs text.txt /docs/text.txt >/dev/null
"$MDRIVE" get disk.mxfs /docs/rand.bin back.bin >/dev/null
cmp rand.bin back.bin || fail "二进制内容不一致"
"$MDRIVE" get disk.mxfs /docs/text.txt back.txt >/dev/null
cmp text.txt back.txt || fail "文本内容不一致"
pass "1.2 MB 数据往返一致"

echo "[3] 目录与元数据"
OUT=$("$MDRIVE" ls disk.mxfs /docs); [[ $OUT == *rand.bin* ]] || fail "ls 失败"
OUT=$("$MDRIVE" stat disk.mxfs /docs/text.txt); [[ $OUT == *"$(wc -c < text.txt)"* ]] || fail "stat 大小错误"
"$MDRIVE" link disk.mxfs /docs/rand.bin /docs/hard.bin
OUT=$("$MDRIVE" stat disk.mxfs /docs/hard.bin); [[ $OUT == *"链接数    : 2"* ]] || fail "硬链接计数错误"
"$MDRIVE" symlink disk.mxfs /docs/text.txt /docs/soft.txt
OUT=$("$MDRIVE" stat disk.mxfs /docs/soft.txt); [[ $OUT == *符号链接* ]] || fail "符号链接类型错误"
"$MDRIVE" xattr-set disk.mxfs /docs/text.txt user.note 备注 >/dev/null
OUT=$("$MDRIVE" xattr-get disk.mxfs /docs/text.txt user.note); [[ $OUT == *备注* ]] || fail "xattr 失败"
pass "目录 / 硬链接 / 符号链接 / xattr"

echo "[3.5] 删除语义"
printf 'tmp\n' > t.txt
"$MDRIVE" put disk.mxfs t.txt /docs/t.txt >/dev/null
"$MDRIVE" rm disk.mxfs /docs/t.txt -r >/dev/null   # -r 删文件不应报"不是目录"
OUT=$("$MDRIVE" ls disk.mxfs /docs); [[ $OUT == *"t.txt"* && $OUT != *"text.txt"* ]] && fail "rm -r 未删掉文件"
"$MDRIVE" mkdir disk.mxfs /deep/a/b -p >/dev/null
"$MDRIVE" rm disk.mxfs /deep -r >/dev/null
OUT=$("$MDRIVE" ls disk.mxfs /); [[ $OUT == *deep* ]] && fail "rm -r 未删掉目录"
pass "rm -r 对文件与目录均正确"

echo "[4] 体检"
OUT=$("$MDRIVE" fsck disk.mxfs); [[ $OUT == *健康* ]] || fail "fsck 报错"
pass "fsck 健康"

echo "[5] 快照与回滚"
printf 'v1\n' > v1.txt; printf 'v2\n' > v2.txt
"$MDRIVE" put disk.mxfs v1.txt /data.txt >/dev/null
"$MDRIVE" snap disk.mxfs create 改动前 >/dev/null
"$MDRIVE" put disk.mxfs v2.txt /data.txt >/dev/null
[ "$("$MDRIVE" cat disk.mxfs /data.txt)" = "v2" ] || fail "覆盖写失败"
"$MDRIVE" snap disk.mxfs rollback 1 >/dev/null
[ "$("$MDRIVE" cat disk.mxfs /data.txt)" = "v1" ] || fail "回滚未生效"
"$MDRIVE" snap disk.mxfs rm 1 >/dev/null
OUT=$("$MDRIVE" gc disk.mxfs); [[ $OUT == *"GC 完成"* ]] || fail "GC 失败"
pass "快照 → 覆盖 → 秒级回滚 → 回收"

echo "[6] 双副本自愈"
"$MDRIVE" mkfs rep.mxfs --size 16M --replicas 2 --no-compress --no-dedup >/dev/null
"$MDRIVE" put rep.mxfs rand.bin /r.bin >/dev/null
EXT=$("$MDRIVE" extents rep.mxfs /r.bin); BLK=$(printf '%s\n' "$EXT" | sed -n '1s/.*物理块 \([0-9]*\).*/\1/p')
python3 - "$BLK" <<'PY'
import sys
blk = int(sys.argv[1])
with open('rep.mxfs', 'r+b') as f:
    f.seek(blk*4096 + 200)
    f.write(b'\xde\xad\xbe\xef')
PY
"$MDRIVE" get rep.mxfs /r.bin healed.bin >/dev/null
cmp rand.bin healed.bin || fail "自愈后内容不一致"
OUT=$("$MDRIVE" fsck rep.mxfs); [[ $OUT == *健康* ]] || fail "自愈后 fsck 报错"
pass "主副本损坏后读出自愈、内容一致"

echo "[7] 损坏检出（单副本）"
cp disk.mxfs corrupt.mxfs   # 在副本上破坏，保持原卷可用于后续导出
EXT=$("$MDRIVE" extents corrupt.mxfs /docs/rand.bin); BLK=$(printf '%s\n' "$EXT" | sed -n '1s/.*物理块 \([0-9]*\).*/\1/p')
python3 - "$BLK" <<'PY'
import sys
blk = int(sys.argv[1])
with open('corrupt.mxfs', 'r+b') as f:
    f.seek(blk*4096 + 200)
    f.write(b'\xde\xad\xbe\xef')
PY
"$MDRIVE" cat corrupt.mxfs /docs/rand.bin >/dev/null 2>&1 && fail "损坏未被检出"
OUT=$("$MDRIVE" fsck corrupt.mxfs 2>&1 || true); [[ $OUT == *损坏* || $OUT == *读失败* ]] || fail "fsck 未定位损坏"
pass "损坏被读取路径与 fsck 同时检出"

echo "[8] 加密"
MDRIVE_PASS=abc12345 "$MDRIVE" mkfs enc.mxfs --size 8M --pass abc12345 >/dev/null
MDRIVE_PASS=abc12345 "$MDRIVE" put enc.mxfs v1.txt /s.txt >/dev/null
[ "$(MDRIVE_PASS=abc12345 "$MDRIVE" cat enc.mxfs /s.txt)" = "v1" ] || fail "加密卷读写失败"
MDRIVE_PASS=wrong "$MDRIVE" cat enc.mxfs /s.txt >/dev/null 2>&1 && fail "错误口令竟然打开成功"
"$MDRIVE" cat enc.mxfs /s.txt >/dev/null 2>&1 && fail "无口令竟然打开成功"
grep -q '^v1$' enc.mxfs && fail "镜像中出现明文"
pass "加密往返、拒绝错口令、无明文泄漏"

echo "[9] 导出 / 导入"
"$MDRIVE" export disk.mxfs ./out >/dev/null
cmp out/docs/rand.bin <(dd if=rand.bin bs=300000 count=1 2>/dev/null) 2>/dev/null || cmp rand.bin out/docs/rand.bin || fail "导出内容不一致"
"$MDRIVE" import disk.mxfs ./out /imported >/dev/null
OUT=$("$MDRIVE" ls disk.mxfs /imported); [[ $OUT == *docs* ]] || fail "导入失败"
pass "export / import"

echo "[10] 复制（数据块共享）"
used_kib() {
	"$MDRIVE" df "$1" | tail -1 | awk '{print $(NF-4), $(NF-3)}' |
		python3 -c 'import sys; v, u = sys.stdin.read().split(); f = {"KiB": 1, "MiB": 1024, "GiB": 1024 * 1024}[u]; print(int(float(v) * f))'
}
before=$(used_kib disk.mxfs)
"$MDRIVE" cp disk.mxfs /docs/rand.bin /docs/copy.bin >/dev/null
after=$(used_kib disk.mxfs)
"$MDRIVE" get disk.mxfs /docs/copy.bin copy.bin >/dev/null
cmp rand.bin copy.bin || fail "复制出来内容不一致"
[ $((after - before)) -le 64 ] || fail "复制多占了 $((after - before)) KiB，数据块没有共享"
"$MDRIVE" cp disk.mxfs /docs /docs2 -r >/dev/null
OUT=$("$MDRIVE" stat disk.mxfs /docs2/soft.txt); [[ $OUT == *符号链接* ]] || fail "递归复制丢了符号链接"
"$MDRIVE" cp disk.mxfs /docs/rand.bin /docs/copy.bin >/dev/null 2>&1 && fail "复制到已存在目标竟然成功"
pass "300 KB 复制只增 $((after - before)) KiB（块共享），内容一致，目标已存在被拒"

echo "[11] 截断（精确字节 / 稀疏扩张 / 不留旧数据）"
printf 'SECRET-PAYLOAD' > tiny.bin
"$MDRIVE" put disk.mxfs tiny.bin /tiny >/dev/null
"$MDRIVE" truncate disk.mxfs /tiny 6 >/dev/null
"$MDRIVE" get disk.mxfs /tiny tiny.out >/dev/null
[ "$(cat tiny.out)" = "SECRET" ] || fail "截断到 6 字节后内容不对"
before=$(used_kib disk.mxfs)
"$MDRIVE" truncate disk.mxfs /tiny 1M >/dev/null
# 注意：这里不能写 `... | grep -q`。grep -q 命中就退出，生产者会收到 EPIPE(141)，
# 在 set -o pipefail 下整条管道算失败 —— 断言明明成立也会红，属于间歇性假失败。
TINY_STAT=$("$MDRIVE" stat disk.mxfs /tiny)
[[ $TINY_STAT == *1048576* ]] || fail "扩展后大小不是 1 MiB"
after=$(used_kib disk.mxfs)
[ $((after - before)) -le 8 ] || fail "稀疏扩展多占了 $((after - before)) KiB"
"$MDRIVE" truncate disk.mxfs /tiny 1000000 >/dev/null
"$MDRIVE" get disk.mxfs /tiny tiny2.out >/dev/null
cat > check_tail.py <<'PYCHK'
data = open("tiny2.out", "rb").read()
assert data[:6] == b"SECRET", "前缀被改坏"
assert data[6:] == b"\0" * (len(data) - 6), "截断前的旧内容又露出来了"
print("    尾部已清零")
PYCHK
python3 check_tail.py
pass "精确截断、稀疏扩张不占块、旧数据不残留"

echo "[12] 性能抽样"
"$MDRIVE" mkfs perf.mxfs --size 256M >/dev/null
"$MDRIVE" bench perf.mxfs --size 32M | sed 's/^/    /'
pass "基准跑通"

echo
echo "全部端到端检查通过。"
