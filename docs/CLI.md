# 命令行参考

`mdrive` 是一个单文件可执行程序，所有操作都直接作用在一个镜像文件上，不需要挂载、不需要 root。

```
mdrive <子命令> <镜像> [参数...]
```

- 全局参数 `--pass <口令>`、`--ro` 可以放在**任意位置**（子命令前、后、位置参数中间都行）。
- 口令也可以走环境变量：`export MDRIVE_PASS=...`。
- `--ro` 是硬性只读：任何写操作（`put` / `rm` / `cp` / `mv` / `snap` / `chmod` / `fsck --repair` 等）立即返回 `错误: 只读: 镜像以 --ro 方式打开，不能写入`，镜像一个字节都不会变。
- 成功退出码 `0`，任何错误退出码 `1`，错误信息写到 stderr，形如 `错误: ...`。
- 镜像被另一个进程占用时，命令会排队等待最多 5 秒，超时报 `镜像正被另一个进程使用（等待 5 秒仍未释放）`。

---

## 建卷

| 命令 | 说明 |
|---|---|
| `mdrive mkfs <镜像> --size 64M` | 创建卷。`--size` 支持 `64K`/`64MB`/`64 MiB`/`1.5GiB`/`2T`（大小写与空格都随意），最小 256 KiB |
| `--label 归档卷` | 卷标（≤32 字节），`mdrive info` 能看到 |
| `--no-compress` | 关闭透明压缩 |
| `--no-dedup` | 关闭块级去重 |
| `--replicas 2` | 每个数据块存两份（坏块读取时自愈），**树节点也存两份**（正本 2k、镜像 2k+1，坏一个自动顶上），元数据占用也随之翻倍 |
| `--pass 口令` | 创建加密卷（AES-256-GCM，**至少 8 个字符**，短口令直接拒绝） |
| `-f` | 覆盖已存在的镜像文件 |

示例：

```bash
mdrive mkfs backup.mxfs --size 64G --label 归档卷 --replicas 2
mdrive mkfs vault.mxfs --size 4G --pass '正确马电池订书钉'
```

## 图形界面

不想敲命令就看界面：`mdrive ui <镜像>` 会在本机起一个小服务并自动打开浏览器，文件列表、拖拽上传、预览、快照、体检、扩容都在里面。默认只监听 `127.0.0.1`，界面的完整说明见 [UI.md](UI.md)。

```bash
mdrive ui                                 # 不给镜像：用 ~/MergeDrive/studio.mxfs（没有就新建）
mdrive ui disk.mxfs                       # 打开已有卷（http://127.0.0.1:8388/）
mdrive ui new.mxfs --create --size 4G     # 卷不存在就新建
mdrive ui vault.mxfs --pass 口令 --ro      # 加密卷 + 只读给别人看
mdrive ui disk.mxfs --addr 0.0.0.0:8388 --user me --http-pass 强口令   # 局域网共享（必须带认证）
```

Windows 上双击 `mdrive.exe` 就是这个效果：不带参数运行会直接开界面（不是终端时仍打印帮助，不会挂住）。
想双击不弹黑窗就用同目录的 `MergeDrive-Studio.exe`（GUI 子系统版，同一个程序，见 [UI.md](UI.md)）。

## 读 Mac 的 APFS 盘

`mdrive apfs` 能读 APFS 容器：裸分区镜像、带 GPT/APM 的整盘镜像、压缩 `.dmg`、以及整盘设备，
**只读，不写回源盘**。完整说明见 [APFS.md](APFS.md)。

```bash
mdrive apfs info   disk.dmg                 # 这块盘里有几个卷
mdrive apfs ls     disk.dmg / -l            # 列根目录（-l 带大小与时间）
mdrive apfs cat    disk.dmg /README.md      # 打印一个文件
mdrive apfs extract disk.dmg /Users/me --to ./导出    # 导到本地目录
mdrive apfs import  disk.dmg /Users/me my.mxfs /frommac   # 整棵搬进 MergeDrive 卷
mdrive apfs snaps  disk.dmg                 # 快照列表
```

| 开关 | 说明 |
|---|---|
| `--vol N` | 第几个卷（默认 0） |
| `--pass 口令` | 加密 dmg 的口令（FileVault 加密的 APFS 卷本版本读不了） |
| `--all` | 连 `.` 开头的隐藏项一起列 |
| `--to 目录` | `extract` 的落地目录 |

## 当网络盘用（WebDAV）

不想装 FUSE、没有 root，也能把卷挂成网络盘——Windows 资源管理器、macOS Finder、rclone、RaiDrive 都直接支持 WebDAV。

```bash
mdrive webdav disk.mxfs --addr 127.0.0.1:8080            # 本机浏览器/命令行直接访问
mdrive webdav disk.mxfs --addr 0.0.0.0:8080 --user me --http-pass 强口令   # 给别的机器用
mdrive webdav disk.mxfs --addr 127.0.0.1:8080 --ro        # 只读分享
mdrive webdav disk.mxfs --addr 0.0.0.0:8080 --allow-anonymous  # 内网匿名共享（默认禁止对外匿名）
```

| 参数 | 说明 |
|---|---|
| `--addr IP:端口` | 监听地址，默认 `127.0.0.1:8080`；写 `:0` 会自动挑空端口并打印出来 |
| `--user` / `--http-pass` | 基本认证，两个必须一起给；不给就是匿名可读写（只建议绑定 127.0.0.1） |
| `--pass` | 加密卷的口令（别和 `--http-pass` 混了） |
| `--ro` | 只读 |

集合语义按 RFC 4918 走：`DELETE` 一个非空目录会**递归删干净**；`COPY` 目录默认深复制，带 `Depth: 0` 只建同名空目录；把目录 `MOVE`/`COPY` 到自己子孙里直接 `409`；`PUT` 到目录上 `405`；支持 `If-Match` / `If-None-Match`（`If-None-Match: *` 是"只在不存在时创建"）；`GET` 遇到符号链接会跟随（最多 8 跳，成环给 `508`，目标不存在给 `404`）。

传输是**流式**的：`GET`/`PUT` 都只占一个 4 KiB 块的缓冲，下 4 GiB 文件也不会把内存吃满。

支持的方法：`OPTIONS`、`GET`/`HEAD`（含 `Range` 断点续传）、`PUT`、`DELETE`、`MKCOL`、`PROPFIND`（`Depth: 0/1`）、`COPY`、`MOVE`（`Overwrite: T/F`）、`LOCK`/`UNLOCK`、`PROPPATCH`。

各系统怎么连：

- **Windows 11**：`net use Z: \\127.0.0.1@8080\DavWWWRoot /user:me 强口令`（"映射网络驱动器"里填 `http://127.0.0.1:8080/` 也行）。注意 Explorer 默认要求 HTTPS，走 http 时需要允许基本认证或改用回环地址。
- **macOS**：Finder「前往 → 连接服务器」填 `http://127.0.0.1:8080/`。
- **rclone**：`rclone config` 选 `webdav`，url 填上面地址即可 `rclone sync`。
- **手机**：Solid Explorer、Documents 等文件管理器选 WebDAV。

锁的语义（v0.1.18 起是真的拦人，不再只是发令牌）：

- `LOCK` 之后，任何没有正确令牌的 `PUT`/`DELETE`/`MOVE`/`PROPPATCH` 一律回 **423 Locked**；
  锁一个目录按 `depth=infinity` 处理，整棵子树都受保护
- 带令牌续期 `LOCK` 回**同一个令牌**（Office 续期时不会把自己锁在外面）
- 令牌不匹配的 `UNLOCK` 回 **409**，别人解不掉你的锁
- `LOCK` 一个还不存在的路径（lock-null）会建空文件并回 **201**
- 锁在服务端 1 小时过期，客户端崩溃不 UNLOCK 也不会永久占着

还需知道的边界：锁只在**本进程内**有效（重启即失效，不落盘）；`PROPPATCH` 一律回 `207 + 403`（不支持自定义属性，Finder 打标签不会因此挂掉）；认证是 HTTP 基本认证，跨网络请自己套 TLS 反向代理。

## 看

| 命令 | 说明 |
|---|---|
| `mdrive info <镜像>` | 版本、代次、卷标、UUID、容量与占用、特性开关、树高、快照数 |
| `mdrive ls <镜像> [路径] [-l]` | 列目录；`-l` 显示权限、链接数、大小、时间 |
| `mdrive stat <镜像> <路径>` | 单个 inode 的详情（类型、权限、大小、链接数、时间） |
| `mdrive df <镜像>` | 容量使用率（真实统计，来自可达性位图） |
| `mdrive extents <镜像> <路径> [--all]` | 文件的物理块映射：chunk 号、物理块号、副本号、是否压缩、原始/存储长度；默认只列 200 条并汇总空洞区间 |
| `mdrive version` | 打印版本（`make build` 会自动注入 git 版本号） |

## 读写

| 命令 | 说明 |
|---|---|
| `mdrive put <镜像> <本地文件> <目标路径>` | 导入文件（流式，内存占用与文件大小无关） |
| `mdrive get <镜像> <路径> <本地文件> [--dense]` | 导出文件。**稀疏文件默认保留空洞**（2 GiB 逻辑大小可能只占几 KiB 磁盘）；目标盘不支持空洞时加 `--dense` 写成实心 |
| `mdrive cat <镜像> <路径> [--limit 10M] [--force]` | 输出到 stdout，可直接接管道。超过 1 GiB 默认拒绝并提示 `--limit`/`get`，确认要全打加 `--force`；`--limit` 只读前 N 字节 |
| `mdrive mkdir <镜像> <路径> [-p]` | 建目录，`-p` 递归创建 |
| `mdrive rm <镜像> <路径> [-r]` | 删除；目录必须带 `-r`（空目录也一样），根目录拒绝删除 |
| `mdrive cp <镜像> <源> <目标> [-r]` | 复制；**数据块共享**（reflink 式，300 KB 文件只多占 8 KiB 元数据）；目录要 `-r`；目标必须不存在 |
| `mdrive mv <镜像> <旧> <新>` | 重命名/移动；目标是文件就覆盖，**目标是目录一律拒绝**（要放进去写 `/目录/名字`，免得歧义） |
| `mdrive chmod <镜像> <路径> 640` | 改权限（八进制） |
| `mdrive link <镜像> <已存在> <新路径>` | 硬链接（目录不行） |
| `mdrive symlink <镜像> <目标> <链接路径>` | 符号链接（可以悬空）；目标最长 4000 字节，超了直接报错而不是含糊的"键值过大" |
| `mdrive truncate <镜像> <路径> <新大小>` | 截断/扩展，**按字节精确**（不按块取整）；扩展出来的是稀疏空洞，不占数据块；截短时半块的尾巴会清零，不会把旧内容留到下次伸长 |
| `mdrive mkfs --casefold` | 建一个名字不区分大小写、按 NFD 比较的卷（macOS/Windows 写法视为同一个名字） |
| `mdrive xattr-set / xattr-get` | 扩展属性；小属性内联在 inode 里，大属性（几十 KB～16 MiB）自动分块外置，`--from <文件>` 从本地文件读值 |

### 复制为什么这么快

`cp` 不搬数据：新 inode 直接指向源文件同一批 extent（数据块不可变，改任一份都会写新块），所以耗时与文件大小无关、占用只增加 inode 与 extent 记录。复制出来的两份互相独立，改一份不影响另一份（写时复制），删除一份也不会带走另一份。限制：目标必须不存在（不做覆盖）、不能把目录复制进自己的子树（否则边遍历边写，永不停手）、根目录要用 `export` 而不是 `cp`、符号链接复制的是链接本身而不是它指向的内容。

```bash
mdrive cp disk.mxfs /big.iso /big-copy.iso      # 12 ms，占用几乎不变
mdrive cp disk.mxfs /docs /docs-backup -r       # 整个目录树（含权限 / xattr / 符号链接）
```

## 体检与空间

| 命令 | 说明 |
|---|---|
| `mdrive fsck <镜像>` | 全卷体检：树结构、分隔键、每条记录可解码、目录项指向的 inode 存在、链接数相符、数据块 CRC。输出一行结论 + 计数 |
| `mdrive journal <镜像>` | 看事务日志：空 / 待生效 / 陈旧；掉电补齐就靠它 |
| `mdrive fsck <镜像> --repair` | 修复能修的部分：删孤儿 inode、修 nlink、双副本时用另一份覆盖坏块、补写树节点镜像；**根节点读不出来时回退到另一个超级块槽里上一代次的树**（会明说丢掉了最后一次写入） |
| `mdrive gc <镜像>` | 回收不可达块并剪掉失效的去重索引；打印回收块数与前后占用 |
| `mdrive scrub <镜像>` | 只读巡检：逐块核对已引用数据块/扩展属性块的校验和，列出坏块；不做破坏性修复，有错误返回非零 |
| `mdrive grow <镜像> 128M` | 在线扩容（镜像文件必须已经这么大，否则报错并说明） |

> 空间是"延迟回收"的：删除文件后，下一次打开卷（任何一条命令）都会做一次可达性遍历，不可达块立刻被收回；`mdrive gc` 只是把这件事显式做一遍并打印数字。

## 快照

| 命令 | 说明 |
|---|---|
| `mdrive snap <镜像> create <名称>` | 打快照，O(1)，和数据量无关 |
| `mdrive snap <镜像> list` | 列出快照（ID、名称、代次、时间） |
| `mdrive snap <镜像> rollback <id>` | 回滚到该快照，秒级；快照本身保留，可以再切回去 |
| `mdrive snap <镜像> rm <id>` | 删除快照记录，空间由 GC 回收 |
| `mdrive snap <镜像> keep <n>` | 只保留最新 n 个快照，更早的逐个删除；个数不足不报错，负数参数拒绝 |
| `mdrive snap <镜像> usage <id>` | 统计该快照引用的去重数据块，以及其中被快照单独保住、删掉后 GC 才能收回的块数 |

> 回滚只还原**文件**，不还原快照账本：已删除的快照不会因为回滚而复活，编号也不会复用（`#1` 删了就永久空着）。

## 换口令

加密卷的数据密钥是随机生成的，用口令派生的 KEK 包在超级块的"钥匙槽"里，所以换口令只重包 32 字节、**数据块一个都不用重写**（不存在"整卷重写到一半掉电、卷半新半旧"的窗口）。

```bash
mdrive rekey vault.mxfs --pass '旧口令' --new-pass '新口令'
```

| 要点 | 说明 |
|---|---|
| 新口令立刻生效 | 旧口令在 `rekey` 返回后就打不开了 |
| 新口令至少 8 个字符 | 短口令直接拒绝 |
| 没加密的卷 | 明确报"没有加密，没有口令可换"（要加密请 `mkfs --pass` 新建） |
| 老卷自动升级 | v1 老卷第一次 `rekey` 会顺带升级成钥匙槽格式（v2），同样是只重包、不动数据 |

## 恢复码（忘记口令也能打开）

加密卷可额外生成一份**恢复码**：用恢复码派生的 KEK 把数据密钥再包一份存进超级块的第二钥匙槽。
卷上不落恢复码明文，只在生成时打印一次，需要手抄/拍照保存。

```bash
mdrive recover-setup vault.mxfs --pass '口令'     # 生成恢复码
mdrive cat vault.mxfs /f.txt --recovery '恢复码'  # 忘记口令时凭恢复码打开
# 或环境变量 MDRIVE_RECOVERY=恢复码
```

| 要点 | 说明 |
|---|---|
| 只给恢复码也能开 | 不传 `--pass`、只传 `--recovery` 即可解密读取 |
| 口令优先 | 同时给口令和恢复码时，口令打不开才回退到恢复码 |
| 换口令不失效 | `rekey` 不动恢复槽（数据密钥没变），旧恢复码换口令后仍可用 |
| 错恢复码拒绝 | 24 位恢复码任一字符不对都报口令错误，不会泄露卷内容 |

## 坏块登记表

`fsck --repair` 巡检时发现救不回来的单副本坏块，会自动登记进持久化坏块表；这些块打开卷时
就标记占用，分配器之后不再挑它们。`badblocks` 命令查看已登记的坏块号。

```bash
mdrive badblocks vault.mxfs
```

| 要点 | 说明 |
|---|---|
| 只登记不搬移 | 单副本坏块内容救不回来，登记只保证不再把坏块分出去；旧 extent 仍指向坏块，读取按既有路径报错 |
| 双副本自愈优先 | 主副本坏了先由副本覆盖修复；修不好的那块才登记 |
| 容量上限 | 超级块内最多登记 256 块，超出留待下一轮巡检 |


## 卷内查找

| 命令 | 说明 |
|---|---|
| `mdrive find <镜像> 照片` | 名字**包含**关键词（不带通配符时的默认口径，比逼用户写 `*照片*` 顺手） |
| `mdrive find <镜像> '*.DOCX'` | 支持 `*` 与 `?` 通配（`path.Match` 语义，不跨目录） |
| `mdrive find <镜像> 报告 -i` | 忽略大小写 |
| `mdrive find <镜像> c -type d` | 只找目录；`-type f` 只找文件 |
| `mdrive find <镜像> '*' --max 50` | 最多 50 条；撞上限会同时给出结果和"结果可能不全"的提示 |

上限：5000 命中 / 20 万目录 / 64 层 / 关键词 128 字节。撞上限返回已找到的结果 + 一行提示，
而不是把几百万条路径塞进内存。

```bash
$ mdrive find 照片库.mxfs 照片
文件             4 B  2026-12-25 20:24  /2026/照片-001.txt
文件             4 B  2026-12-25 20:24  /旧/照片-002.txt
共 2 条
```

## 快照对比

| 命令 | 说明 |
|---|---|
| `mdrive diff <镜像> <快照 id>` | 快照与**当前内容**比较：`+` 新增、`-` 删除、`~` 修改（大小变化显示 `34 B → 40 B`） |
| `mdrive diff <镜像> <id> -q` | 只输出汇总 |

### usage（占用统计）

| 命令 | 作用 |
| --- | --- |
| `mdrive usage <镜像>` | 整卷统计：总大小、文件数、目录数、符号链接数，并列出顶层各项明细（按占用降序） |
| `mdrive usage <镜像> /d` | 只统计 `/d` 这棵子树；给单个文件就只报它自己 |

- 快照的树用独立的只读句柄打开，不临时替换当前根，所以**边读边对比不会影响正在进行的读写**。
- 目录的 mtime 因为"往里加了文件"而变化，**不算差异**——否则每次改动都会连带报一串父目录。

```bash
$ mdrive diff 照片库.mxfs 1
+ /2026/新照片.jpg                                      1.2 MiB
~ /2026/照片-001.txt                                     4 B → 19 B
- /旧/照片-002.txt                                          4 B
共 3 处差异：新增 1、删除 1、修改 1
```

## 加密卷体检与重封

老版本（≤v0.1.24）建的加密卷里，块头 nonce 盐恒为 0，同一个块重写会造成 GCM nonce 复用
（详见 [SECURITY.md](SECURITY.md)）。v0.1.25 起写入的块每块带新随机盐，但**老块不会自己变**：

| 命令 | 说明 |
|---|---|
| `mdrive harden <镜像> --pass 口令 --check` | 只体检：已占用块数、其中旧格式（盐为 0）多少块 |
| `mdrive harden <镜像> --pass 口令` | 逐块重封：内容不变、只换盐；可中断，重跑接着洗；幂等 |
| `mdrive harden <镜像> -q` | 不打印进度 |

> 注意：重封过的卷，`v0.1.24` 及更早的二进制读不了（新版本读老卷没问题）。升级请连工具一起更新。

## 跨系统取数

| 命令 | 说明 |
|---|---|
| `mdrive export <镜像> <本地目录> [-f] [--keep-junk] [--portable] [--xattrs] [--times]` | 把整卷投影成普通目录树（文件、目录、符号链接、权限都还原）。**目标非空默认拒绝**，`-f` 才合并覆盖；Windows 建不出来的字符按 `%XX` 转义；跨系统元数据（`.DS_Store` 等）默认跳过；导到 Windows/macOS 时自动避让大小写冲突（`~2` 后缀）、设备名（`CON` → `_CON`）、结尾点/空格。在 Linux 上可用 `--portable` 强制这套规则，提前整理好要拷去 Windows 的目录 |
| `mdrive import <镜像> <本地目录> <目标路径> [--keep-junk] [--xattrs] [--times]` | 把普通目录导入卷内（权限始终跟着源文件走）。默认跳过跨系统元数据：`.DS_Store`、`._*`、`.Spotlight-V100`、`.Trashes`、`System Volume Information`、`$RECYCLE.BIN`、`Thumbs.db`、`desktop.ini`、`pagefile.sys` 等；要保留加 `--keep-junk` |
| `mdrive mount <镜像> <挂载点>` | FUSE 挂载，需要 `-tags fuse` 构建；Linux 需 fuse3，macOS 需 macFUSE |

## 基准

```bash
mdrive bench <镜像> --size 32M     # 4 KiB / 64 KiB / 1 MiB 三种粒度的顺序写读
```

基准会先写入、再读回校验、最后删除；`--size` 是总数据量。

---

## 常见错误与含义

| 输出 | 原因 | 处理 |
|---|---|---|
| `错误: 文件系统已加密，需要口令` | 加密卷没给口令 | `--pass` 或 `MDRIVE_PASS` |
| `错误: 口令错误` | 口令不对（根节点解密失败） | 检查口令；数据本身没有损坏 |
| `错误: 空间不足（写时复制留下的旧节点要回收才有空间……）` | 卷真的满了：写时复制的旧节点块加上新数据已经占满 | 事务开始前会自动回收一次；还不成说明活数据就这么多，`mdrive gc` 后再看 `info`，确实满了就 `grow` 扩容 |
| `错误: 文件系统损坏: ... 块数据损坏（校验失败）` | 某块 CRC 不符且没有可用副本 | 有备份就恢复；`--replicas 2` 的卷会先尝试自愈 |
| `错误: 镜像正被另一个进程使用...` | 另一个 `mdrive` 正在改同一个镜像 | 等它结束；若是被强杀残留，按提示删锁文件 |
| `错误: 这个盘/镜像里没有可解析的 APFS 容器: ...` | 不是 APFS（HFS+/exFAT/随机文件），或分区被切坏了 | 确认盘型；压缩 dmg 才需要经 `apfs` 读，裸镜像直接读 |
| `错误: 这是加密的 APFS 卷（FileVault），需要口令才能读；本版本不带解锁模块` | 卷是 FileVault 加密的 | 本版本读不了；在 Mac 上先解密或导出 |
| `错误: 卷号 9 不存在（共 1 个可读卷）` | `--vol` 指到了不存在的卷 | 先 `mdrive apfs info` 看卷编号 |
| `错误: 镜像太小，至少 64 块（256KiB）` | `--size` 太小 | 至少 256 KiB |
| `错误: 目标大小不大于当前` | `grow` 传了更小的值 | 只支持扩容，不支持缩容 |

### 让扩展属性与时间跟着文件走

普通目录装不下扩展属性，macOS 的资源分支（几十 KB～MB）就存在这里。要跨系统搬完整文件：

```bash
mdrive export disk.mxfs /tmp/out --xattrs --times   # 每个目录多一份 .mxfs-meta.json
# 拷到 U 盘 / 网盘，到另一台机器
mdrive import other.mxfs /tmp/out /docs --xattrs --times
```

`.mxfs-meta.json` 只记录"该目录里哪些文件带属性、权限和修改时间"，值为 base64；不含这个开关时什么都不写，默认行为与以前一致。这个文件本身永远不会被导入成用户文件。

导入遇到重名时的口径（v0.1.18）：只有**字节完全一致**的名字才算"重跑"，照常覆盖/合并；
折叠后同名（`Report.txt` 与 `report.txt`、NFD 与 NFC 两种 `café.txt`）属于两个不同文件，
第二份自动改成 `report~2.txt` 并打印提示，重复导入会认领同一个 `~2` 名字，不会长成 `~3`、`~4`。
