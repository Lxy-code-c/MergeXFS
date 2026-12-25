#!/usr/bin/env bash
# MergeDrive 五分钟体验：从建卷到快照回滚、去重、自愈、导出，每一步都打印真实结果。
# 用法：./examples/tour.sh            （需要先 make build）
set -euo pipefail
cd "$(dirname "$0")/.."
MDRIVE=${MDRIVE:-./mdrive}
[ -x "$MDRIVE" ] || { echo "先执行 make build"; exit 1; }
MDRIVE=$(cd "$(dirname "$MDRIVE")" && pwd)/$(basename "$MDRIVE")

step() { printf '\n\033[1;36m== %s ==\033[0m\n' "$1"; }
note() { printf '   \033[2m%s\033[0m\n' "$1"; }
M() { "$MDRIVE" "$@"; }

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
cd "$WORK"

step "1. 建一个 64 MiB 的卷"
M mkfs demo.mxfs --size 64M --label 体验卷
note "整卷就是一个文件，拷走它就是拷走整个文件系统。"

step "2. 写入三种典型数据"
python3 -c "print('MergeDrive 是一份格式、处处可读的文件系统。'*400, end='')" > notes.txt
head -c 2M /dev/urandom > blob.bin
M mkdir demo.mxfs /docs
M put demo.mxfs notes.txt /docs/notes.txt | sed 's/^/   /'
M put demo.mxfs blob.bin /docs/blob.bin | sed 's/^/   /'
note "文本走压缩，随机数据压不动就原样存——压缩比在下面能看到。"

step "3. 同一份内容再写 10 份：去重只存一次"
for i in $(seq 1 10); do M put demo.mxfs notes.txt "/docs/copy$i.txt" >/dev/null; done
M df demo.mxfs | sed 's/^/   /'
note "11 份 20KB 文本实际只占一份数据块，其余的都是指向同一块的 extent。"

step "4. 复制一个 2 MB 文件：块共享，几乎不占空间"
echo "   复制前已用：$(M df demo.mxfs | awk 'NR==2{print $4" "$5}')"
time M cp demo.mxfs /docs/blob.bin /docs/blob-copy.bin | sed 's/^/   /'
echo "   复制后已用：$(M df demo.mxfs | awk 'NR==2{print $4" "$5}')"
note "新 inode 直接指向同一批数据块（reflink 式），耗时与文件大小无关。"

step "5. 做个快照，然后改坏它"
M snap demo.mxfs create 改之前 | sed 's/^/   /'
printf '这一版是改坏的内容\n' > bad.txt
M put demo.mxfs bad.txt /docs/notes.txt | sed 's/^/   /'
echo "   现在读到的是：$(M cat demo.mxfs /docs/notes.txt | head -c 30)..."

step "6. 一秒回滚"
time M snap demo.mxfs rollback 1 | sed 's/^/   /'
echo "   回滚后读到的是：$(M cat demo.mxfs /docs/notes.txt | head -c 30)..."
note "回滚只是把根指针指回去，数据量多大都是这个速度。"

step "7. 体检 + 空间回收"
M fsck demo.mxfs | sed 's/^/   /'
echo "   删掉 2MB 随机数据之前的已用：$(M df demo.mxfs | awk 'NR==2{print $4" "$5}')"
M rm demo.mxfs /docs/blob.bin >/dev/null
M snap demo.mxfs rm 1 >/dev/null
echo "   删掉之后的已用：            $(M df demo.mxfs | awk 'NR==2{print $4" "$5}')"
note "删除后不用等：下次打开卷（任何一条命令）时，可达性遍历会把不可达的块收回来。"

step "8. 导出成普通目录（Windows 上也能这么用）"
M export demo.mxfs ./exported | sed 's/^/   /'
ls -1 exported/docs | head -5 | sed 's/^/   /'
note "导出的就是普通文件，任何系统、任何工具都能读，不需要装驱动。"

step "9. 加密卷：口令不对就打不开"
M mkfs vault.mxfs --size 8M --pass 这是我的口令2026 >/dev/null
M put vault.mxfs notes.txt /secret.txt --pass 这是我的口令2026 >/dev/null
echo "   正确口令：$(M cat vault.mxfs /secret.txt --pass 这是我的口令2026 | head -c 24)..."
if M cat vault.mxfs /secret.txt --pass 错误的口令2026 >/dev/null 2>&1; then
  echo "   错口令竟然打开了（不应该）"
else
  echo "   错误口令：被拒绝"
fi
if grep -q "MergeDrive 是一份格式" vault.mxfs 2>/dev/null; then
  echo "   镜像里出现了明文（不应该）"
else
  echo "   镜像里搜不到明文"
fi

printf '\n\033[1;32m全部体验步骤完成。\033[0m 真实卷文件在 %s（脚本退出后会清理）。\n' "$WORK"
