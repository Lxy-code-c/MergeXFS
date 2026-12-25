# 参与开发

这是个格式先行的项目：**磁盘格式（`docs/FORMAT.md`）是契约，实现可以换。** 提交前请确认没有破坏契约里写死的东西。

## 本地流程

```bash
make build      # 编出 ./mdrive
make test       # 单元测试（约 3 秒）
make e2e        # 命令行端到端演练（10 步，会打印真实数据）
make check      # 上面三件事 + gofmt + go vet，提交前跑这个
make fuse       # 带 FUSE 挂载的版本（需要 fuse3 / macFUSE）
./examples/tour.sh   # 五分钟体验：建卷→去重→快照→回滚→体检→导出→加密
```

## 三条不能破的不变量

1. **除超级块外，任何块写入后不再修改。** 所有修改都是"写新块 + 换指针"。快照、去重、校验和、崩溃一致性全部建立在这条上。
2. **提交等于一次原子换根。** 顺序必须是：写全部新块 → fsync → 写超级块（A/B 交替槽位）→ fsync。任何时候掉电，磁盘上只能是完整的旧状态或完整的新状态。
3. **地址空间里的块，只有从"当前根或任一快照根"可达才算活。** 加任何新结构（索引、缓存、位图）时都要回答：GC 怎么知道它引用的块还活着？

## 提交前自检

- [ ] `make check` 全绿
- [ ] 动了目录/复制/删除语义时，`make stress SEED=你改的种子 STEPS=200` 全绿（收尾会把整卷导出逐字节比对）
- [ ] 新增能力有测试；修 bug 先写能复现的测试，再修
- [ ] 改了磁盘格式 → 同步 `docs/FORMAT.md`，并考虑老镜像怎么办（`version` 只增不改）
- [ ] 改了命令行 → 同步 `docs/CLI.md` 和 `cmd/mdrive/main.go` 里的 usage 文本
- [ ] 有性能改动 → 附 `mdrive bench` 前后数字，说明测试环境

## 代码地图

| 目录 | 职责 |
|---|---|
| `internal/disk` | 4 KiB 块、CRC32C、AES-256-GCM 密封、PBKDF2、镜像文件锁 |
| `internal/btree` | CoW B+ 树：定长键、虚拟块号、分裂/合并/分隔键维护 |
| `internal/fs` | 文件语义：inode、目录、extent、压缩、去重、快照、GC、fsck |
| `cmd/mdrive` | 命令行；`mount_fuse.go` / `mount_nofuse.go` 是两种构建 |
| `tests` `scripts` `examples` | 端到端演练、基准、交叉编译、体验脚本 |

## 报 bug 请带上

- `mdrive version` 输出、操作系统与架构
- 复现命令序列（越短越好）
- 如果能复现：`mdrive fsck <镜像>` 的完整输出
- 涉及镜像体积/镜像本身时，优先用 `--size 8M` 的小镜像复现，避免上传大文件

## 提交信息

一行说清做了什么，必要时正文写"为什么"。格式参考 `CHANGELOG.md` 的风格：先结论，再细节。
