# Windows 真机验收清单（v0.1.25）

这份清单只做一件事：在真实 Windows 11 上把「双击就能用的文件管理器」和「读 Mac 的 APFS 盘」验一遍。
每步都有**预期**。不符合就把该步的命令和完整报错贴回来，不用自己判断是不是 bug。

准备：建一个测试目录，把 `mdrive-windows-amd64.exe` 放进去（比如 `E:\MergeDrive-Test\`）。

```powershell
mkdir E:\MergeDrive-Test -Force
cd E:\MergeDrive-Test
# 把 mdrive-windows-amd64.exe 拷进来后，先解除"从网上下载"的锁定，再核哈希
Unblock-File .\mdrive-windows-amd64.exe
Get-FileHash .\mdrive-windows-amd64.exe -Algorithm SHA256
```

预期：哈希与 Release 里 `SHA256SUMS` 的 `mdrive-windows-amd64.exe` 那行一致。
包里那个 `MergeDrive-Studio.exe` 就是 Release 的 `MergeDrive-Studio-amd64.exe`（只改了名字，字节完全一致），
核对时对 `MergeDrive-Studio-amd64.exe` 那一行即可（哈希以本版 `SHA256SUMS` 为准）。

---

## 1. 双击就开（30 秒，本轮新能力）

在资源管理器里**直接双击** `MergeDrive-Studio.exe`。

预期：

- **不弹黑窗**（GUI 子系统），浏览器自动打开 `http://127.0.0.1:8388/`，看到文件列表界面；
- 任务栏 / 任务管理器里能看到一个带 M 图标的 `MergeDrive-Studio.exe`；
- 默认卷在 `C:\Users\<你>\MergeDrive\studio.mxfs`，第一次自动新建 256 MiB。

**怎么退出**：界面左侧「维护」最下面 `⏻ 退出 Studio` → 确认 → 服务停、卷安全关闭（窄窗口在 `⋯` 面板里）。
如果启动失败（端口被占、卷损坏等），会弹一个消息框写原因，日志在 `%LOCALAPPDATA%\MergeDrive\studio.log`。

想要黑窗版（能看启动日志）就双击 `mdrive.exe`——它是同一个程序的控制台构建，不给参数也会直接开界面。

## 2. 大目录不卡（虚拟滚动，本轮新能力）

先造一批文件，再导入卷里看界面反应。另开一个 PowerShell：

```powershell
cd E:\MergeDrive-Test
# 造 20000 个小文件（约 20~40 秒）
$d = ".\many"; New-Item -ItemType Directory -Force $d | Out-Null
1..20000 | ForEach-Object { "x" | Out-File -Encoding ascii "$d\file-$_.txt" }
.\mdrive-windows-amd64.exe import .\studio.mxfs .\many /many
```

回浏览器，进入 `/many`，预期：

- 列表**立刻**出现，滚动条很长；
- 鼠标滚轮狂滚到底，界面不白屏、不卡顿（只渲染视口里那几十行）；
- 底栏显示这一层的项数与合计大小；
- 打开任务管理器看这个标签页，内存不应随滚动一直涨。

## 3. 多选与批量（本轮新能力）

在 `/many` 里：

1. 点第一行的复选框，再按住 `Shift` 点第十行 → 中间十行全选中，底部出现「已选 10 项 / 合计大小」；
2. 点表头左侧的复选框 → 整层全选，数字变成 20000；
3. 选 3 个文件 → 点「打包下载」→ 浏览器收到一个 `.zip`，解开后 3 个文件都在；
4. 选 2 个文件 → 「移动到…」填 `/batch-test` → 确认后那两个文件从 `/many` 消失、在 `/batch-test` 里出现；
5. 选 2 个文件 → 「删除」→ 有二次确认，确认后消失；
6. 点「取消」→ 选择清空。

## 4. 整卷搜索（本轮新能力）

在搜索框输入 `file-19994`，按 **Enter**（要回车，不只是输入）。

预期：

- 顶部出现横幅「搜索：file-19994（1 项）」；
- 结果行显示文件名**和它所在的目录** `/many`；
- 点这一行 → 跳到 `/many` 并选中该文件；
- 点横幅右侧的「退出搜索」回到普通目录视图。

再试：输入 `zzz-不存在-zzz` 回车 → 横幅显示 0 项，不报错。

## 5. 上传断点续传（本轮新能力）

```powershell
cd E:\MergeDrive-Test
fsutil file createnew .\big20m.bin 20971520   # 20 MiB
```

在浏览器里把 `big20m.bin` 拖进窗口。

预期：

- 进度条走到 100%，toast 提示上传完成；
- 列表里出现 `big20m.bin`，大小 20.0 MiB；
- 点它的「下载」，拿回来的文件哈希与源文件一致：

```powershell
Get-FileHash .\big20m.bin, .\Downloads\big20m.bin -Algorithm SHA256
```

**真正验续传**：再拖同一个文件进来，进度条走到一半时按浏览器「停止」或刷新页面（F5），然后**再拖一次同一个文件**。

预期：第二次从已收到的部分接着传（进度条起点不是 0%），最终文件完整、哈希一致；不会出现两个同名文件或损坏文件。

## 6. APFS：读 Mac 的盘（本轮新能力）

把任意一个 Mac 上来的 `.dmg` 放到 `E:\MergeDrive-Test\`，界面上点「外接磁盘」按钮：

1. 路径填 `E:\MergeDrive-Test\你的.dmg`，口令留空，点「打开」；
2. 预期：提示读到 N 个卷，出现卷切换下拉；
3. 浏览目录，点文件看大小/预览；
4. 点某一行的「导入」→ 文件进当前目录，下载出来与原文件哈希一致。

命令行等价：

```powershell
.\mdrive-windows-amd64.exe apfs info .\你的.dmg
.\mdrive-windows-amd64.exe apfs ls .\你的.dmg / -l
.\mdrive-windows-amd64.exe apfs extract .\你的.dmg / --to .\frommac
```

预期：能列出卷名、块大小；`ls -l` 里时间是**正常年份**（不是 1970，也不是 2057）。
若这个 dmg 是 FileVault 加密的，会明确报「这是加密的 APFS 卷（FileVault），需要口令才能读；本版本不带解锁模块」——**已知边界**，不是 bug。

## 7. 窄窗口 / 手机宽度

把浏览器窗口拖窄到约 400px。

预期：只剩「名称 + 大小」两列；点一行弹出操作面板（打开/移动/重命名/选择/删除）；右上角 `⋯` 里能找到**上传文件、上传文件夹、新建文件夹、上一级**（窄屏下被收进面板了）。

## 8. 命令行等价（不想用界面时）

```powershell
# 指定卷开界面、指定端口、不开浏览器
.\mdrive-windows-amd64.exe ui .\t1.mxfs --addr 127.0.0.1:8399 --no-open

# 基本读写
.\mdrive-windows-amd64.exe mkfs .\t1.mxfs --size 256M --casefold
"hello windows" | Out-File -Encoding utf8 .\a.txt
.\mdrive-windows-amd64.exe put .\t1.mxfs .\a.txt /a.txt
.\mdrive-windows-amd64.exe cat .\t1.mxfs /a.txt
.\mdrive-windows-amd64.exe ls .\t1.mxfs -l /

# 中文 / emoji / 长名字
.\mdrive-windows-amd64.exe mkdir .\t1.mxfs /中文/二级 -p
.\mdrive-windows-amd64.exe put .\t1.mxfs .\a.txt "/中文/二级/文件 🚀.txt"
.\mdrive-windows-amd64.exe ls .\t1.mxfs /中文/二级

# 体检与快照
.\mdrive-windows-amd64.exe fsck .\t1.mxfs
.\mdrive-windows-amd64.exe snap create .\t1.mxfs
.\mdrive-windows-amd64.exe snap list .\t1.mxfs
```

预期：中文/emoji 原样列出，不出现 `?`；`fsck` 报健康。

## 9. 当网络盘用（可选）

```powershell
# 窗口 A（别关）
.\mdrive-windows-amd64.exe webdav .\t1.mxfs --addr 127.0.0.1:8099 --user me --http-pass Test1234!

# 窗口 B
net use Z: \\127.0.0.1@8099\DavWWWRoot /user:me Test1234! /persistent:no
dir Z:\
net use Z: /delete
```

预期：`Z:` 能列出卷里的文件。资源管理器走 HTTP WebDAV 偶尔提示"无法访问"，重试或用 `net use` 即可。

## 10. 强杀 / 掉电

界面正在传大文件时，直接结束进程：

```powershell
Get-Process mdrive-windows-amd64 | Stop-Process -Force
```

重新打开：

```powershell
.\mdrive-windows-amd64.exe fsck .\studio.mxfs
.\mdrive-windows-amd64.exe ls .\studio.mxfs /many
```

预期：能打开、`fsck` 报健康；被中断的文件要么不存在、要么完整，不出现半截乱码。

再补一条（v0.1.23 的修复）：往小卷里灌几千个小文件时**不应**假装"空间不足"。

```powershell
$d = ".\tiny"; New-Item -ItemType Directory -Force $d | Out-Null
1..3000 | ForEach-Object { "x" | Out-File -Encoding ascii "$d\t-$_.txt" }
.\mdrive-windows-amd64.exe import .\studio.mxfs .\tiny /tiny
.\mdrive-windows-amd64.exe info .\studio.mxfs
```

预期：3000 个全部导入成功，`info` 里的"已用"远小于卷容量（旧版本会在第几千个时报"空间不足"，而 `info` 只用了几个 MiB）。

---

## 记录表

| 步骤 | 结果 | 备注（耗时/报错原文） |
|---|---|---|
| 1 双击就开（无黑窗）+ 退出 | | |
| 2 2 万文件不卡 | | |
| 3 多选批量 | | |
| 4 整卷搜索 | | |
| 5 20 MiB 上传 + 续传 | | |
| 6 APFS 浏览/导入 | | |
| 7 窄窗口 | | |
| 8 命令行读写 | | |
| 9 WebDAV（可选） | | |
| 10 强杀后 fsck | | |

## 已知边界（省得当成 bug）

- **APFS 只读**，且**读不了 FileVault 加密卷**（本版本不带解锁模块）。
- `创建桌面图标.ps1` 首次运行可能撞 PowerShell 执行策略，用 `powershell -ExecutionPolicy Bypass -File .\创建桌面图标.ps1` 即可。
- 默认卷 256 MiB 只是试用手感；要更大就 `ui .\x.mxfs --create --size 8G`。


---

## v0.1.25 新增：三条命令顺手验一下

这三条都在同一个命令行窗口里跑（`mdrive.exe`），不需要界面。

### A. 卷内查找

```powershell
.\mdrive.exe mkdir t.mxfs /2026 -p
.\mdrive.exe put t.mxfs .\README.md /2026/照片-001.txt
.\mdrive.exe find t.mxfs 照片
.\mdrive.exe find t.mxfs '*.MD' -i -type f
```

预期：第一条 `find` 打出 `/2026/照片-001.txt` 和 `共 1 条`；第二条能命中 `.md` 文件（`-i` 忽略大小写）。

### B. 快照对比

```powershell
.\mdrive.exe snap t.mxfs create before
.\mdrive.exe put t.mxfs .\README.md /2026/新文件.txt
.\mdrive.exe rm t.mxfs /2026/照片-001.txt
.\mdrive.exe diff t.mxfs 1
```

预期：输出 `+ /2026/新文件.txt`、`- /2026/照片-001.txt`、`共 3 处差异：新增 1、删除 1、修改 1`
（第三条是目录自身权限以外的变化；如果你看到 `~ /2026` 这种父目录行，说明版本不对，请贴回来）。

### C. 加密卷体检（重点）

```powershell
.\mdrive.exe mkfs v.mxfs --size 64M --pass 'winpass1234'
.\mdrive.exe put v.mxfs .\README.md /a.txt --pass 'winpass1234'
.\mdrive.exe harden v.mxfs --pass 'winpass1234' --check
.\mdrive.exe harden v.mxfs --pass 'winpass1234'
.\mdrive.exe cat v.mxfs /a.txt --pass 'winpass1234'
```

预期：`--check` 报「旧格式（盐为 0）0 个」（新卷本来就是新格式）；`harden` 打印重封块数；
最后 `cat` 原文一致。**如果你有 v0.1.24 或更早版本建的加密卷**，`--check` 会报出非 0 的旧块数，
跑一次不带 `--check` 的 `harden` 洗掉它——之后请只用 v0.1.25+ 的二进制读这个卷。

## v0.1.26 新增：usage 占用统计顺手验一下

```powershell
.\mdrive.exe mkdir t.mxfs /d -p
.\mdrive.exe put t.mxfs .\README.md /a.txt
.\mdrive.exe put t.mxfs .\README.md /d/b.txt
.\mdrive.exe usage t.mxfs /
.\mdrive.exe usage t.mxfs /d
```

预期：第一条 `usage /` 打印总大小、文件数（2）、目录数（2），下面列出 `a.txt` 和 `d/` 两项明细；
第二条只统计 `/d` 子树，只报 `b.txt`。
