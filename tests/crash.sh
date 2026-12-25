#!/usr/bin/env bash
# 真实掉电演练：写文件写到一半直接 kill -9，反复几十次，每次都必须能重新打开、
# fsck 健康，而且文件内容只能是"旧的"、"没有"或"完整的新内容"——不允许出现半截。
#
# 这是对事务日志最狠的检验：单元测试用"重放写操作前缀"模拟掉电，这里是真的杀进程。
set -uo pipefail
cd "$(dirname "$0")/.."
MDRIVE=${MDRIVE:-./mdrive}
[ -x "$MDRIVE" ] || { echo "先 make build"; exit 1; }
MDRIVE=$(cd "$(dirname "$MDRIVE")" && pwd)/$(basename "$MDRIVE")
ROUNDS=${ROUNDS:-30}
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"
IMG=crash.mxfs
"$MDRIVE" mkfs "$IMG" --size 64M >/dev/null
printf 'old-content\n' > old.txt
"$MDRIVE" put "$IMG" old.txt /target >/dev/null

# 0) 定点掉电：让进程恰好死在"日志已落盘、超级块还没写"的瞬间（这个窗口只有微秒级，
#    靠随机 kill 撞不到，所以用 MDRIVE_TEST_CRASH 注入）。下次打开必须按日志补齐。
printf 'interrupted-write\n' > intr.txt
MDRIVE_TEST_CRASH=journal "$MDRIVE" put "$IMG" intr.txt /target >/dev/null 2>&1
case $("$MDRIVE" info "$IMG" 2>/dev/null) in
*"按日志补齐"*) ;;
*) echo "定点掉电后没有走日志补齐"; exit 1 ;;
esac
[ "$("$MDRIVE" cat "$IMG" /target)" = "interrupted-write" ] || { echo "日志补齐后的内容不对"; exit 1; }
cp intr.txt old.txt
echo "定点掉电（日志写完、超级块未写）：下次打开按日志补齐，内容完整"

pass=0
replayed=0
for i in $(seq 1 "$ROUNDS"); do
	head -c $((RANDOM % 300 + 50))K /dev/urandom > payload.bin 2>/dev/null || head -c 200000 /dev/urandom > payload.bin
	cp payload.bin expected.bin
	# 起一个真实的写入进程，随机时刻一刀砍掉
	"$MDRIVE" put "$IMG" payload.bin /target >/dev/null 2>&1 &
	pid=$!
	sleep 0.$((RANDOM % 9 + 1))
	kill -9 "$pid" 2>/dev/null
	wait "$pid" 2>/dev/null

	# 记一笔：这一次是不是真的走了"按日志补齐"
	"$MDRIVE" info "$IMG" 2>/dev/null | grep -q "按日志补齐" && replayed=$((replayed + 1))
	# 1) 必须还能打开（日志要么补齐、要么放弃，不能打不开）
	"$MDRIVE" get "$IMG" /target got.bin >/dev/null 2>&1 || { echo "第 $i 轮：文件系统打不开或文件读不出"; exit 1; }
	# 2) 内容只能是旧的，或者完整的新内容
	if cmp -s got.bin expected.bin; then
		:
	elif cmp -s got.bin old.txt; then
		:
	else
		echo "第 $i 轮：出现了半截内容（$(wc -c < got.bin) 字节，新内容 $(wc -c < expected.bin) 字节）"
		exit 1
	fi
	# 3) 体检必须健康
	out=$("$MDRIVE" fsck "$IMG" 2>&1) || true
	case $out in
	*健康*) ;;
	*) echo "第 $i 轮：fsck 不健康"; echo "$out" | tail -3; exit 1 ;;
	esac
	# 下一轮从"新内容"继续，逼日志一直有活干
	cp expected.bin old.txt
	pass=$((pass + 1))
done

echo "kill -9 演练 $pass 轮全部通过：每次都能重开、内容非旧即新、fsck 健康（其中 $replayed 轮靠事务日志补齐）"
