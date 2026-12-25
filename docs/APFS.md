# 读 Mac 的 APFS 盘：`mdrive apfs`

把 Mac 的备份盘、Time Machine 盘、磁盘镜像直接读出来，**只读，一个字节都不写回**。
这条能力来自作者自己的 [apfslens](https://github.com/Lxy-code-c/apfslens)（MIT），
现在并进了 MergeDrive，所以 `mdrive` 一个二进制既能造/读自己的卷，也能读 Mac 的盘。

```bash
mdrive apfs info   disk.dmg              # 这块盘/镜像里有什么卷
mdrive apfs ls     disk.dmg /Users -l    # 列目录（-l 带大小与时间）
mdrive apfs cat    disk.dmg /Users/me/notes.txt
mdrive apfs extract disk.dmg /Users/me --to D:\mac导出      # 导到本地
mdrive apfs import  disk.dmg /Users/me  my.mxfs /frommac    # 直接灌进 MergeDrive 卷
mdrive apfs snaps  disk.dmg              # 这个卷的快照
```

| 开关 | 说明 |
|---|---|
| `--vol N` | 第几个卷（默认 0）。`info` 里会列出所有卷的编号 |
| `--pass 口令` | 打开**加密 dmg** 用的口令（见下方"边界"） |
| `--all` | 连 `.` 开头的隐藏项一起列 |
| `--to 目录` | `extract` 的落地目录（会在里面建一个以条目名命名的文件夹） |

## 能读什么

| 输入 | 支持 | 说明 |
|---|---|---|
| 裸 APFS 分区镜像（`.img`） | ✅ | 直接把分区切出来的那种 |
| 带 GPT / APM 分区表的整盘镜像 | ✅ | 自动找 `Apple_APFS` 分区（GUID `7C3457EF-…`） |
| 压缩 dmg（UDZO/UDBZ 等，`.dmg`） | ✅ | 经 UDIF 解码器摊平，自动挑 APFS 分区 |
| 整盘设备 | ✅ | Linux `/dev/sdX`、macOS `/dev/diskX`、Windows `\\.\PhysicalDriveN`（需管理员/读权限） |
| APFS 快照 | ✅ | `apfs snaps` 列表 |
| FileVault 加密卷 | ❌ 本版本 | 会明确报"这是加密的 APFS 卷"，不会假装成功 |
| HFS+ / exFAT | ❌ | 那不是 APFS |

`info` 的输出长这样（用仓库里的样本盘举例）：

```
容器 test.dmg
  大小 10.03 MiB · 块 4096 B · Linux 可读镜像，也能读块设备（/dev/sdX），需要相应读权限
  卷 1 个
  #   名称     角色     容量      已用      文件   目录  备注
  0   TEST     普通卷   9.99 MiB  24.00 KiB  1     0
```

## 只读是怎么保证的

不是"我们承诺不写"，是结构上写不了：

- 底盘以 `os.Open` 打开，持有的是只读文件描述符；
- 整个解析层只有 `ReadAt`，没有任何 `WriteAt` 路径；
- `import` 写的是 MergeDrive 卷，**不是**被打开的 APFS 盘；
- `--pass` 错的加密盘只会解密失败，不会污染原盘。

## 和 `mdrive import` 的区别

| 命令 | 方向 | 用途 |
|---|---|---|
| `mdrive apfs extract` | APFS → 本地目录 | 只是想拿出几个文件看看 |
| `mdrive apfs import` | APFS → MergeDrive 卷 | 想把 Mac 的资料整棵搬进自己的卷 |
| `mdrive import` | 本地目录 → MergeDrive 卷 | 已经从别处拿到文件了 |

`apfs import` 是边读边写（管道），不会把整个目录树读进内存；单个文件读失败只跳过它并在 stderr 报出来，不会让整次导入失败。

## 性能

解析走 APFS 的 B 树按需下钻，不扫描全盘：列一个目录只读它那几层节点，
所以 1 TB 的盘和 10 MB 的盘列目录一样快。读大文件按 extent 表顺序读，
中间没有解压/解密（未加密卷）这一层。

## 边界（写清楚，免得踩坑）

1. **FileVault 加密卷读不了**。要读它需要 AES-XTS 解锁 + keybag 解析，本版本没并入；遇到会直接报错而不是返回空目录。
2. **压缩 dmg 里的加密变体**（`encrcdsa`）同样打不开，提示需要口令但本版本没有解锁器。
3. APFS 的**压缩文件**（`decmpfs` 带 LZFSE/LZVN）在读取时会走纯 Go 解码器，绝大多数情况没问题；如果遇到不认识的压缩类型，会报错而不是给一坨乱码。
4. Windows 上打开整盘要管理员权限，否则 `os.Open` 会直接拒绝——这是系统的规矩，不是我们的限制。
5. 写操作（改名、删除、新建）在 APFS 上一概不支持。要改 Mac 上的东西，请用 Mac。

## 单测与审计

- `internal/apfs/apfs_test.go`：5 条，用仓库自带的 10 MiB 样本 dmg 跑"打开 → 列卷 → 列目录 → 读文件 → 区间读 → 坏输入"。
- `tests/audit.py apfs`：3 条，真启进程跑命令行：识别容器、导出/导入后 **sha256 一致**、坏输入全部非 0 退出且不 panic。
- Studio 的 APFS 面板另有 1 条审计（打开 dmg → 列目录 → 导入 → 下载回来比对字节）。
