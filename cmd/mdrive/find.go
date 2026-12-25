package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"mergedrive/internal/fs"
)

// cmdFind 在卷里按名字找东西。参数：关键词（可带 * ?）、-i、-type f|d、--max N。
func cmdFind(f *fs.FS, args []string) error {
	var (
		opt  fs.FindOpts
		rest []string
		typ  string
	)
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-i" || a == "--ignore-case":
			opt.IgnoreCase = true
		case a == "-type" || a == "--type":
			if i+1 >= len(args) {
				return fmt.Errorf("-type 后面要跟 f 或 d")
			}
			typ = args[i+1]
			i++
		case strings.HasPrefix(a, "-type="):
			typ = strings.TrimPrefix(a, "-type=")
		case a == "--max" || a == "-max":
			if i+1 >= len(args) {
				return fmt.Errorf("--max 后面要跟数字")
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n <= 0 {
				return fmt.Errorf("--max 要给正整数")
			}
			opt.Max = n
			i++
		case strings.HasPrefix(a, "--max="):
			n, err := strconv.Atoi(strings.TrimPrefix(a, "--max="))
			if err != nil || n <= 0 {
				return fmt.Errorf("--max 要给正整数")
			}
			opt.Max = n
		case a == "-h" || a == "--help":
			fmt.Println("用法: mdrive find <镜像> <名字或通配> [-i] [-type f|d] [--max 200]")
			return nil
		default:
			rest = append(rest, a)
		}
	}
	switch typ {
	case "":
	case "f":
		opt.FilesOnly = true
	case "d":
		opt.DirsOnly = true
	default:
		return fmt.Errorf("-type 只能是 f（文件）或 d（目录）")
	}
	if len(rest) == 0 {
		return fmt.Errorf("用法: mdrive find <镜像> <名字或通配> [-i] [-type f|d] [--max 200]")
	}
	// 关键词里带空格的情况：把剩下的位置参数拼回去
	opt.Pattern = strings.Join(rest, " ")

	hits, err := f.Find(opt)
	if err != nil && len(hits) == 0 {
		return err
	}
	if len(hits) == 0 {
		fmt.Println("没有找到匹配的名字")
	} else {
		for _, h := range hits {
			kind := "文件"
			if h.Dir {
				kind = "目录"
			}
			fmt.Printf("%-8s %9s  %s  %s\n", kind, humanBytes(int64(h.Size)),
				time.Unix(0, h.Mtime).Format("2006-01-02 15:04"), h.Path)
		}
		fmt.Printf("共 %d 条\n", len(hits))
	}
	if err != nil {
		fmt.Printf("注意: %v\n", err)
	}
	return nil
}

// cmdDiff 比较某个快照与当前卷内容。参数：快照 id、-q。
func cmdDiff(f *fs.FS, args []string) error {
	var (
		quiet bool
		rest  []string
	)
	for _, a := range args {
		switch a {
		case "-q", "--quiet":
			quiet = true
		case "-h", "--help":
			fmt.Println("用法: mdrive diff <镜像> <快照 id> [-q]")
			return nil
		default:
			rest = append(rest, a)
		}
	}
	if len(rest) != 1 {
		return fmt.Errorf("用法: mdrive diff <镜像> <快照 id>（先用 mdrive snap <镜像> list 看编号）")
	}
	id, err := strconv.ParseUint(strings.TrimPrefix(rest[0], "#"), 10, 64)
	if err != nil {
		return fmt.Errorf("快照 id 要是数字，实际 %q", rest[0])
	}
	entries, err := f.DiffSnapshot(id)
	if err != nil {
		return err
	}
	var add, del, mod int
	for _, e := range entries {
		switch e.Kind {
		case fs.DiffAdded:
			add++
		case fs.DiffRemoved:
			del++
		default:
			mod++
		}
		if quiet {
			continue
		}
		switch e.Kind {
		case fs.DiffAdded:
			fmt.Printf("+ %-60s %9s\n", e.Path, humanBytes(int64(e.NewSize)))
		case fs.DiffRemoved:
			fmt.Printf("- %-60s %9s\n", e.Path, humanBytes(int64(e.OldSize)))
		default:
			if e.OldSize != e.NewSize {
				fmt.Printf("~ %-60s %9s → %s\n", e.Path, humanBytes(int64(e.OldSize)), humanBytes(int64(e.NewSize)))
			} else {
				fmt.Printf("~ %-60s %9s（内容或权限变了）\n", e.Path, humanBytes(int64(e.NewSize)))
			}
		}
	}
	if len(entries) == 0 {
		fmt.Printf("快照 #%d 与当前内容一致，没有差异\n", id)
		return nil
	}
	fmt.Printf("共 %d 处差异：新增 %d、删除 %d、修改 %d\n", len(entries), add, del, mod)
	return nil
}

// cmdHarden 把加密卷里已占用的块逐块重封（换掉旧格式里恒为 0 的 nonce 盐）。
func cmdHarden(f *fs.FS, args []string) error {
	quiet := false
	check := false
	for _, a := range args {
		switch a {
		case "-q", "--quiet":
			quiet = true
		case "--check":
			check = true
		case "-h", "--help":
			fmt.Println("用法: mdrive harden <镜像> [--pass 口令] [-q]")
			return nil
		default:
			return fmt.Errorf("未知参数 %q（用法: mdrive harden <镜像> [-q]）", a)
		}
	}
	if !f.Encrypted() {
		return fmt.Errorf("这个卷没有加密，不需要重封（nonce 复用只影响加密卷）")
	}
	if check {
		legacy, total, err := f.CountLegacySalts(nil)
		if err != nil {
			return err
		}
		fmt.Printf("块盐体检：已占用数据块 %d 个，其中旧格式（盐为 0）%d 个\n", total, legacy)
		if legacy == 0 {
			fmt.Println("结论：全部是新格式，没有 nonce 复用风险。")
			return nil
		}
		fmt.Printf("结论：有 %d 个块存在 nonce 复用风险，跑一次 mdrive harden <镜像> 洗一遍即可。\n", legacy)
		return nil
	}
	if !quiet {
		fmt.Println("注意：重封之后 v0.1.24 及更早的旧版本就读不了这个卷了（新版本照常读老卷）。")
		fmt.Println("正在逐块重封（内容不变，只换 nonce 盐）；中途中断可以再跑一次接着洗。")
	}
	n, err := f.ResealAll(func(done, total uint64) {
		if quiet || total == 0 {
			return
		}
		pct := done * 100 / total
		fmt.Printf("\r  重封 %d/%d 块 (%d%%)", done, total, pct)
	})
	if !quiet {
		fmt.Println()
	}
	if err != nil {
		return err
	}
	fmt.Printf("重封完成：%d 个块已换新盐（旧格式的 nonce 复用风险已消除）\n", n)
	return nil
}

// cmdUsage 统计目录/文件占用：总大小、文件/目录数，外加顶层各项的明细（按占用降序）。
// 用法：mdrive usage <镜像> [路径]
func cmdUsage(f *fs.FS, args []string) error {
	path := "/"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		path = args[0]
	}
	u, err := f.Usage(path)
	if err != nil {
		return err
	}
	fmt.Printf("路径 %s：%s，文件 %d，目录 %d，符号链接 %d\n",
		path, humanBytes(int64(u.Bytes)), u.Files, u.Dirs, u.Links)

	ents, err := f.List(path)
	if err != nil {
		return nil // 给的是文件，没有子项明细
	}
	type row struct {
		name  string
		bytes uint64
		isDir bool
	}
	rows := make([]row, 0, len(ents))
	for _, e := range ents {
		child := path
		if !strings.HasSuffix(child, "/") {
			child += "/"
		}
		child += e.Name
		cu, err := f.Usage(child)
		if err != nil {
			continue
		}
		rows = append(rows, row{name: e.Name, bytes: cu.Bytes, isDir: cu.Dirs > 0})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].bytes > rows[j].bytes })
	for _, r := range rows {
		mark := ""
		if r.isDir {
			mark = "/"
		}
		fmt.Printf("  %-30s %10s%s\n", r.name+mark, humanBytes(int64(r.bytes)), "")
	}
	return nil
}
