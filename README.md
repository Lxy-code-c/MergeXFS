# MergeDrive

[![ci](https://github.com/Lxy-code-c/MergeXFS/actions/workflows/ci.yml/badge.svg)](https://github.com/Lxy-code-c/MergeXFS/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/Lxy-code-c/MergeXFS?label=release)](https://github.com/Lxy-code-c/MergeXFS/releases)
[![license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)
[![go](https://img.shields.io/badge/go-1.27.1-00ADD8)](go.mod)
[![platform](https://img.shields.io/badge/platform-linux%20%7C%20macos%20%7C%20windows-lightgrey)](#2-能力矩阵)

**一个"格式只有一份、系统随便换"的现代文件系统：写时复制 B+ 树 + 块级去重 + 透明压缩 + 端到端校验 + 双副本自愈 + O(1) 快照 + 全盘加密 + 在线扩容 + 事务日志，Linux / macOS / Windows 同一套格式、同一套实现。**

- 代码量：约 13.9k 行 Go（核心 3 个包 6.8k + APFS 只读层 2.7k + 命令行/WebDAV/FUSE/图形界面适配层 4.4k）+ 约 1.1k 行内嵌前端，133 个测试用例 + 12 步端到端演练 + 106 项行为审计 + 随机压测 + kill -9 断电演练；除 FUSE 适配层与 APFS 解析（第三方 B 树结构体 + 纯 Go 的 LZFSE 解码）外没有外部依赖
- **能读 Mac 的 APFS 盘**：`mdrive apfs info|ls|cat|extract|import|snaps <dmg|img|设备>`，纯 Go、只读、不写回源盘；Studio 里也有一个「外接磁盘」面板，点一下就浏览、单个文件一键导入（见 [docs/APFS.md](docs/APFS.md)）
- **自带图形界面**：`mdrive ui` 直接在浏览器里开一个文件管理器（虚拟滚动列表、多选批量、整卷搜索、大文件断点续传、预览、快照、体检、扩容、APFS 面板都在里面），界面用 `go:embed` 打进二进制，不联网、不装 Electron、不引 CDN，拷到 U 盘就能用；**Windows 上双击 `MergeDrive-Studio.exe` 就开**——GUI 子系统、带图标、不弹黑窗（不给镜像会自动用 `~/MergeDrive/studio.mxfs`，界面里「⏻ 退出 Studio」安全关卷）
- 实测：顺序写 21–51 MiB/s、顺序读 285–773 MiB/s、文本压缩 48.8×、删除 6 MiB 后 GC 回收 6.3 MiB
- 大文件不吃内存：读写在 CLI 侧是流式的，190 MiB 文件导入时峰值内存 33 MB
- 崩溃一致性：数据块 → **事务日志** → 超级块，掉电卡在中间也能在下次打开时按日志补齐；用"按写操作前缀重放"对每个掉电点验证，外加 `kill -9` 真实断电演练
- 跨系统不产垃圾：`.DS_Store`、`._*`、`Thumbs.db`、`System Volume Information`、`$RECYCLE.BIN` 这类元数据在 import/export 时默认跳过（`--keep-junk` 可保留）
- 跨系统不撞名：导出到 Windows / macOS 时自动避让大小写冲突（`a.txt` 与 `A.TXT` 不会互相覆盖）、Windows 设备名（`CON` → `_CON`）和结尾点/空格；`--portable` 可在 Linux 上预先整理
- 截断讲规矩：`mdrive truncate` 精确到字节，扩展部分是稀疏空洞（不占块），截短后再伸长不会把旧内容重新露出来
- 名字可折叠：`mkfs --casefold` 让 `README` 与 `readme`、macOS 的 NFD `café` 与 Windows 的 NFC `café` 都是同一个名字，不再"来回插一次长两份"
- 元数据可随身：`export --xattrs --times` 把扩展属性（含资源分支）、权限、修改时间写进各目录的 `.mxfs-meta.json`，`import --xattrs --times` 原样贴回

仓库：<https://github.com/Lxy-code-c/MergeXFS> · 六平台二进制见 [最新 Release](https://github.com/Lxy-code-c/MergeXFS/releases/latest) · 全部命令见 [docs/CLI.md](docs/CLI.md)，异常路径的审计矩阵见 [docs/AUDIT.md](docs/AUDIT.md)

```
$ mdrive mkfs disk.mxfs --size 64G --label 归档卷
已创建 MergeDrive 卷: disk.mxfs
  大小     : 64.00 GiB (16777216 块 × 4KiB)
  特性     : 压缩=true 去重=true 副本=1 加密=false

$ mdrive put disk.mxfs 备份.tar /backup/2026.tar
已写入 /backup/2026.tar (1.20 GiB)，耗时 28.4s，43.22 MiB/s
```

---

## 1. 先说清楚：为什么不是内核模块

"跨系统文件系统"最容易做错的地方，是去写一个 Linux 内核模块——那样只能在 Linux 上跑，恰好和"跨系统"相反。MergeDrive 的选择是：

| 层面 | 做法 | 结果 |
|---|---|---|
| 磁盘格式 | 一份带版本号的公开规范（见 `docs/FORMAT.md`） | 任何系统都能实现读者/写者 |
| 实现 | 纯用户态库 + CLI（`internal/fs`） | 6 个平台交叉编译，零特权即可读写 |
| 挂载 | 可选 FUSE 适配层（`-tags fuse`） | Linux/macOS 当普通盘用 |
| 无 FUSE 环境 | `mdrive export` 投影成普通目录；`mdrive webdav` 当网络盘；`mdrive ui` 开图形界面 | Windows 无需 WinFsp 也能拿到全部内容；也能直接挂成盘符，或用浏览器点 |

代价是：内核态性能拿不到（页缓存直通、零拷贝都要绕），换来的是"一份数据，处处可读"。这是有意的取舍，不是能力缺失。

---

## 2. 能力矩阵

对标市面上主流文件系统的**卖点**，而不是对标它们的实现细节：

| 能力 | MergeDrive | NTFS | ext4 | XFS | APFS | Btrfs | ZFS | exFAT/FAT32 |
|---|---|---|---|---|---|---|---|---|
| 跨系统读取（Win/mac/Linux 原生） | ✅ 同一 CLI | 部分（mac 只读） | ❌ | ❌ | ❌ | ❌ | ❌ | ✅ |
| 自带图形界面（不装驱动/不挂载） | ✅ `mdrive ui` | ✅ 资源管理器 | ❌ 靠第三方 | ❌ | ✅ Finder | ❌ | ❌ | ✅ 各系统原生认 |
| 写时复制（CoW） | ✅ | ❌ | ❌ | ❌ | ✅ | ✅ | ✅ | ❌ |
| 快照 | ✅ O(1) | 有限（VSS） | ❌ | ❌（reflink） | ✅ | ✅ | ✅ | ❌ |
| 快照回滚 | ✅ | 有限 | ❌ | ❌ | ✅ | ✅ | ✅ | ❌ |
| 块共享复制（reflink） | ✅ `cp` | ❌ | ❌ | ✅ | ✅ | ✅ | ✅ | ❌ |
| 块级去重 | ✅ | ✅（Server） | ❌ | ❌ | ❌ | ✅（需工具） | ✅ | ❌ |
| 透明压缩 | ✅ deflate | ✅ | ❌ | ❌ | ❌ | ✅ | ✅ | ❌ |
| 端到端校验和 | ✅ 每块 | ❌（仅元数据） | ❌（仅元数据） | ❌（仅元数据） | ❌ | ✅ | ✅ | ❌ |
| 冗余自愈 | ✅ 双副本 | ✅（RAID 卷） | ❌ | ❌ | ❌ | ✅ | ✅ | ❌ |
| 全盘加密 | ✅ AES-256-GCM | ✅ BitLocker | ✅ fscrypt | ❌ | ✅ FileVault | ✅ | ✅ | ❌ |
| 在线扩容 | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| 原子事务提交 | ✅ 根指针切换 | 日志 | 日志 | 日志 | ✅ | ✅ | ✅ | ❌ |
| 稀疏文件 | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| 硬链接 / 符号链接 / xattr | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| 无碎片扩容（预留） | ✅ 单一簇式分配 | ❌ | ❌ | ❌ | ✅ | ✅ | ✅ | ❌ |
| 内核态性能 | ❌ 用户态 | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| 成熟度 / 生态 | ⚠️ 原型 | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |

**最后两行是这张表的诚实部分。** 一个 5900 行的原型不可能在成熟度上和 ext4 比；"所有优点"在工程上真实成立的含义是：**结构上不再被"选 A 就得放弃 B"卡住**——CoW 让快照免费、校验和让损坏可见、去重与压缩可以同时开、单份格式让跨系统不再是取舍。

---

## 3. 快速开始

### 构建

```bash
git clone https://github.com/Lxy-code-c/MergeXFS && cd MergeXFS

# 无 FUSE（任何平台都能编）
go build -o mdrive ./cmd/mdrive

# 带 FUSE 挂载（Linux 需 fuse3，macOS 需 macFUSE）
go build -tags fuse -o mdrive ./cmd/mdrive

# 六个平台一次编完
./scripts/build-all.sh

# 提交前自检（gofmt + vet + 单测 + 端到端）
make check

# 五分钟体验：建卷→去重→快照→秒级回滚→体检→导出→加密
./examples/tour.sh
```

### 五分钟体验（会自动建卷、写数据、做快照、回滚、加密，全程打印真实结果）

```bash
make build && ./examples/tour.sh
```

### 基本操作

```bash
mdrive mkfs disk.mxfs --size 8G            # 建卷（默认开压缩+去重）
mdrive info disk.mxfs                       # 卷信息、代次、快照
mdrive mkdir disk.mxfs /docs -p
mdrive put  disk.mxfs report.pdf /docs/report.pdf
mdrive ls   disk.mxfs /docs -l              # 类 ls -l
mdrive cat  disk.mxfs /docs/report.pdf > out.pdf
mdrive get  disk.mxfs /docs/report.pdf out.pdf
mdrive df   disk.mxfs
mdrive fsck disk.mxfs                       # 全卷体检（结构+校验和+目录项）
mdrive fsck disk.mxfs --repair              # 修复（双副本时自动换副本）
mdrive gc   disk.mxfs                       # 回收已删除数据的空间
```

### 快照

```bash
mdrive snap disk.mxfs create 升级前
mdrive snap disk.mxfs list
mdrive snap disk.mxfs rollback 1            # 秒级回滚，不受数据量影响
mdrive snap disk.mxfs rm 1 && mdrive gc disk.mxfs
```

### 找东西、比快照

```bash
mdrive find disk.mxfs 照片                  # 卷里按名字找（支持 * ? 通配、-i 忽略大小写）
mdrive find disk.mxfs '*.DOCX' -i -type f
mdrive diff disk.mxfs 1                     # 快照 #1 和现在比：+ 新增 / - 删除 / ~ 修改
mdrive usage disk.mxfs /d                   # 统计目录占用：总大小、文件/目录数、子项明细
```

### 加密

```bash
mdrive mkfs vault.mxfs --size 4G --pass '至少八位的口令'
export MDRIVE_PASS='口令'                   # 或者每条命令加 --pass
mdrive put vault.mxfs secret.txt /secret.txt
```
没有口令时 `mdrive` 直接拒绝（`文件系统已加密，需要口令`）；口令错误时报"根节点不可读"——因为连元数据都解不开，而不是先解开再看。

### 加密卷体检（老卷建议跑一次）

v0.1.24 及更早版本的加密卷，块头 nonce 盐恒为 0，同一个块重写会造成 GCM nonce 复用
（可分析、可伪造标签）。新版本写入的块每块带新随机盐，老块要洗一遍：

```bash
mdrive harden vault.mxfs --pass '口令' --check   # 只体检：还有多少块是旧格式
mdrive harden vault.mxfs --pass '口令'           # 逐块重封，内容不变、可中断、幂等
```

细节与威胁模型见 [docs/SECURITY.md](docs/SECURITY.md)。

### 跨系统取数据的四条路

```bash
# 1) 直接命令行读写（Windows 上用 mdrive.exe，完全一样）
mdrive ls D:\disk.mxfs / -l

# 2) 复制（块共享，几乎不占空间）
mdrive cp disk.mxfs /big.iso /big-copy.iso

# 3) 投影成普通目录（Windows 无 WinFsp 时最实用）
mdrive export disk.mxfs D:\导出目录
mdrive import disk.mxfs D:\导入目录 /from-pc

# 4) FUSE 挂载（Linux/macOS，拿到真正的 POSIX 路径；需要 -tags fuse 构建）
mdrive mount disk.mxfs /mnt/mergedrive

# 5) 当网络盘用：真 WebDAV 服务，Windows 资源管理器 / macOS Finder 直接连
#    不需要 root、不需要 FUSE、不用装驱动
#    也可以直接开图形界面：拖拽上传、预览、快照、体检都在里面
mdrive ui disk.mxfs                                    # http://127.0.0.1:8388/ 自动打开浏览器

mdrive webdav disk.mxfs --addr 127.0.0.1:8080          # 只给本机
mdrive webdav disk.mxfs --addr 0.0.0.0:8080 --user me --http-pass 强口令   # 给局域网用（必须带认证）
#    Windows: 映射网络驱动器 -> http://127.0.0.1:8080/
#    macOS  : Finder -> 前往 -> 连接服务器 -> http://127.0.0.1:8080/
```

---

## 4. 实测数据

环境：2 vCPU Xeon Platinum 8457C，Ubuntu 22.04，镜像在本地盘，`go1.23`，单线程，每次命令一次提交（含 fsync）。多次运行波动约 ±10%。

**吞吐**（32 MiB 随机数据，块大小指每次写入的粒度；记录大小固定 4048 B）

| 写入粒度 | 写入 | 读取 |
|---|---|---|
| 4 KiB | 21.0 MiB/s | 284.8 MiB/s |
| 64 KiB | 43.1 MiB/s | 463.7 MiB/s |
| 1 MiB | 41.9 MiB/s | 578.6 MiB/s |
| 整文件（190 MiB，CLI 流式） | 44.7 MiB/s | 约 240 MiB/s |

最后一行是 `mdrive put` / `mdrive cat` 的真实口径：读写都按 4048 字节记录流式处理，进程峰值内存 33 MB，与文件大小无关。

**功能实测**

| 项目 | 结果 |
|---|---|
| 文本压缩比（`"MergeDrive 压缩测试行\n"×20000`） | 8096 B → 166 B，**48.77×** |
| 去重（同一 488 KiB 内容写 20 份） | 数据块只存 1 份，其余命中索引 |
| 删除 6 MiB 后 GC | 回收 1608 块 = 6.3 MiB，已用 1604 → 4 块 |
| 主副本被篡改（`--replicas 2`） | 读取自动换副本并回写修复，`fsck` 报健康 |
| 单副本被篡改 | 读取报"块数据损坏"，`fsck` 精确定位到 `ino/chunk/副本` |

**崩溃一致性测试**：记录一次事务的全部块写（含超级块写），然后对 `k = 0..N` 每一个前缀重放，逐一重新打开并校验——所有前缀都满足"要么是完整的旧状态，要么是完整的新状态"，没有中间态，且 `fsck` 全部通过。

---

## 5. 它是怎么做到的（一页版）

```
应用 / CLI / FUSE
        │
   internal/fs        文件语义：inode、目录、extent、快照、GC、fsck
        │
 internal/btree       唯一的元数据载体：CoW B+ 树（17 字节定长键）
        │
 internal/disk        4 KiB 块、CRC32C 校验、AES-256-GCM 密封、镜像扩容
```

1. **一切元数据都在这棵树里**（inode / extent / 目录项 / 快照 / 去重索引共用一棵 B+ 树，靠键的首字节区分）。
2. **写入只改内存**，提交时把脏节点自底向上写到**新**块，最后原子切换根指针 → 一次提交就是一次事务，崩溃后旧根完好，**不需要日志重放**。
3. **空间靠可达性回收**：不维护持久化位图或引用计数，挂载时从"当前根 + 所有快照根"走一遍，走不到的块就是垃圾。所以挂载 = 一次完整 GC，永远不会因为计数错乱丢数据。
4. **快照 = 记录一个根指针**，O(1)，和数据量无关。
5. **每个块自带校验和**，双副本模式下坏块可被另一份替换（自愈）。

完整推演见 [`docs/DESIGN.md`](docs/DESIGN.md)，磁盘格式见 [`docs/FORMAT.md`](docs/FORMAT.md)。

---

## 6. 测试

```bash
go test ./...                 # 全部（约 4 秒）
go test ./internal/btree -v   # B+ 树：随机操作对拍 + 提交重开 + 范围扫描 + 深层分裂
go test ./internal/fs -v      # 文件语义 / 压缩 / 去重 / 快照 / 加密 / 自愈 / 掉电重放 / GC / 扩容
./tests/e2e.sh                # 命令行端到端演练（11 步，会打印真实数据）
./tests/bench.sh              # 只跑性能基准
./tests/crash.sh              # 每轮写到一半 kill -9，验证重开/内容/体检三件事
make crash ROUNDS=30          # 同上，轮数可调
make stress SEED=3 STEPS=200  # 随机压测：随机 put/cp/cp -r/rm/mv，收尾导出整卷逐字节比对
make audit                    # 全量行为审计：106 项异常路径 + 坏镜像 + 边界参数，一次报全部问题
./examples/tour.sh            # 五分钟体验脚本（演示 + 讲解）
```

已覆盖的关键场景：

- B+ 树与参考模型对拍：4 组随机种子 × 4000 次操作，每 400 次"提交 + 重新打开"后全量比对；键序、分隔键、节点容量不变量每次操作都检查
- 覆盖写比旧值大导致节点溢出、删除后合并兄弟节点、根收缩、深层分裂级联
- 稀疏写（写到 10 MiB 位置）、截断、跨 chunk 部分写（读-改-写）
- 快照隔离与回滚、回滚后重新打开仍正确
- 加密卷：无口令拒绝、错口令拒绝、镜像中无明文
- 双副本自愈；单副本损坏被检出并定位
- 随机操作一致性：8 组种子 × 100 次增删改/快照/GC，每 10 步回读全部文件逐字节比对
- 脏去重索引：索引指向已被重分配成树节点的块时，写入靠**内容校验**判定未命中，不会把节点数据写进文件
- 覆盖式重命名：目标文件被替换、旧目录项不残留；非空目录拒绝被覆盖
- 非法文件名：超长、含 `/`、`NUL`、`.`、`..` 一律拒绝，导出时对外来镜像再做一次白名单检查
- 目录删除不留残渣：`rm -r` 后只剩根 inode；`fsck` 会报出孤儿 inode 与链接数不符，`--repair` 能清掉
- 移动环路：目录不能移进自己的子树（含 `..` 绕法），拒绝而不是造出不可达的环
- 事务失败可续用：写爆盘导致提交失败后，内存树退回已提交状态、本次分配的块全部退回，后续写入照常
- 流式读写：`WriteFrom` / `ReadTo` 逐记录处理，配合 CLI 实测 190 MiB 文件峰值 33 MB 内存

---

## 7. 已知局限（照实写）

| 局限 | 影响 | 计划 |
|---|---|---|
| FUSE 层只做了编译验证 | 本机无 `/dev/fuse`，未做真实挂载测试 | 在装了 fuse3/macFUSE 的机器上验证后标记稳定 |
| 记录大小固定 4048 B | 大文件元数据条目多，4 KiB 小块写只有 ~21 MiB/s | v0.2 支持 4 KiB–1 MiB 可调记录（需改 extent 描述符） |
| 无内核模块 | 拿不到页缓存直通等收益 | 可选：Linux 只读内核驱动（格式已是公开规范） |
| 一次只有单写者 | 同一进程内写事务串行；跨进程用镜像文件锁排队（5 秒超时） | v0.2 引入按 inode 的细粒度锁 |
| Windows 的锁是锁文件 | 进程被强杀会残留 `.lock`，错误信息里给出删除提示 | 换用 LockFileEx |
| 无 RAID-Z / 校验盘 | 只能双副本，不能 N+1 | 磁盘组 + 校验块 |
| 无配额、reflink、在线 fsck | — | 路线图 |
| POSIX 语义不完整 | 无 `O_APPEND` 原子性、无文件锁、无 `renameat2` 全部标志 | FUSE 层按需补齐 |
| 空间延迟回收 | 删除的空间要 `gc`（或下次打开）才释放；写满前会自动回收一次，但活跃数据多时仍会有写时复制带来的额外占用 | 引入按 inode 的引用计数，做到提交即回收 |
| 每次提交多一次落盘 | 事务日志让每次提交多写一块 + 一次 fsync（实测仍在噪声内），换来掉电可补齐 | 批量提交时可合并日志写 |
| APFS 只读，且读不了 FileVault 加密卷 | 能浏览/导出/导入 Mac 的盘，但改不了，加密卷要口令（本版本未并解锁器） | 下一轮并 AES-XTS + keybag 解锁 |

---

## 8. 目录结构

```
MergeDrive/
├── cmd/mdrive/           CLI（含 mount_fuse.go / mount_nofuse.go 两种构建）
├── internal/disk/      块设备层：密封、CRC32C、AES-GCM、PBKDF2、内存设备
├── internal/btree/     CoW B+ 树：定长键、虚拟块号、提交与合并
├── internal/fs/        文件系统：超级块、inode、目录、extent、压缩、去重、快照、GC、fsck
├── internal/apfs/      APFS 只读解析（容器/卷/目录/文件/快照，来自 apfslens，MIT）
├── third_party/lzfse/  纯 Go 的 LZFSE/LZVN 解码器（APFS 压缩文件用，免 cgo）
├── cmd/mdrive/ui.go      图形界面后端（HTTP + REST，go:embed 内嵌前端）
├── cmd/mdrive/ui_assets/ 图形界面前端（单文件 HTML/CSS/JS，无外部依赖）
├── docs/CLI.md         命令行参考（含每种子命令与常见错误）
├── docs/UI.md          图形界面说明（参数、界面能力、HTTP 接口与状态码）
├── docs/APFS.md        读 Mac 的 APFS 盘（能力、只读保证、边界）
├── packaging/          Windows 双击启动器（.cmd / 桌面快捷方式脚本）
├── docs/DESIGN.md      设计推演与取舍
├── docs/FORMAT.md      磁盘格式规范 v1
├── tests/e2e.sh        命令行端到端演练
├── examples/tour.sh    五分钟体验脚本
├── CHANGELOG.md        版本记录
├── docs/SECURITY.md    威胁模型、加密块格式、nonce 复用与 harden
└── scripts/build-all.sh 六平台交叉编译
```

## 9. 可以直接上手的几种用法

每条都只用 `mdrive` 一个命令，不需要装驱动、不需要 root：

| 想干的事 | 一句话做法 |
|---|---|
| 把一堆资料压成**一个可加密的归档文件**，拷到任何机器都能读 | `mdrive mkfs a.mxfs --size 8G --pass 口令` → `mdrive put` 逐个放进去 → 带走 `a.mxfs` 这一个文件 |
| 在 Windows 上读 Linux 做出来的卷 | `mdrive.exe export a.mxfs D:\导出` ，得到普通文件夹，不做任何挂载 |
| 升级前留个"后悔药" | `mdrive snap a.mxfs create 升级前`，出问题 `mdrive snap a.mxfs rollback 1`，1 秒回到原点，不占额外空间 |
| 给重要文件加一份镜像副本 | 建卷时 `--replicas 2`，某天盘上出现坏块，`mdrive get` 会自动用另一份修好，`mdrive fsck` 依旧报健康 |
| 验证备份有没有悄悄坏掉 | `mdrive fsck a.mxfs`，它会逐块校验 CRC 并指出 `ino/chunk/副本`，坏在哪一行都告诉你 |
| 空间被删掉的文件占着 | `mdrive gc a.mxfs`，回收量会直接打印出来 |

## 10. 许可

MIT。

---

## English

**MergeDrive** is a user-space filesystem with **one on-disk format readable on Linux, macOS and Windows** through the same single-binary CLI (no kernel module, no driver, no root).

What it gives you: copy-on-write B+ tree (single root pointer, atomic commit, no journal replay), O(1) snapshots and instant rollback, block-level deduplication (content-verified before reuse), transparent deflate compression, per-block CRC32C, optional 2-way replication with read-side self-healing, AES-256-GCM full-disk encryption, online grow, sparse files, hard/symbolic links, xattrs, `fsck` that can pinpoint `ino/chunk/replica`, and reachability-based GC instead of reference counting.

Cross-system access has three paths: the CLI itself, `mdrive export` (projects the volume into a plain directory tree, works on Windows without WinFsp), and an optional FUSE mount on Linux/macOS.

Build: `make build` (Go 1.27.1; the APFS reader pulls `blacktop/go-apfs` + a pure-Go LZFSE decoder, everything else is stdlib). Test: `make test`, `make e2e`. Format spec: `docs/FORMAT.md`. Design rationale: `docs/DESIGN.md`. CLI reference: `docs/CLI.md`. GUI: `docs/UI.md`. APFS reader: `docs/APFS.md`.

Known limits, stated plainly: the FUSE layer is compile-verified only on the build machine (no `/dev/fuse` there), record size is fixed at 4048 B, and there is a single writer per volume (concurrent processes queue on a file lock rather than writing in parallel). The APFS reader is **read-only** and does not handle FileVault-encrypted volumes yet.
