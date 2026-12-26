// mdrive 是 MergeDrive 的命令行工具：格式化、读写、快照、体检、压测、挂载。
package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"mergedrive/internal/disk"
	"mergedrive/internal/fs"
)

const usage = `MergeDrive (mdrive) — 跨系统统一文件系统

用法:
  mdrive mkfs <镜像> --size 64M [--pass 口令] [--no-compress] [--no-dedup] [--replicas 2] [--label 名称] [--casefold]
  mdrive info <镜像>
  mdrive ls   <镜像> [路径] [-l]
  mdrive stat <镜像> <路径>
  mdrive cat  <镜像> <路径> [--limit 10M] [--force]
  mdrive put  <镜像> <本地文件> <目标路径>
  mdrive get  <镜像> <路径> <本地文件> [--dense]
  mdrive mkdir <镜像> <路径> [-p]
  mdrive rm   <镜像> <路径> [-r]
  mdrive cp   <镜像> <源> <目标> [-r]     # 复制（数据块共享，几乎不占空间）
  mdrive journal <镜像>                     # 查看事务日志（掉电补齐用）
  mdrive mv   <镜像> <旧路径> <新路径>
  mdrive chmod <镜像> <路径> <八进制权限>
  mdrive link <镜像> <已存在路径> <新路径>
  mdrive symlink <镜像> <目标> <链接路径>
  mdrive truncate <镜像> <路径> <新大小>   # 截断/扩展（扩展部分是稀疏空洞）
  mdrive xattr-set <镜像> <路径> <属性名> <值> | --from <本地文件>
  mdrive xattr-get <镜像> <路径> <属性名> [--to 本地文件]
  mdrive extents <镜像> <路径> [--all]    # 打印数据块映射（诊断用）
  mdrive df   <镜像>
  mdrive fsck <镜像> [--repair]
  mdrive gc   <镜像>
  mdrive scrub <镜像>                      # 只读巡检：逐块核对校验和，列出坏块
  mdrive badblocks <镜像>                   # 列出已登记、不再分配的坏块
  mdrive snap <镜像> create <名称> | list | rm <id> | keep <n> | rollback <id>
  mdrive find <镜像> <名字或通配> [-i] [-type f|d] [--max 200]   # 卷里按名字找
  mdrive diff <镜像> <快照 id> [-q]        # 快照和现在比：新增/删除/修改
  mdrive usage <镜像> [路径]               # 统计目录/文件占用与文件数
  mdrive ui   <镜像> [--addr 127.0.0.1:8388] [--create --size 256M] [--no-open]   # 图形界面（不给镜像就用 ~/MergeDrive/studio.mxfs）
  mdrive apfs info|vols|ls|cat|extract|import|snaps <dmg|img|设备> …              # 读 Mac 的 APFS 盘（只读）
  mdrive rekey <镜像> --new-pass 新口令 [--pass 旧口令]
  mdrive recover-setup <镜像>              # 生成恢复码（第二钥匙槽）；打开用 --recovery 恢复码 或 MDRIVE_RECOVERY
  mdrive harden <镜像>                     # 加密卷逐块换 nonce 盐（修老卷的 nonce 复用）
  mdrive grow <镜像> <新大小>
  mdrive export <镜像> <本地目录> [-f] [--keep-junk] [--portable] [--xattrs] [--times]
  mdrive import <镜像> <本地目录> <目标路径> [--keep-junk] [--xattrs] [--times]
  mdrive bench <镜像> [--size 64M]
  mdrive mount <镜像> <挂载点>              # 需要 -tags fuse 构建
  mdrive webdav <镜像> [--addr 127.0.0.1:8080] [--user 用户 --http-pass 口令] [--ro]
                                          # 不用 root/FUSE，Windows/macOS 直接挂 WebDAV
  mdrive version                            # 打印版本

不给子命令直接运行会打开图形界面（双击 mdrive.exe 即可），默认卷在 ~/MergeDrive/studio.mxfs。

口令也可用环境变量 MDRIVE_PASS 提供。
`

// version 由构建脚本注入（-X main.version=...），源码直接运行时为 dev。
var version = "dev"

// bootStudio 由构建脚本注入（-X main.bootStudio=1）：专供 Windows 的 GUI 子系统版本
// "MergeDrive Studio.exe" 用——那种 exe 没有控制台，不能走"是不是终端"的判断，
// 一启动就必须直接开界面，出错也只能写日志 + 弹窗，不能只往 stderr 打印。
var bootStudio = ""

func main() {
	if bootStudio == "1" {
		fatalGUI(runStudioHeadless())
		return
	}
	if len(os.Args) < 2 {
		// 双击 mdrive.exe（或直接敲 mdrive）时：如果人在终端前面，就直接开 Studio；
		// 没人交互（脚本、管道、CI）就老老实实打印帮助，别挂在那儿等。
		if interactive() {
			fmt.Println("MergeDrive Studio 启动中……（帮助请看 mdrive help）")
			if err := cmdUI(nil); err != nil {
				fmt.Fprintf(os.Stderr, "错误: %v\n", err)
				os.Exit(1)
			}
			return
		}
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "version", "-v", "--version":
		fmt.Println("mdrive", version)
		return
	case "mkfs":
		err = cmdMkfs(args)
	case "info":
		err = withFS(args, func(f *fs.FS, rest []string) error { return cmdInfo(f) })
	case "ls":
		err = withFS(args, cmdLs)
	case "stat":
		err = withFS(args, cmdStat)
	case "cat":
		err = withFS(args, cmdCat)
	case "put":
		err = withFS(args, cmdPut)
	case "get":
		err = withFS(args, cmdGet)
	case "mkdir":
		err = withFS(args, cmdMkdir)
	case "rm":
		err = withFS(args, cmdRm)
	case "journal":
		err = withFS(args, func(f *fs.FS, _ []string) error { return cmdJournal(f) })
	case "cp":
		err = withFS(args, cmdCp)
	case "mv":
		err = withFS(args, cmdMv)
	case "chmod":
		err = withFS(args, cmdChmod)
	case "link":
		err = withFS(args, cmdLink)
	case "truncate":
		err = withFS(args, cmdTruncate)
	case "symlink":
		err = withFS(args, cmdSymlink)
	case "xattr-set":
		err = withFS(args, cmdXattrSet)
	case "xattr-get":
		err = withFS(args, cmdXattrGet)
	case "extents":
		err = withFS(args, cmdExtents)
	case "df":
		err = withFS(args, cmdDf)
	case "fsck":
		// --repair 才允许回退代次：普通打开不偷偷换成一个旧版本的树。
		if hasArg(args, "--repair") {
			err = withFSOpts(args, fs.OpenOptions{RecoverRoot: true}, cmdFsck)
		} else {
			err = withFS(args, cmdFsck)
		}
	case "scrub":
		err = withFS(args, cmdScrub)
	case "badblocks":
		err = withFS(args, cmdBadBlocks)
	case "gc":
		err = withFS(args, cmdGc)
	case "snap":
		err = withFS(args, cmdSnap)
	case "find":
		err = withFS(args, cmdFind)
	case "diff":
		err = withFS(args, cmdDiff)
	case "grow":
		err = cmdGrow(args)
	case "rekey":
		err = cmdRekey(args)
	case "recover-setup":
		err = withFS(args, cmdRecoverSetup)
	case "harden":
		err = withFS(args, cmdHarden)
	case "usage":
		err = withFS(args, cmdUsage)
	case "ui":
		err = cmdUI(args)
	case "apfs":
		err = cmdAPFS(args)
	case "export":
		err = withFS(args, cmdExport)
	case "import":
		err = withFS(args, cmdImport)
	case "bench":
		err = withFS(args, cmdBench)
	case "mount":
		err = cmdMount(args)
	case "webdav", "dav":
		err = cmdWebDAV(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		err = fmt.Errorf("未知命令: %s", cmd)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

// interactive 判断当前是不是连着终端（双击 exe 时为真，被管道/重定向时为假）。
func interactive() bool {
	st, err := os.Stdin.Stat()
	if err != nil || st == nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// normSizeUnit 统一大小写与单位：MiB/MiB/mib 都收，KB/K/MB/M/GB/G/TB/T 都收。
// 早期只认 M/GB 几种，结果 mkfs 自己的输出写着 "64 MiB"，用户照着敲回来却报
// "无法解析大小"，这种自相矛盾必须消掉。
func normSizeUnit(s string) string {
	// "64 MiB" 这种中间带空格的写法也收（df/mkfs 自己就这么打印）
	s = strings.ReplaceAll(strings.TrimSpace(strings.ToUpper(s)), " ", "")
	// 去掉 IEC 的 "i"：MIB -> MB、GIB -> GB；再交给后缀分支按 MB/M 处理
	if strings.HasSuffix(s, "IB") {
		s = strings.TrimSuffix(s, "IB") + "B"
	}
	return s
}

// parseByteSize 和 parseSize 的区别是"不按块向上取整"：
// 文件截断要的是精确字节数，2 字节就是 2 字节，不能悄悄变成 4 KiB。
func parseByteSize(s string) (int64, error) {
	orig := s
	s = normSizeUnit(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "KB"), strings.HasSuffix(s, "K"):
		mult = 1 << 10
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "K")
	case strings.HasSuffix(s, "MB"), strings.HasSuffix(s, "M"):
		mult = 1 << 20
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "M")
	case strings.HasSuffix(s, "GB"), strings.HasSuffix(s, "G"):
		mult = 1 << 30
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "G")
	case strings.HasSuffix(s, "TB"), strings.HasSuffix(s, "T"):
		mult = 1 << 40
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "T")
	case strings.HasSuffix(s, "B"):
		mult = 1
		s = strings.TrimSuffix(s, "B")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("无法解析大小 %q（支持 512、64K、64MB、8GiB 这类写法）", orig)
	}
	return int64(v * float64(mult)), nil
}

func parseSize(s string) (int64, error) {
	orig := s
	s = normSizeUnit(s)
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "K"), strings.HasSuffix(s, "KB"):
		mult = 1 << 10
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "K")
	case strings.HasSuffix(s, "M"), strings.HasSuffix(s, "MB"):
		mult = 1 << 20
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "M")
	case strings.HasSuffix(s, "G"), strings.HasSuffix(s, "GB"):
		mult = 1 << 30
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "G")
	case strings.HasSuffix(s, "T"), strings.HasSuffix(s, "TB"):
		mult = 1 << 40
		s = strings.TrimSuffix(strings.TrimSuffix(s, "B"), "T")
	case strings.HasSuffix(s, "B"):
		mult = 1
		s = strings.TrimSuffix(s, "B")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("无法解析大小 %q（支持 512、64K、64MB、8GiB 这类写法）", orig)
	}
	b := int64(v * float64(mult))
	if b%disk.BlockSize != 0 {
		b = (b/disk.BlockSize + 1) * disk.BlockSize
	}
	return b, nil
}

// splitArgs 把参数分成 flags 与位置参数，兼容 "mdrive mkfs img --size 64M" 写法。
func splitArgs(args []string) (flags, pos []string) {
	valueFlags := map[string]bool{
		"--size": true, "--pass": true, "--replicas": true, "--label": true,
		"-size": true, "-pass": true, "-replicas": true, "-label": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if valueFlags[a] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return
}

func cmdMkfs(args []string) error {
	fl := flag.NewFlagSet("mkfs", flag.ExitOnError)
	size := fl.String("size", "64M", "镜像大小，如 64M / 2G")
	pass := fl.String("pass", os.Getenv("MDRIVE_PASS"), "加密口令（留空则不加密）")
	noComp := fl.Bool("no-compress", false, "关闭透明压缩")
	noDedup := fl.Bool("no-dedup", false, "关闭块级去重")
	replicas := fl.Int("replicas", 1, "数据副本数（1 或 2，2 支持自愈）")
	label := fl.String("label", "", "卷标")
	casefold := fl.Bool("casefold", false, "名字不区分大小写、按 NFD 比较（跨 macOS/Windows 不产生重复文件）")
	force := fl.Bool("f", false, "覆盖已存在的镜像")
	flags, pos := splitArgs(args)
	fl.Parse(append(flags, pos...))
	if fl.NArg() < 1 {
		return fmt.Errorf("用法: mdrive mkfs <镜像> --size 64M")
	}
	path := fl.Arg(0)
	if *replicas != 1 && *replicas != 2 {
		return fmt.Errorf("--replicas 只能是 1 或 2（当前 %d）", *replicas)
	}
	if *pass != "" && len(*pass) < 8 {
		return fmt.Errorf("口令至少 8 个字符（当前 %d）——短口令挡不住暴力破解", len(*pass))
	}
	if len(*label) > 32 {
		return fmt.Errorf("卷标最长 32 字节（当前 %d）", len(*label))
	}
	if strings.ContainsRune(*label, 0) {
		return fmt.Errorf("卷标不能包含 NUL")
	}
	bytes, err := parseSize(*size)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil && !*force {
		return fmt.Errorf("%s 已存在（加 -f 覆盖）", path)
	}
	nblk := uint64(bytes) / disk.BlockSize
	if err := disk.CreateFile(path, nblk); err != nil {
		return err
	}
	dev, err := disk.OpenFile(path, nil, nblk)
	if err != nil {
		return err
	}
	defer dev.Close()
	f, err := fs.Format(dev, fs.FormatOptions{
		SizeBlocks: nblk,
		Passphrase: *pass,
		Compress:   !*noComp,
		Dedup:      !*noDedup,
		Replicas:   *replicas,
		Label:      *label,
		Casefold:   *casefold,
	})
	if err != nil {
		return err
	}
	sup := f.Super()
	fmt.Printf("已创建 MergeDrive 卷: %s\n", path)
	fmt.Printf("  大小     : %s (%d 块 × 4KiB)\n", humanBytes(int64(nblk)*disk.BlockSize), nblk)
	fmt.Printf("  特性     : 压缩=%v 去重=%v 副本=%d 加密=%v 大小写敏感=%v\n", sup.Flags&fs.FlagCompress != 0,
		sup.Flags&fs.FlagDedup != 0, *replicas, sup.Encrypted(), sup.Flags&fs.FlagCasefold == 0)
	fmt.Printf("  UUID     : %x\n", sup.UUID[:8])
	return f.Close()
}

// withFS 打开镜像、执行子命令、关闭。
// 全局参数（--pass / --ro）允许出现在任意位置，剩下原样交给子命令，
// 免得 "--pass" 写在文件路径之后却被 flag 包当成位置参数忽略掉。
// hasArg 判断参数里是否出现某个开关（不解析值，只用于选打开方式）。
func hasArg(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

func withFS(args []string, fn func(f *fs.FS, rest []string) error) error {
	return withFSOpts(args, fs.OpenOptions{}, fn)
}

// withFSOpts 与 withFS 相同，但允许指定打开选项（fsck --repair 要 RecoverRoot）。
func withFSOpts(args []string, opt fs.OpenOptions, fn func(f *fs.FS, rest []string) error) error {
	if len(args) == 0 {
		return fmt.Errorf("缺少镜像路径")
	}
	path := args[0]
	pass := os.Getenv("MDRIVE_PASS")
	recover := os.Getenv("MDRIVE_RECOVERY")
	ro := false
	var rest []string
	if opt.Passphrase != "" {
		pass = opt.Passphrase
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--pass" || a == "-pass":
			if i+1 >= len(args) {
				return fmt.Errorf("--pass 缺少口令")
			}
			pass = args[i+1]
			i++
		case strings.HasPrefix(a, "--pass="):
			pass = strings.TrimPrefix(a, "--pass=")
		case strings.HasPrefix(a, "-pass="):
			pass = strings.TrimPrefix(a, "-pass=")
		case a == "--recovery" || a == "-recovery":
			if i+1 >= len(args) {
				return fmt.Errorf("--recovery 缺少恢复码")
			}
			recover = args[i+1]
			i++
		case strings.HasPrefix(a, "--recovery="):
			recover = strings.TrimPrefix(a, "--recovery=")
		case a == "--ro" || a == "-ro":
			ro = true
		default:
			rest = append(rest, a)
		}
	}
	dev, err := disk.OpenFile(path, nil, 0)
	if err != nil {
		return fmt.Errorf("打开镜像 %s: %w", path, err)
	}
	opt.Passphrase = pass
	opt.RecoverCode = recover
	opt.ReadOnly = opt.ReadOnly || ro
	f, err := fs.Open(dev, opt)
	if err != nil {
		dev.Close()
		return err
	}
	if note := f.RecoverNote(); note != "" {
		fmt.Printf("注意: %s\n", note)
	}
	err = fn(f, rest)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func metaMirrorText(on bool) string {
	if on {
		return "双份（正本+镜像，坏一个自动顶上）"
	}
	return "单份（旧格式卷，可 fsck --repair 回退代次）"
}

func cmdInfo(f *fs.FS) error {
	sup := f.Super()
	total, used, free := f.Statfs()
	fmt.Printf("MergeDrive 卷信息\n")
	fmt.Printf("  版本/代次 : v%d / gen %d\n", sup.Version, sup.Gen)
	fmt.Printf("  崩溃防护  : 事务日志%s\n", map[bool]string{
		true:  "（本次打开按日志补齐了一次未完成的提交）",
		false: "（就绪）",
	}[f.Replayed()])
	fmt.Printf("  卷标      : %s\n", strings.TrimRight(string(sup.Label[:]), "\x00"))
	fmt.Printf("  UUID      : %x\n", sup.UUID)
	fmt.Printf("  容量      : %s，已用 %s（%.1f%%），可用 %s\n",
		humanBytes(int64(total)*disk.BlockSize), humanBytes(int64(used)*disk.BlockSize),
		100*float64(used)/float64(total), humanBytes(int64(free)*disk.BlockSize))
	fmt.Printf("  树节点    : %s\n", metaMirrorText(sup.Flags&fs.FlagMetaMirror != 0))
	fmt.Printf("  特性      : 压缩=%v 去重=%v 副本=%v 加密=%v\n",
		sup.Flags&fs.FlagCompress != 0, sup.Flags&fs.FlagDedup != 0,
		sup.Flags&fs.FlagReplicas != 0, sup.Encrypted())
	if sup.Encrypted() {
		fmt.Printf("  加密      : AES-256-GCM，口令派生 PBKDF2-HMAC-SHA256 迭代 %d 次；块 nonce = 块号+每块随机盐\n", sup.KDFIter)
		if sup.Version < 2 {
			fmt.Printf("              注意: 这是老格式卷，块盐可能还是 0（nonce 复用风险），建议跑 mdrive harden\n")
		}
	}
	if sup.Flags&fs.FlagCasefold != 0 {
		fmt.Printf("  名字比较  : 不区分大小写 + NFD 规范分解（macOS/Windows 写法视为同一名字）\n")
	} else {
		fmt.Printf("  名字比较  : 区分大小写\n")
	}
	fmt.Printf("  元数据    : 树高 %d\n", f.Tree().Depth())
	if snaps, err := f.Snapshots(); err == nil {
		fmt.Printf("  快照      : %d 个\n", len(snaps))
		for _, s := range snaps {
			fmt.Printf("    #%d %-16s gen=%d %s\n", s.ID, s.Name, s.Gen,
				time.Unix(0, s.Time).Format("2006-01-02 15:04:05"))
		}
	}
	if f.RawBytes > 0 {
		fmt.Printf("  本次统计  : 读 %d 次 / 写 %d 次，去重命中 %d 次，压缩 %.2fx，副本修复 %d 次\n",
			f.Reads, f.Writes, f.DedupHits, float64(f.RawBytes)/float64(maxu(f.CompressedBytes, 1)), f.ReplicaHeals)
	}
	return nil
}

func maxu(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// cleanRoot 判断路径是否指向根（"/"、""、"//"、"/./" 等）。
func cleanRoot(p string) string {
	var st []string
	for _, s := range strings.Split(p, "/") {
		switch s {
		case "", ".":
			continue
		case "..":
			if len(st) > 0 {
				st = st[:len(st)-1]
			}
			continue
		}
		st = append(st, s)
	}
	if len(st) == 0 {
		return "/"
	}
	return "/" + strings.Join(st, "/")
}

// safeName 判断镜像中的目录项名能否安全落成本地文件名。
func safeName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == 0 {
			return false
		}
	}
	return true
}

// exportName 把卷内名字转成各系统都能落地的名字：Windows 非法字符、控制字符
// 和 % 本身转义成 %XX，这样"导出的目录拷到 Windows"不会出现建不出来的文件。
// exportName 把镜像里的名字转成能安全落地的名字。
// 注意这里要挡住三类"不是非法字符、但会把文件写到目标目录之外"的名字：
//   - 含 '/' 或 NUL：正常 XFS 不该出现，但损坏/构造过的镜像可以有；
//   - "." 与 ".."：导出时 filepath.Join(local, "..") 会直接跳出目标目录。
//
// 全部按 %XX 转义，导出结果保持可预测。
func exportName(name string) string {
	var b strings.Builder
	// 按 UTF-8 逐个 rune 走：坏字节（构造出来的镜像可以有）必须转义，
	// 否则导到 Windows/macOS 上会被替换成 ? 或者直接失败，用户看到的就是"名字丢了"。
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, "%%%02X", name[i])
			i++
			continue
		}
		if size == 1 {
			c := name[i]
			if c < 0x20 || c == 0x7f || strings.IndexByte(`\:*?"<>|%`, c) >= 0 || c == '/' {
				fmt.Fprintf(&b, "%%%02X", c)
				i++
				continue
			}
		}
		b.WriteString(name[i : i+size])
		i += size
	}
	out := b.String()
	// 整名就是 . 或 ..（或转义后仍构成它们）时再转义一次点号
	switch out {
	case ".", "..":
		out = strings.ReplaceAll(out, ".", "%2E")
	}
	return out
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

func cmdLs(f *fs.FS, args []string) error {
	long := false
	var rest []string
	for _, a := range args {
		if a == "-l" || a == "--long" {
			long = true
		} else {
			rest = append(rest, a)
		}
	}
	path := "/"
	if len(rest) > 0 {
		path = rest[0]
	}
	// 跟随指向目录的符号链接（最多 8 跳，环报错）
	resolved, in, err := f.Follow(path)
	if err != nil {
		return err
	}
	if !in.IsDir() {
		return fmt.Errorf("%w: %s", fs.ErrNotDir, path)
	}
	path = resolved
	ents, err := f.List(path)
	if err != nil {
		return err
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].Name < ents[j].Name })
	for _, e := range ents {
		if long {
			in, err := f.Stat(strings.TrimSuffix(path, "/") + "/" + e.Name)
			if err != nil {
				continue
			}
			fmt.Printf("%s %2d %9s  %s  %s\n", modeString(in.Mode), in.Nlink,
				humanBytes(int64(in.Size)), time.Unix(0, in.Mtime).Format("01-02 15:04"), e.Name)
		} else {
			fmt.Println(e.Name)
		}
	}
	return nil
}

func modeString(m uint32) string {
	t := "-"
	switch m & 0o170000 {
	case 0o040000:
		t = "d"
	case 0o120000:
		t = "l"
	}
	var b strings.Builder
	b.WriteString(t)
	for i := 8; i >= 0; i-- {
		if m&(1<<uint(i)) != 0 {
			switch i % 3 {
			case 2:
				b.WriteByte('r')
			case 1:
				b.WriteByte('w')
			default:
				b.WriteByte('x')
			}
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

func cmdStat(f *fs.FS, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: mdrive stat <镜像> <路径>")
	}
	in, err := f.Stat(args[0])
	if err != nil {
		return err
	}
	fmt.Printf("路径: %s\n", args[0])
	fmt.Printf("  inode    : %d\n 类型      : %s\n 权限      : %s (%o)\n",
		in.Ino, typeName(in.Type()), modeString(in.Mode), in.Mode&0o7777)
	fmt.Printf(" 大小      : %d 字节 (%s)\n 链接数    : %d\n", in.Size, humanBytes(int64(in.Size)), in.Nlink)
	fmt.Printf(" 修改时间  : %s\n", time.Unix(0, in.Mtime).Format("2006-01-02 15:04:05.000"))
	if len(in.Xattrs) > 0 {
		fmt.Printf(" 扩展属性  :\n")
		for _, x := range in.Xattrs {
			if n, ok := fs.IsXattrBlob(x.Value); ok {
				fmt.Printf("   %s = <外置 %d 字节>\n", x.Name, n)
				continue
			}
			fmt.Printf("   %s = %q\n", x.Name, x.Value)
		}
	}
	if in.Type() == fs.TypeSymlink {
		if t, err := f.Readlink(args[0]); err == nil {
			fmt.Printf(" 链接目标  : %s\n", t)
		}
	}
	return nil
}

func typeName(t uint8) string {
	switch t {
	case fs.TypeDir:
		return "目录"
	case fs.TypeSymlink:
		return "符号链接"
	default:
		return "普通文件"
	}
}

func cmdCat(f *fs.FS, args []string) error {
	var limit int64 = -1
	force := false
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--limit" && i+1 < len(args):
			v, err := parseByteSize(args[i+1])
			if err != nil {
				return fmt.Errorf("--limit 不对: %w", err)
			}
			limit = v
			i++
		case strings.HasPrefix(args[i], "--limit="):
			v, err := parseByteSize(strings.TrimPrefix(args[i], "--limit="))
			if err != nil {
				return fmt.Errorf("--limit 不对: %w", err)
			}
			limit = v
		case args[i] == "--force":
			force = true
		default:
			rest = append(rest, args[i])
		}
	}
	if len(rest) < 1 {
		return fmt.Errorf("用法: mdrive cat <镜像> <路径> [--limit 10M] [--force]")
	}
	p, in, err := f.Follow(rest[0])
	if err != nil {
		return err
	}
	// 上亿字节往终端冲，多半不是本意：先说清楚有什么选择，别让人对着刷屏干等。
	if limit < 0 && !force && in.Size > 1<<30 {
		return fmt.Errorf("文件有 %s，cat 会把这么多字节全打到终端；\n"+
			"  只想看开头: mdrive cat <镜像> %s --limit 1M\n"+
			"  要完整取出: mdrive get <镜像> %s 本地文件\n"+
			"  确实要全打: 加 --force", humanBytes(int64(in.Size)), rest[0], rest[0])
	}
	out := bufio.NewWriterSize(os.Stdout, 1<<20)
	var n int64
	if limit >= 0 {
		// 只读前 limit 字节：按偏移读，不碰后面
		buf := make([]byte, 64<<10)
		var off int64
		for off < limit && off < int64(in.Size) {
			want := int64(len(buf))
			if rem := limit - off; rem < want {
				want = rem
			}
			m, rerr := f.ReadAtIno(in.Ino, off, buf[:want])
			if m > 0 {
				if _, werr := out.Write(buf[:m]); werr != nil {
					return werr
				}
				off += int64(m)
				n += int64(m)
			}
			if rerr != nil || m == 0 {
				break
			}
		}
	} else {
		n, err = f.ReadTo(p, out)
		if err != nil {
			out.Flush()
			return err
		}
	}
	if err := out.Flush(); err != nil {
		return err
	}
	if limit >= 0 && n < int64(in.Size) {
		fmt.Fprintf(os.Stderr, "（只输出了前 %s，文件共 %s）\n", humanBytes(n), humanBytes(int64(in.Size)))
	}
	return nil
}

func cmdPut(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive put <镜像> <本地文件> <目标路径>")
	}
	local, target := args[0], args[1]
	fh, err := os.Open(local)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("本地文件不存在: %s", local)
		}
		return fmt.Errorf("读取本地文件 %s: %w", local, err)
	}
	defer fh.Close()
	if st, err := fh.Stat(); err == nil && st.IsDir() {
		return fmt.Errorf("%s 是目录", local)
	}
	start := time.Now()
	n, err := f.WriteFrom(target, fh)
	if err != nil {
		return err
	}
	d := time.Since(start)
	rate := 0.0
	if secs := d.Seconds(); secs > 0 {
		rate = float64(n) / (1 << 20) / secs
	}
	fmt.Printf("已写入 %s (%s)，耗时 %s，%.2f MiB/s\n", target, humanBytes(n), d.Round(time.Millisecond), rate)
	return nil
}

func cmdGet(f *fs.FS, args []string) error {
	dense := false
	var rest []string
	for _, a := range args {
		if a == "--dense" {
			dense = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) < 2 {
		return fmt.Errorf("用法: mdrive get <镜像> <路径> <本地文件> [--dense]")
	}
	src := rest[0]
	in, err := f.Stat(src)
	if err != nil {
		return err
	}
	if in.IsDir() {
		return fmt.Errorf("%s 是目录，导出目录请用 mdrive export", src)
	}
	if in.IsSymlink() {
		t, _ := f.Readlink(src)
		return fmt.Errorf("%s 是符号链接（指向 %s）；要取内容请给实际路径，或先 mdrive cat <镜像> %s", src, t, src)
	}
	out, err := os.OpenFile(rest[1], os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()

	if dense {
		// 老行为：空洞补零。目标文件系统不支持空洞（FAT32、某些网络盘）时用它。
		n, err := f.ReadTo(src, out)
		if err != nil {
			return err
		}
		if err := out.Sync(); err != nil {
			return err
		}
		fmt.Printf("已导出 %s -> %s (%s，含空洞补零)\n", src, rest[1], humanBytes(n))
		return nil
	}
	size, written, err := f.ReadToSparse(src, out)
	if err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if written == size {
		fmt.Printf("已导出 %s -> %s (%s)\n", src, rest[1], humanBytes(size))
	} else {
		fmt.Printf("已导出 %s -> %s（逻辑 %s，实际写入 %s，空洞 %s 未占空间）\n",
			src, rest[1], humanBytes(size), humanBytes(written), humanBytes(size-written))
	}
	return nil
}

func cmdMkdir(f *fs.FS, args []string) error {
	p := false
	var rest []string
	for _, a := range args {
		if a == "-p" {
			p = true
		} else {
			rest = append(rest, a)
		}
	}
	if len(rest) < 1 {
		return fmt.Errorf("用法: mdrive mkdir <镜像> <路径> [-p]")
	}
	if p {
		return f.MkdirAll(rest[0], 0o755)
	}
	return f.Mkdir(rest[0], 0o755)
}

func cmdRm(f *fs.FS, args []string) error {
	recursive := false
	var rest []string
	for _, a := range args {
		if a == "-r" || a == "-rf" {
			recursive = true
		} else {
			rest = append(rest, a)
		}
	}
	if len(rest) < 1 {
		return fmt.Errorf("用法: mdrive rm <镜像> <路径> [-r]")
	}
	if p := cleanRoot(rest[0]); p == "/" {
		return fmt.Errorf("拒绝删除根目录")
	}
	if !recursive {
		if in, err := f.Stat(rest[0]); err == nil && in.IsDir() {
			return fmt.Errorf("%w: %s 是目录，需要 -r", fs.ErrIsDir, rest[0])
		}
		return f.Remove(rest[0])
	}
	// 带 -r 时先判断类型：文件直接删，目录才需要先深后浅地遍历，
	// 否则"rm -r 一个文件"会因为 ListTree 报"不是目录"而失败。
	// 交给 fs.RemoveAll：边删边判类型，不受 ListTree 的 32 层截断影响
	return f.RemoveAll(rest[0])
}

func cmdJournal(f *fs.FS) error {
	st, err := f.Journal()
	if err != nil {
		return err
	}
	fmt.Printf("事务日志\n")
	fmt.Printf("  位置      : 第 %d 块（4 KiB，超级块之外的一块）\n", st.Block)
	if !st.Present {
		fmt.Printf("  状态      : 空（没有待生效的提交）\n")
		return nil
	}
	fmt.Printf("  记录代次  : gen %d\n", st.Gen)
	fmt.Printf("  当前代次  : gen %d\n", f.Super().Gen)
	switch {
	case st.Gen == f.Super().Gen+1:
		fmt.Printf("  状态      : 待生效 —— 下次打开会自动补齐这次提交\n")
	case st.Gen <= f.Super().Gen:
		fmt.Printf("  状态      : 陈旧（提交已完成），只是还没被覆盖\n")
	default:
		fmt.Printf("  状态      : 超前于超级块 %d 代，异常（建议 fsck）\n", st.Gen-f.Super().Gen)
	}
	return nil
}

func cmdCp(f *fs.FS, args []string) error {
	recursive := false
	var pos []string
	for _, a := range args {
		if a == "-r" || a == "-R" {
			recursive = true
			continue
		}
		pos = append(pos, a)
	}
	if len(pos) < 2 {
		return fmt.Errorf("用法: mdrive cp <镜像> <源> <目标> [-r]")
	}
	start := time.Now()
	if err := f.Copy(pos[0], pos[1], recursive); err != nil {
		return err
	}
	fmt.Printf("已复制 %s -> %s，耗时 %s\n", pos[0], pos[1], time.Since(start).Round(time.Millisecond))
	return nil
}

func cmdMv(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive mv <镜像> <旧> <新>")
	}
	return f.Rename(args[0], args[1])
}

func cmdTruncate(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive truncate <镜像> <路径> <新大小>")
	}
	size, err := parseByteSize(args[1])
	if err != nil {
		return fmt.Errorf("大小格式不对（例如 2 / 3K / 1M）: %v", err)
	}
	in, err := f.Stat(args[0])
	if err != nil {
		return err
	}
	if in.IsDir() {
		return fmt.Errorf("%w: 目录不能截断", fs.ErrIsDir)
	}
	old := int64(in.Size)
	if err := f.TruncatePath(args[0], size); err != nil {
		return err
	}
	if size > old {
		fmt.Printf("已扩展到 %s（新增部分是稀疏空洞，不占数据块）\n", humanBytes(size))
	} else {
		fmt.Printf("已截断到 %s（原 %s）\n", humanBytes(size), humanBytes(old))
	}
	return nil
}

func cmdChmod(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive chmod <镜像> <路径> <八进制>")
	}
	v, err := strconv.ParseUint(args[1], 8, 32)
	if err != nil {
		return fmt.Errorf("权限必须是八进制，如 644")
	}
	return f.Chmod(args[0], uint32(v))
}

func cmdLink(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive link <镜像> <已存在> <新路径>")
	}
	return f.Link(args[0], args[1])
}

func cmdSymlink(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive symlink <镜像> <目标> <链接>")
	}
	return f.Symlink(args[0], args[1])
}

func cmdXattrSet(f *fs.FS, args []string) error {
	from := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--from" && i+1 < len(args) {
			from = args[i+1]
			i++
			continue
		}
		rest = append(rest, args[i])
	}
	if len(rest) < 2 || (from == "" && len(rest) < 3) {
		return fmt.Errorf("用法: mdrive xattr-set <镜像> <路径> <名> <值>（大属性用 --from <本地文件>）")
	}
	if from == "" {
		return f.SetXattr(rest[0], rest[1], []byte(rest[2]))
	}
	data, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("读取属性值文件失败: %w", err)
	}
	if err := f.SetXattr(rest[0], rest[1], data); err != nil {
		return err
	}
	fmt.Printf("已写入扩展属性 %s（%s）\n", rest[1], humanBytes(int64(len(data))))
	return nil
}

func cmdXattrGet(f *fs.FS, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mdrive xattr-get <镜像> <路径> <名> [--to 本地文件]")
	}
	to := ""
	for i := 2; i < len(args); i++ {
		switch {
		case args[i] == "--to" && i+1 < len(args):
			to = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--to="):
			to = strings.TrimPrefix(args[i], "--to=")
		default:
			return fmt.Errorf("xattr-get: 不认识的参数 %s", args[i])
		}
	}
	v, err := f.GetXattr(args[0], args[1])
	if errors.Is(err, fs.ErrNotFound) {
		return fmt.Errorf("扩展属性不存在: %s（该文件没有这个属性）", args[1])
	}
	if err != nil {
		return err
	}
	if to != "" {
		if err := os.WriteFile(to, v, 0o644); err != nil {
			return err
		}
		fmt.Printf("已写出 %d 字节到 %s\n", len(v), to)
		return nil
	}
	// 原样写字节，不多补换行：属性值可能是 PNG/资源分支这类二进制，
	// 多一个 0x0A 就让 `xattr-get ... > f` 拿到的文件和原始字节不一致。
	if _, err := os.Stdout.Write(v); err != nil {
		return err
	}
	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		if len(v) == 0 || v[len(v)-1] != '\n' {
			fmt.Println()
		}
	}
	return nil
}

func cmdExtents(f *fs.FS, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: mdrive extents <镜像> <路径> [--all]")
	}
	all := false
	var rest []string
	for _, a := range args {
		if a == "--all" {
			all = true
			continue
		}
		rest = append(rest, a)
	}
	in, err := f.Stat(rest[0])
	if err != nil {
		return err
	}
	if in.IsDir() {
		return fmt.Errorf("%s 是目录，extents 只看文件", rest[0])
	}
	chunks, err := f.ExtentsOf(in.Ino)
	if err != nil {
		return err
	}
	total := (in.Size + fs.ChunkSize - 1) / fs.ChunkSize
	tx := f.BeginRead()
	defer tx.Abort()
	shown := 0
	for _, c := range chunks {
		// 默认只列前 200 条，再加 --all 全列；数字大了刷屏没人看
		if !all && shown >= 200 {
			fmt.Printf("  …还有 %d 个有数据的 chunk（加 --all 全列）\n", len(chunks)-shown)
			break
		}
		e, ok, err := tx.ExtentAt(in.Ino, c)
		if err != nil {
			return err
		}
		if ok {
			fmt.Printf("  chunk %-8d 物理块 %d(副本%d) 压缩=%d 原始=%d 存储=%d\n", c, e.Phys[0], e.Nrep, e.Comp, e.RawLen, e.StoredLen)
			shown++
		}
	}
	// 空洞按区间汇总：稀疏文件上这比逐块打印有用得多
	if len(chunks) == 0 {
		fmt.Printf("  全部 %d 个 chunk 都是空洞（文件 %s）\n", total, humanBytes(int64(in.Size)))
		return nil
	}
	holes := int64(total) - int64(len(chunks))
	fmt.Printf("  合计: chunk %d 个，其中有数据 %d、空洞 %d（逻辑大小 %s）\n",
		total, len(chunks), holes, humanBytes(int64(in.Size)))
	return nil
}

func cmdDf(f *fs.FS, args []string) error {
	total, used, free := f.Statfs()
	fmt.Printf("%-14s %12s %12s %12s %6s\n", "设备", "总容量", "已用", "可用", "使用率")
	fmt.Printf("%-14s %12s %12s %12s %5.1f%%\n", "mergedrive",
		humanBytes(int64(total)*disk.BlockSize), humanBytes(int64(used)*disk.BlockSize),
		humanBytes(int64(free)*disk.BlockSize), 100*float64(used)/float64(total))
	if f.Super().Flags&fs.FlagCasefold != 0 {
		fmt.Println("名字比较: 不区分大小写 + NFD 规范分解（跨 macOS/Windows 同名只有一份）")
	}
	return nil
}

func cmdFsck(f *fs.FS, args []string) error {
	repair := false
	for _, a := range args {
		if a == "--repair" {
			repair = true
		}
	}
	rep, err := f.Fsck(repair)
	if err != nil {
		return err
	}
	fmt.Printf("MergeDrive 体检报告 (gen %d)\n", rep.Gen)
	fmt.Printf("  树高 %d，键 %d 个：inode %d（目录 %d，符号链接 %d），extent %d，数据块校验 %d，扩展属性块 %d，快照 %d\n",
		rep.Depth, rep.Keys, rep.Inodes, rep.Dirs, rep.Symlinks, rep.Extents, rep.DataBlocks, rep.XattrChunks, rep.Snapshots)
	if rep.MetaMirrors > 0 {
		fmt.Printf("  树节点镜像: %d 组（本次补写 %d 组）\n", rep.MetaMirrors, rep.MirrorFixed)
	}
	if rep.Repaired > 0 {
		fmt.Printf("  已修复项: %d\n", rep.Repaired)
	}
	for _, n := range rep.Notes {
		fmt.Printf("  注意: %s\n", n)
	}
	if rep.OK() {
		fmt.Printf("  结果: 健康，未发现错误\n")
		return nil
	}
	fmt.Printf("  发现 %d 个问题:\n", len(rep.Errors))
	for i, e := range rep.Errors {
		if i >= 50 {
			fmt.Printf("    ... 其余 %d 项省略\n", len(rep.Errors)-50)
			break
		}
		fmt.Printf("    - %s\n", e)
	}
	return fmt.Errorf("体检发现 %d 个问题", len(rep.Errors))
}

// cmdScrub 后台巡检：只读遍历全部已引用数据块做校验和核对，不做破坏性修复；
// 发现坏块就列出来（双副本场景读取时已自动自愈），有错误返回非零。
func cmdScrub(f *fs.FS, args []string) error {
	rep, err := f.Fsck(false)
	if err != nil {
		return err
	}
	fmt.Printf("MergeDrive 巡检报告 (gen %d)\n", rep.Gen)
	fmt.Printf("  已校验: inode %d，extent %d，数据块 %d，扩展属性块 %d，快照 %d\n",
		rep.Inodes, rep.Extents, rep.DataBlocks, rep.XattrChunks, rep.Snapshots)
	if rep.MetaMirrors > 0 {
		fmt.Printf("  树节点镜像: %d 组\n", rep.MetaMirrors)
	}
	for _, n := range rep.Notes {
		fmt.Printf("  注意: %s\n", n)
	}
	if rep.OK() {
		fmt.Printf("  结果: 全部块校验通过，无坏块\n")
		return nil
	}
	fmt.Printf("  发现 %d 个问题:\n", len(rep.Errors))
	for i, e := range rep.Errors {
		if i >= 50 {
			fmt.Printf("    ... 其余 %d 项省略\n", len(rep.Errors)-50)
			break
		}
		fmt.Printf("    - %s\n", e)
	}
	return fmt.Errorf("巡检发现 %d 个问题", len(rep.Errors))
}

// cmdBadBlocks 列出持久化坏块登记表里的块号。
func cmdBadBlocks(f *fs.FS, _ []string) error {
	bb := f.BadBlockList()
	if len(bb) == 0 {
		fmt.Println("坏块表为空：没有被登记的坏块")
		return nil
	}
	fmt.Printf("已登记坏块 %d 个（这些块不再参与分配）:\n", len(bb))
	for _, b := range bb {
		fmt.Printf("  块 %d\n", b)
	}
	return nil
}

func cmdGc(f *fs.FS, args []string) error {
	_, usedBefore, _ := f.Statfs()
	freed, err := f.GC()
	if err != nil {
		return err
	}
	total, usedAfter, freeAfter := f.Statfs()
	if freed > 0 {
		fmt.Printf("GC 完成：本次回收 %d 块 (%s)，已用 %s -> %s，空闲 %s\n", freed,
			humanBytes(int64(freed)*disk.BlockSize), humanBytes(int64(usedBefore)*disk.BlockSize),
			humanBytes(int64(usedAfter)*disk.BlockSize), humanBytes(int64(freeAfter)*disk.BlockSize))
		return nil
	}
	// 每次打开卷都会做一次可达性遍历，删除的空间通常已在打开时回收；
	// 如实说明，而不是打一句"回收 0 块"让人以为没生效。
	fmt.Printf("GC 完成：已用 %s / %s，空闲 %s（删除的数据在打开卷时已自动回收）\n",
		humanBytes(int64(usedAfter)*disk.BlockSize), humanBytes(int64(total)*disk.BlockSize),
		humanBytes(int64(freeAfter)*disk.BlockSize))
	return nil
}

func cmdSnap(f *fs.FS, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("用法: mdrive snap <镜像> create|list|rm|rollback")
	}
	switch args[0] {
	case "create":
		name := ""
		if len(args) > 1 {
			name = args[1]
		}
		s, err := f.Snapshot(name)
		if err != nil {
			return err
		}
		fmt.Printf("已创建快照 #%d %q (gen %d)\n", s.ID, s.Name, s.Gen)
		return nil
	case "list":
		snaps, err := f.Snapshots()
		if err != nil {
			return err
		}
		if len(snaps) == 0 {
			fmt.Println("（没有快照）")
			return nil
		}
		for _, s := range snaps {
			fmt.Printf("#%-3d %-16s gen=%-6d %s\n", s.ID, s.Name, s.Gen,
				time.Unix(0, s.Time).Format("2006-01-02 15:04:05"))
		}
		return nil
	case "rm":
		if len(args) < 2 {
			return fmt.Errorf("用法: mdrive snap rm <id>")
		}
		id, _ := strconv.ParseUint(args[1], 10, 64)
		return f.DeleteSnapshot(id)
	case "keep":
		if len(args) < 2 {
			return fmt.Errorf("用法: mdrive snap keep <n>（只保留最新 n 个快照）")
		}
		n, err := strconv.Atoi(args[1])
		if err != nil || n < 0 {
			return fmt.Errorf("快照个数必须是非负整数")
		}
		removed, err := f.DeleteSnapshotKeep(n)
		if err != nil {
			return err
		}
		if len(removed) == 0 {
			fmt.Println("快照数量未超过保留数，无需删除")
		} else {
			fmt.Printf("已删除旧快照 %v，保留最新 %d 个\n", removed, n)
		}
		return nil
	case "usage":
		if len(args) < 2 {
			return fmt.Errorf("用法: mdrive snap usage <id>")
		}
		id, _ := strconv.ParseUint(args[1], 10, 64)
		total, unique, err := f.SnapshotUsage(id)
		if err != nil {
			return err
		}
		fmt.Printf("快照 #%d: 引用 %d 块（%s），其中单独保住 %d 块（%s，删除快照后 GC 可收回）\n",
			id, total, humanBytes(int64(total)*disk.BlockSize), unique, humanBytes(int64(unique)*disk.BlockSize))
		return nil
	case "rollback":
		if len(args) < 2 {
			return fmt.Errorf("用法: mdrive snap rollback <id>")
		}
		id, _ := strconv.ParseUint(args[1], 10, 64)
		if err := f.Rollback(id); err != nil {
			return err
		}
		fmt.Printf("已回滚到快照 #%d\n", id)
		return nil
	}
	return fmt.Errorf("未知子命令 %q", args[0])
}

func cmdRekey(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: mdrive rekey <镜像> --new-pass 新口令 [--pass 旧口令]")
	}
	path := args[0]
	pass := os.Getenv("MDRIVE_PASS")
	newPass := os.Getenv("MDRIVE_NEW_PASS")
	// 和 withFS 一样手动扫：Go 的 flag 包一碰到位置参数就停，
	// "--new-pass" 写在镜像后面会被静默忽略，用户只看到"缺少 --new-pass"。
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--pass" || a == "-pass":
			if i+1 >= len(args) {
				return fmt.Errorf("--pass 缺少口令")
			}
			pass = args[i+1]
			i++
		case strings.HasPrefix(a, "--pass=") || strings.HasPrefix(a, "-pass="):
			pass = a[strings.Index(a, "=")+1:]
		case a == "--new-pass" || a == "-new-pass":
			if i+1 >= len(args) {
				return fmt.Errorf("--new-pass 缺少口令")
			}
			newPass = args[i+1]
			i++
		case strings.HasPrefix(a, "--new-pass=") || strings.HasPrefix(a, "-new-pass="):
			newPass = a[strings.Index(a, "=")+1:]
		default:
			return fmt.Errorf("用法: mdrive rekey <镜像> --new-pass 新口令 [--pass 旧口令]（多余的参数: %s）", a)
		}
	}
	if newPass == "" {
		return fmt.Errorf("缺少 --new-pass（新口令，至少 8 个字符）")
	}
	dev, err := disk.OpenFile(path, nil, 0)
	if err != nil {
		return fmt.Errorf("打开镜像 %s: %w", path, err)
	}
	f, err := fs.Open(dev, fs.OpenOptions{Passphrase: pass})
	if err != nil {
		dev.Close()
		return err
	}
	defer f.Close()
	sup := f.Super()
	if !sup.Encrypted() {
		return fmt.Errorf("这个卷没有加密，没有口令可换（要加密请在 mkfs 时给 --pass）")
	}
	wasSlot := f.KeySlot()
	if err := f.Rekey(newPass); err != nil {
		return err
	}
	fmt.Printf("口令已更换（数据块一个都没重写）。\n")
	if !wasSlot {
		fmt.Printf("顺带升级：这个卷原来把口令派生值直接当数据密钥（v1），现在换成了钥匙槽（v2），以后换口令都是秒级。\n")
	}
	fmt.Printf("旧口令立刻失效，请用新口令打开。\n")
	return nil
}

// cmdRecoverSetup 为加密卷生成恢复码（第二钥匙槽），打印给用户手抄保存。
func cmdRecoverSetup(f *fs.FS, _ []string) error {
	if !f.KeySlot() {
		return fmt.Errorf("这个卷还不是钥匙槽格式，先 rekey 换一次口令再设恢复码")
	}
	code, err := f.SetupRecovery()
	if err != nil {
		return err
	}
	fmt.Printf("恢复码已生成（请手抄/拍照保存，卷上不存明文）：\n\n  %s\n\n", code)
	fmt.Printf("口令忘记时，用 `--recovery %s`（或环境变量 MDRIVE_RECOVERY）打开。\n", code)
	return nil
}

func cmdGrow(args []string) error {
	fl := flag.NewFlagSet("grow", flag.ContinueOnError)
	pass := fl.String("pass", os.Getenv("MDRIVE_PASS"), "")
	fl.Parse(args)
	rest := fl.Args()
	if len(rest) < 2 {
		return fmt.Errorf("用法: mdrive grow <镜像> <新大小>")
	}
	path := rest[0]
	bytes, err := parseSize(rest[1])
	if err != nil {
		return err
	}
	nblk := uint64(bytes) / disk.BlockSize
	dev, err := disk.OpenFile(path, nil, 0)
	if err != nil {
		return err
	}
	// 先打开卷：Open 会把"镜像文件已扩容、超级块没写"的尾巴认领掉，
	// 之后"当前大小"才是真实可用的容量。
	f, err := fs.Open(dev, fs.OpenOptions{Passphrase: *pass})
	if err != nil {
		return err
	}
	defer f.Close()
	cur := f.Super().TotalBlocks
	if nblk == cur {
		fmt.Printf("已经是 %s，无需扩容\n", humanBytes(int64(cur)*disk.BlockSize))
		return nil
	}
	if nblk < cur {
		return fmt.Errorf("目标大小 %s 小于当前 %s（grow 只能变大）",
			humanBytes(int64(nblk)*disk.BlockSize), humanBytes(int64(cur)*disk.BlockSize))
	}
	if nblk > dev.NumBlocks() {
		if err := dev.Grow(nblk); err != nil {
			return err
		}
	}
	if err := f.Grow(nblk); err != nil {
		return err
	}
	fmt.Printf("已扩容到 %s\n", humanBytes(int64(nblk)*disk.BlockSize))
	return nil
}

func cmdExport(f *fs.FS, args []string) error {
	force, keepJunk, portable := false, false, false
	withXattrs, withTimes := false, false
	var rest []string
	for _, a := range args {
		switch a {
		case "-f", "--force":
			force = true
			continue
		case "--keep-junk":
			keepJunk = true
			continue
		case "--portable":
			portable = true
			continue
		case "--xattrs":
			withXattrs = true
			continue
		case "--times":
			withTimes = true
			continue
		}
		rest = append(rest, a)
	}
	// 导到 Windows/macOS 时，名字必须按大小写不敏感 + 设备名规则避让；
	// 在 Linux 上默认不折腾（那儿的名字本来就合法），但允许 --portable 强制，
	// 方便在 Linux 上事先整理好要拷去 Windows 的目录。
	portability := portable || defaultCaseInsensitive()
	caseInsensitive := portable || defaultCaseInsensitive()
	if len(rest) < 1 {
		return fmt.Errorf("用法: mdrive export <镜像> <本地目录> [-f] [--keep-junk] [--portable] [--xattrs] [--times]")
	}
	dst := rest[0]
	junk := 0
	// 非空目录默认拒绝：导出会覆盖同名文件，别把用户自己的东西冲掉
	if !force {
		if ents, err := os.ReadDir(dst); err == nil && len(ents) > 0 {
			return fmt.Errorf("目标目录非空（%d 项），加 -f 才会合并覆盖: %s", len(ents), dst)
		}
	}
	renamed, reserved, xattrItems := 0, 0, 0
	longPaths := 0
	sparseSaved := int64(0)
	// 硬链接：镜像里同 inode 的多个名字，导出后用 os.Link 重新连起来，
	// 而不是写出几份内容一模一样的独立文件。
	inodeFirst := map[uint64]string{}
	linkedOut := 0
	var walk func(path, local string) error
	walk = func(path, local string) error {
		if err := os.MkdirAll(local, 0o755); err != nil {
			return err
		}
		ents, err := f.List(path)
		if err != nil {
			return err
		}
		// 同一个目录里名字大小写不同（README / readme），在 Windows、macOS 上会互相覆盖，
		// 这里按出现顺序加 ~2 后缀，绝不静默丢文件。
		taken := map[string]bool{}
		meta := map[string]metaEntry{}
		for _, e := range ents {
			// 防御性检查：镜像可能是第三方构造的，若塞入 ".." 或含路径分隔符的名字，
			// 直接 Join 会把内容写到目标目录之外，这里一律跳过并告警。
			if !safeName(e.Name) {
				fmt.Fprintf(os.Stderr, "警告: 跳过非法文件名 %q\n", e.Name)
				continue
			}
			if !keepJunk && fs.IsJunkName(e.Name) {
				junk++
				continue
			}
			name := portableName(e.Name, portability) // "a:b" → %3A，CON → _CON，结尾点/空格 → %2E/%20
			if portability && name != exportName(e.Name) {
				reserved++
			}
			raw := name
			if caseInsensitive {
				// 只有目标系统大小写不敏感时才需要避让；Linux 上 a.txt 与 A.TXT 本来就能共存
				raw = uniqueName(name, taken)
			}
			if raw != name {
				fmt.Fprintf(os.Stderr, "警告: %q 与同目录另一个名字在大小写不敏感的系统上会撞车，导出为 %q\n", e.Name, raw)
				name = raw
				renamed++
			}
			fp := strings.TrimSuffix(path, "/") + "/" + e.Name
			lp := filepath.Join(local, name)
			// Windows 的资源管理器、很多老程序仍然卡在 MAX_PATH(260)：路径太长不会报错，
			// 而是"文件看不见/复制失败"。提前告诉用户，别等拷到一半才发现。
			if portability && len(lp) > 240 {
				longPaths++
			}
			in, err := f.Stat(fp)
			if err != nil {
				return err
			}
			if len(in.Xattrs) > 0 {
				xattrItems++
			}
			if withXattrs || withTimes {
				me := metaEntry{}
				if withTimes {
					me.Mode = in.Mode & 0o777
					me.Mtime = in.Mtime
				}
				if withXattrs && len(in.Xattrs) > 0 {
					me.Xattrs = map[string]string{}
					for _, x := range in.Xattrs {
						v, err := f.GetXattr(fp, x.Name)
						if err != nil {
							return fmt.Errorf("读取 %s 的扩展属性 %s 失败: %w", fp, x.Name, err)
						}
						me.Xattrs[x.Name] = base64.StdEncoding.EncodeToString(v)
					}
				}
				meta[e.Name] = me
			}
			switch e.Type {
			case fs.TypeDir:
				if err := walk(fp, lp); err != nil {
					return err
				}
				if withTimes && in.Mtime > 0 {
					os.Chtimes(lp, time.Unix(in.Mtime, 0), time.Unix(in.Mtime, 0))
				}
			case fs.TypeSymlink:
				t, _ := f.Readlink(fp)
				os.Remove(lp)
				if err := os.Symlink(t, lp); err != nil {
					fmt.Fprintf(os.Stderr, "警告: 创建符号链接失败 %s: %v\n", lp, err)
				}
			default:
				if in.Nlink > 1 {
					if first, seen := inodeFirst[in.Ino]; seen {
						os.Remove(lp)
						if err := os.Link(first, lp); err == nil {
							linkedOut++
							continue
						}
					} else {
						inodeFirst[in.Ino] = lp
					}
				}
				// 用 O_RDWR 而不是 O_WRONLY：稀疏导出要能 Truncate 撑长度
				out, err := os.OpenFile(lp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, os.FileMode(in.Mode&0o777))
				if err != nil {
					return err
				}
				// 稀疏导出：稀疏文件（空洞占大头）不会把目标盘写满
				size, written, err := f.ReadToSparse(fp, out)
				if err != nil {
					out.Close()
					return err
				}
				sparseSaved += size - written
				if err := out.Close(); err != nil {
					return err
				}
				if withTimes && in.Mtime > 0 {
					os.Chtimes(lp, time.Unix(in.Mtime, 0), time.Unix(in.Mtime, 0))
				}
			}
		}
		if err := writeMeta(local, meta); err != nil {
			return err
		}
		return nil
	}
	start := time.Now()
	if err := walk("/", dst); err != nil {
		return err
	}
	fmt.Printf("已导出到 %s，耗时 %s\n", dst, time.Since(start).Round(time.Millisecond))
	if junk > 0 {
		fmt.Printf("已跳过 %d 个系统垃圾项（跨系统元数据），要保留加 --keep-junk\n", junk)
	}
	if reserved > 0 {
		fmt.Printf("已自动改名 %d 个项目（Windows 设备名 / 结尾点或空格），否则目标系统会拒绝或改写它们\n", reserved)
	}
	if renamed > 0 {
		fmt.Printf("已避让 %d 个大小写冲突的名字（加 ~2 后缀），文件名保持不变的那份优先\n", renamed)
	}
	if longPaths > 0 {
		fmt.Fprintf(os.Stderr, "警告: %d 个路径超过 240 个字符，Windows 资源管理器/部分程序可能打不开（可先把镜像挂到盘符，或用文件路径前缀 \\\\?\\）\n", longPaths)
	}
	if linkedOut > 0 {
		fmt.Printf("已重建 %d 个硬链接（同一份数据，不重复占空间）\n", linkedOut)
	}
	if sparseSaved > 0 {
		fmt.Printf("空洞已保留: %s 没有实际写入目标盘（稀疏文件导出不撑爆磁盘）\n", humanBytes(sparseSaved))
	}
	if xattrItems > 0 {
		if withXattrs {
			fmt.Printf("已把 %d 个文件的扩展属性写进各目录的 %s（再 import --xattrs 就能贴回镜像）\n", xattrItems, metaFileName)
		} else {
			fmt.Printf("注意: %d 个文件带扩展属性，这次没导出（加 --xattrs 会写进 %s 一起带走）\n", xattrItems, metaFileName)
		}
	}
	return nil
}

func cmdImport(f *fs.FS, args []string) error {
	keepJunk, withXattrs, withTimes := false, false, false
	var rest []string
	for _, a := range args {
		switch a {
		case "--keep-junk":
			keepJunk = true
			continue
		case "--xattrs":
			withXattrs = true
			continue
		case "--times":
			withTimes = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) < 2 {
		return fmt.Errorf("用法: mdrive import <镜像> <本地目录> <目标路径> [--keep-junk] [--xattrs] [--times]")
	}
	src, dst := rest[0], rest[1]
	if st, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("源目录不存在: %s", src)
		}
		return fmt.Errorf("读取源目录 %s: %w", src, err)
	} else if !st.IsDir() {
		return fmt.Errorf("%s 不是目录（导入单个文件请用 mdrive put）", src)
	}
	count, bytesTotal, junk := 0, int64(0), 0
	// 硬链接映射：同一个 (dev, ino) 第二次出现时建链接，而不是再存一份内容。
	// 以前直接当普通文件读，一个 nlink=3 的文件会在卷里变成三份独立数据。
	links := map[[2]uint64]string{}
	linkedIn := 0
	// 名字目录缓存：判断"是同一个名字"还是"折叠后同名"必须看原始名，
	// 只有字节完全一致才算重复导入（覆盖），否则另起名字，绝不悄悄冲掉别人。
	nameCache := map[string]map[string]bool{}
	renamedIn := 0
	cur := ""
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		cur = rel
		if rel == "." {
			return f.MkdirAll(dst, 0o755)
		}
		// 跨系统元数据（.DS_Store / Thumbs.db / System Volume Information…）默认不收，
		// 否则换个系统挂上来就是一屏怪文件。
		if info.Name() == metaFileName {
			return nil // 旁挂的元数据自己不吃，只在第二轮里贴回属性
		}
		if !keepJunk && fs.IsJunkName(info.Name()) {
			junk++
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := strings.TrimSuffix(dst, "/") + "/" + filepath.ToSlash(rel)
		target, renamed, terr := importTarget(f, nameCache, target, info.IsDir())
		if terr != nil {
			return terr
		}
		if renamed {
			renamedIn++
		}
		if info.IsDir() {
			return f.MkdirAll(target, uint32(info.Mode().Perm()))
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return f.Symlink(link, target)
		}
		if dev, ino, nlink, ok := fileID(info); ok && nlink > 1 {
			k := [2]uint64{dev, ino}
			if first, seen := links[k]; seen {
				if err := f.Link(first, target); err == nil {
					if perm := info.Mode().Perm(); perm != 0 {
						f.Chmod(target, uint32(perm))
					}
					linkedIn++
					return nil
				}
				// 建链接失败就退回复制，绝不丢文件
			} else {
				links[k] = target
			}
		}
		fh, err := os.Open(p)
		if err != nil {
			return err
		}
		n, err := f.WriteFrom(target, fh)
		fh.Close()
		if err != nil {
			return err
		}
		// 权限跟着源文件走（以前一律按默认 mode 落盘，拷完权限全变了）
		if perm := info.Mode().Perm(); perm != 0 {
			f.Chmod(target, uint32(perm))
		}
		if withTimes {
			mt := info.ModTime().Unix()
			f.Utimens(target, mt, mt)
		}
		count++
		bytesTotal += n
		return nil
	})
	if err != nil {
		// 每个文件一个事务：失败前已导入的文件是完整提交的，不会写坏，
		// 所以这里必须说清楚"停在哪一步、之前导了多少"，用户才好补。
		if cur != "" && cur != "." {
			return fmt.Errorf("导入 %s 失败: %w（此前已成功导入 %d 个文件）", cur, err, count)
		}
		return err
	}
	// 第二轮：把 --xattrs / --times 旁挂的元数据贴回去（目录先建好、文件先落地才贴得上）
	restored, failed := 0, 0
	if withXattrs || withTimes {
		_ = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			if err != nil || !info.IsDir() {
				return nil
			}
			files, err := readMeta(p)
			if err != nil {
				if !os.IsNotExist(err) {
					fmt.Fprintf(os.Stderr, "警告: 读取 %s 失败: %v\n", filepath.Join(p, metaFileName), err)
				}
				return nil
			}
			rel, _ := filepath.Rel(src, p)
			base := strings.TrimSuffix(dst, "/")
			if rel != "." {
				base += "/" + filepath.ToSlash(rel)
			}
			for name, me := range files {
				target := strings.TrimSuffix(base, "/") + "/" + name
				if withXattrs {
					for k, b64 := range me.Xattrs {
						v, err := base64.StdEncoding.DecodeString(b64)
						if err != nil {
							fmt.Fprintf(os.Stderr, "警告: %s 的属性 %s 不是合法 base64，跳过\n", target, k)
							failed++
							continue
						}
						if err := f.SetXattr(target, k, v); err != nil {
							fmt.Fprintf(os.Stderr, "警告: 给 %s 写属性 %s 失败: %v\n", target, k, err)
							failed++
							continue
						}
						restored++
					}
				}
				if withTimes && me.Mtime > 0 {
					f.Utimens(target, me.Mtime, me.Mtime)
				}
			}
			return nil
		})
	}
	fmt.Printf("已导入 %d 个文件 (%s) 到 %s\n", count, humanBytes(bytesTotal), dst)
	if linkedIn > 0 {
		fmt.Printf("已按硬链接重建 %d 个（同一份数据只有一个副本，改了内容两处都变）\n", linkedIn)
	}
	if renamedIn > 0 {
		fmt.Printf("已自动改名 %d 个（本卷名字折叠后与已有文件重名，改成 name~2 保住两份，没有覆盖）\n", renamedIn)
	}
	if restored > 0 || failed > 0 {
		fmt.Printf("已贴回 %d 条扩展属性", restored)
		if failed > 0 {
			fmt.Printf("（%d 条失败，见上方警告）", failed)
		}
		fmt.Println()
	}
	if junk > 0 {
		fmt.Printf("已跳过 %d 个系统垃圾项（.DS_Store / Thumbs.db / System Volume Information 之类），要保留加 --keep-junk\n", junk)
	}
	return nil
}

func cmdBench(f *fs.FS, args []string) error {
	sizeStr := "64M"
	for i := 0; i < len(args); i++ {
		if args[i] == "--size" && i+1 < len(args) {
			sizeStr = args[i+1]
		}
	}
	total, err := parseSize(sizeStr)
	if err != nil {
		return err
	}
	fmt.Printf("写入性能测试：%s\n", humanBytes(total))
	for _, chunk := range []int{4 << 10, 64 << 10, 1 << 20} {
		data := make([]byte, chunk)
		rand.Read(data)
		start := time.Now()
		written := int64(0)
		if err := f.Create("/bench.bin", 0o644); err != nil {
			return err
		}
		st, err := f.Stat("/bench.bin")
		if err != nil {
			return err
		}
		tx := f.Begin()
		in, err := tx.Inode(st.Ino)
		if err != nil {
			tx.Abort()
			return err
		}
		for written < total {
			if _, err := tx.WriteAt(in, written, data); err != nil {
				tx.Abort()
				return err
			}
			written += int64(chunk)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		d := time.Since(start)
		fmt.Printf("  块 %-6s 写入 %7.2f MiB/s（%s）\n", humanBytes(int64(chunk)),
			float64(written)/(1<<20)/d.Seconds(), d.Round(time.Millisecond))
		start = time.Now()
		var got int
		txr := f.BeginRead()
		in2, err := txr.Inode(st.Ino)
		if err != nil {
			txr.Abort()
			return err
		}
		buf := make([]byte, chunk)
		for off := int64(0); ; {
			n, err := txr.ReadAt(in2, off, buf)
			got += n
			off += int64(n)
			if err != nil || n == 0 {
				break
			}
		}
		txr.Abort()
		d = time.Since(start)
		fmt.Printf("  块 %-6s 读取 %7.2f MiB/s（%d 字节）\n", humanBytes(int64(chunk)),
			float64(got)/(1<<20)/d.Seconds(), got)
		if err := f.Remove("/bench.bin"); err != nil {
			return err
		}
		if _, err := f.GC(); err != nil {
			return err
		}
	}
	return nil
}

// openImage 以明文 sealer 打开镜像；加密卷由 fs.Open 内部替换 sealer。
func openImage(path string) (*disk.Device, error) {
	return disk.OpenFile(path, nil, 0)
}
