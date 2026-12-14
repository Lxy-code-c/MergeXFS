# 版本记录

## v0.1.0 — 2026-12-14

首个可运行版本。一份磁盘格式，Linux / macOS / Windows 用同一个 CLI 读写。

**格式与引擎**
- 4 KiB 物理块，块头含逻辑块号、CRC32C、AES-256-GCM tag
- 写时复制 B+ 树作为唯一元数据载体，17 字节定长键，提交 = 原子切换根指针
- 未落盘新节点用虚拟块号寻址，分裂/合并时子指针不悬空
- 空间管理：可达性 GC（打开卷即一次全盘 GC），不维护引用计数或持久位图

**文件语义**
- 压缩（deflate level 1，flate 读写器池化复用）、块级去重、可选双副本自愈
- O(1) 快照、秒级回滚、在线扩容、稀疏文件、硬链接/符号链接/xattr
- 加密：AES-256-GCM，AD 绑块号防重排；PBKDF2-HMAC-SHA256 12 万轮
- fsck 可定位到 ino / chunk / 副本；`--repair` 在双副本时自动换副本

**命令行**
- `mkfs info ls stat cat put get mkdir rm mv chmod link symlink xattr-set xattr-get extents df fsck gc snap grow export import bench mount version`
- 全局参数 `--pass` / `--ro` 可出现在任意位置；口令也可用 `MXFS_PASS`

**修复**
- 去重索引指向已被重分配成树节点的块时导致内容污染 → 命中前逐字节校验候选块
- 覆盖式 `mv` 残留指向已回收 inode 的旧目录项 → 同步删除目标目录项
- 非法文件名（超长、含 `/`、`NUL`、`.`、`..`）未拦截，导出可能越出目标目录 → 写入侧拒绝 + 导出侧白名单
- `mxfs <cmd> img ... --pass` 位于位置参数之后被忽略 → 改为全位置扫描
- 错口令被报成"文件系统损坏" → 加密卷根节点解不开时返回"口令错误"

**已知局限**
- FUSE 层仅编译验证（构建机无 `/dev/fuse`）
- 记录大小固定 4048 B；单写者；无 RAID-Z / 配额 / reflink
