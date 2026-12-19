# Windows 真机验收清单（v0.1.12）

这份清单只做一件事：在真实 Windows 上把“能不能当盘用”验一遍。
每步都有**预期**，不符合就记下来，别改步骤顺序。

准备：把 `mxfs-windows-amd64.exe` 放到 `E:\MergeXFS-Test\`，工作卷也建在这里。
在 PowerShell 里先核对哈希（可选但建议）：

```powershell
cd E:\MergeXFS-Test
Get-FileHash .\mxfs-windows-amd64.exe -Algorithm SHA256
# 与 Release 里 SHA256SUMS 中 windows-amd64 那行比对
```

---

## 1. 基本读写（1 分钟）

```powershell
.\mxfs-windows-amd64.exe mkfs .\t1.mxfs --size 256M --casefold
"hello windows" | Out-File -Encoding utf8 .\a.txt
.\mxfs-windows-amd64.exe put .\t1.mxfs .\a.txt /a.txt
.\mxfs-windows-amd64.exe cat .\t1.mxfs /a.txt
.\mxfs-windows-amd64.exe ls .\t1.mxfs -l /
```

预期：`cat` 输出 `hello windows`；`ls -l` 里大小、时间都对。

## 2. 中文 / emoji / 255 字名字

```powershell
.\mxfs-windows-amd64.exe mkdir .\t1.mxfs /中文/二级 -p
"x" | Out-File .\中文文件.txt -Encoding utf8
.\mxfs-windows-amd64.exe put .\t1.mxfs .\中文文件.txt "/中文/二级/文件 🚀.txt"
.\mxfs-windows-amd64.exe ls .\t1.mxfs /中文/二级
```

预期：名字原样列出来，不出现 `?` 或乱码。

## 3. 映射网络驱动器（关键项）

开一个 PowerShell 窗口，**别关**：

```powershell
.\mxfs-windows-amd64.exe webdav .\t1.mxfs --addr 127.0.0.1:8099 --user me --http-pass Test1234!
```

另开一个 PowerShell：

```powershell
net use Z: \\127.0.0.1@8099\DavWWWRoot /user:me Test1234! /persistent:no
dir Z:\
```

预期：`Z:` 能列出 `/a.txt`、`/中文`。

在资源管理器里做这几件事，全部应成功：

1. 复制一个 200 MB 文件进 `Z:\`，进度条走完
2. 直接双击打开一个 txt（用记事本）改内容并保存
3. 新建文件夹、改名、把文件夹拖进另一个文件夹
4. **删除一个非空文件夹**（右键 → 删除）
5. 从 `Z:` 复制文件回 `E:\`，内容一致

已知限制：资源管理器走 HTTP 的 WebDAV 偶尔会提示“无法访问”，换 HTTPS 或先用 `net use` 挂载即可；这不是本盘的错。

用完断开：

```powershell
net use Z: /delete
```

## 4. 断点续传与 Range

用 curl（Windows 10+ 自带）：

```powershell
curl.exe -u me:Test1234! -H "Range: bytes=0-99" http://127.0.0.1:8099/a.txt -o part.bin -w "%{http_code}`n"
```

预期：`206`，`part.bin` 100 字节。

## 5. 大文件（4 GiB，实测耗时）

```powershell
fsutil file createnew .\big4g.bin 4294967296
# 稀疏文件（只有 1 个 4 KiB 块有数据）：
fsutil sparse setflag .\big4g.bin
.\mxfs-windows-amd64.exe put .\t1.mxfs .\big4g.bin /big4g.bin
.\mxfs-windows-amd64.exe get .\t1.mxfs /big4g.bin .\back.bin
```

预期：`get` 打印“空洞 … 未占空间”，`back.bin` 逻辑 4 GiB、实际占用很小。

## 6. 强杀 / 掉电

拷贝文件到 `Z:\` 进行到一半时，直接结束服务进程：

```powershell
Get-Process mxfs-windows-amd64 | Stop-Process -Force
```

重新打开卷并 `fsck`：

```powershell
.\mxfs-windows-amd64.exe fsck .\t1.mxfs
.\mxfs-windows-amd64.exe ls .\t1.mxfs /
```

预期：能打开、`fsck` 报健康；被中断的文件要么是旧内容要么是新内容，不出现半截乱码。

## 7. 只读卷与口令

```powershell
.\mxfs-windows-amd64.exe mkfs .\enc.mxfs --size 64M --pass Test1234!
.\mxfs-windows-amd64.exe put .\enc.mxfs .\a.txt /a.txt --pass Test1234!
.\mxfs-windows-amd64.exe ls .\enc.mxfs / --pass wrong
```

预期：错口令明确报“口令错误”，不是 panic 或乱码。

## 8. 导出成普通目录（给 Windows 用）

```powershell
.\mxfs-windows-amd64.exe export .\t1.mxfs .\out --portable --times
dir .\out
```

预期：`a:b.txt` 变 `a%3Ab.txt`、`CON` 变 `_CON`、结尾点/空格变 `%2E`/`%20`，并在最后告诉你改了几个。

---

## 记录表

| 步骤 | 结果 | 备注（耗时/报错原文） |
|---|---|---|
| 1 基本读写 | | |
| 2 中文/emoji | | |
| 3 映射驱动器 + 删非空目录 | | |
| 4 Range 206 | | |
| 5 4 GiB 大文件 | | |
| 6 强杀后 fsck | | |
| 7 错口令 | | |
| 8 导出改名 | | |

任何一步不符合预期，把该步的命令和完整报错贴回来，我据此定位——不用自己判断是不是 bug。
