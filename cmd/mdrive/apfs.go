package main

// APFS 只读访问：把本机 Mac 备份盘/镜像里的东西读出来，或者整卷导进 MergeDrive。
//
//	mdrive apfs info   <dmg|img|设备>
//	mdrive apfs vols   <dmg|img|设备>
//	mdrive apfs ls     <dmg|img|设备> [目录] [--vol N] [-l] [--all]
//	mdrive apfs cat    <dmg|img|设备> <文件> [--vol N]
//	mdrive apfs extract <dmg|img|设备> <APFS 路径> --to <本地目录> [--vol N]
//	mdrive apfs import <dmg|img|设备> <APFS 路径> <mdrive 镜像> <目标目录> [--vol N]
//	mdrive apfs snaps  <dmg|img|设备> [--vol N]
//
// 全程只读：被打开的盘一个字节都不会被改。

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"mergedrive/internal/apfs"
	"mergedrive/internal/fs"
)

type apfsOpts struct {
	vol  int
	pass string
	all  bool
	long bool
	to   string
	pos  []string
}

// apfsParse 手写参数解析：标准库 flag 遇到第一个位置参数就停止，
// 而 `mdrive apfs ls 盘.dmg /dir -l` 这种写法后面还带着开关，用 flag 会把 -l 当成路径。
func apfsParse(a []string) (apfsOpts, error) {
	var o apfsOpts
	for i := 0; i < len(a); i++ {
		x := a[i]
		switch {
		case x == "--vol" || x == "-vol":
			i++
			if i >= len(a) {
				return o, errors.New("--vol 后面要跟卷号")
			}
			n, err := strconv.Atoi(a[i])
			if err != nil || n < 0 {
				return o, fmt.Errorf("卷号不合法：%q", a[i])
			}
			o.vol = n
		case x == "--pass" || x == "-pass":
			i++
			if i >= len(a) {
				return o, errors.New("--pass 后面要跟口令")
			}
			o.pass = a[i]
		case x == "--to" || x == "-to":
			i++
			if i >= len(a) {
				return o, errors.New("--to 后面要跟目录")
			}
			o.to = a[i]
		case x == "--all" || x == "-a":
			o.all = true
		case x == "-l" || x == "--long" || x == "-long":
			o.long = true
		case strings.HasPrefix(x, "--vol="):
			n, err := strconv.Atoi(strings.TrimPrefix(x, "--vol="))
			if err != nil || n < 0 {
				return o, fmt.Errorf("卷号不合法：%q", x)
			}
			o.vol = n
		case strings.HasPrefix(x, "--pass="):
			o.pass = strings.TrimPrefix(x, "--pass=")
		case strings.HasPrefix(x, "--to="):
			o.to = strings.TrimPrefix(x, "--to=")
		case strings.HasPrefix(x, "-") && x != "-":
			return o, fmt.Errorf("不认识的参数：%s", x)
		default:
			o.pos = append(o.pos, x)
		}
	}
	return o, nil
}

func apfsOpen(p, pass string) (*apfs.Container, error) {
	ct, err := apfs.Open(p, apfs.Options{Passphrase: pass})
	if err != nil {
		return nil, err
	}
	return ct, nil
}

func cmdAPFS(a []string) error {
	if len(a) == 0 {
		return errors.New("用法: mdrive apfs {info|vols|ls|cat|extract|import|snaps} <盘/镜像> …")
	}
	sub := a[0]
	opt, perr := apfsParse(a[1:])
	if perr != nil {
		return perr
	}
	vol, pass, all, long, rest := &opt.vol, &opt.pass, &opt.all, &opt.long, opt.pos
	switch sub {
	case "info", "vols":
		if len(rest) < 1 {
			return errors.New("用法: mdrive apfs info <盘/镜像>")
		}
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		fmt.Printf("容器 %s\n", ct.Path())
		fmt.Printf("  大小 %.2f MiB · 块 %d B · %s\n", float64(ct.Size())/(1<<20), ct.BlockSize(), apfs.PlatformSupport())
		for _, n := range ct.Notes() {
			fmt.Printf("  提醒: %s\n", n)
		}
		vols := ct.Volumes()
		fmt.Printf("  卷 %d 个\n", len(vols))
		fmt.Printf("  %-3s %-22s %-10s %10s %10s %8s %8s  %s\n", "#", "名称", "角色", "容量", "已用", "文件", "目录", "备注")
		for _, v := range vols {
			note := ""
			if v.Encrypted {
				note = "加密"
			}
			if v.Sealed {
				note += " 密封"
			}
			if v.OpenErr != "" {
				note += " " + v.OpenErr
			}
			fmt.Printf("  %-3d %-22s %-10s %10s %10s %8d %8d  %s\n",
				v.Index, truncRunes(v.Name, 22), v.Role, humanBytes(int64(v.Capacity)), humanBytes(int64(v.Used)),
				v.Files, v.Dirs, note)
		}
		return nil

	case "ls":
		if len(rest) < 1 {
			return errors.New("用法: mdrive apfs ls <盘/镜像> [目录]")
		}
		dir := "/"
		if len(rest) > 1 {
			dir = rest[1]
		}
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		ents, err := ct.List(*vol, dir)
		if err != nil {
			return err
		}
		if !*all {
			kept := ents[:0]
			for _, e := range ents {
				if strings.HasPrefix(e.Name, ".") {
					continue
				}
				kept = append(kept, e)
			}
			ents = kept
		}
		sort.Slice(ents, func(i, j int) bool {
			if ents[i].Dir != ents[j].Dir {
				return ents[i].Dir
			}
			return ents[i].Name < ents[j].Name
		})
		for _, e := range ents {
			if *long {
				size := "-"
				if !e.Dir {
					size = humanBytes(int64(e.Size))
				}
				fmt.Printf("%-4s %10s %s  %s\n", apfsType(e), size, apfsTimeStr(e.Mtime), e.Name)
			} else {
				suffix := ""
				if e.Dir {
					suffix = "/"
				}
				if e.Link {
					suffix = "@"
				}
				fmt.Println(e.Name + suffix)
			}
		}
		return nil

	case "cat":
		if len(rest) < 2 {
			return errors.New("用法: mdrive apfs cat <盘/镜像> <APFS 文件>")
		}
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		_, err = ct.Read(*vol, rest[1], os.Stdout)
		return err

	case "extract":
		if len(rest) < 2 {
			return errors.New("用法: mdrive apfs extract <盘/镜像> <APFS 路径> --to <本地目录>")
		}
		st := opt.to
		if st == "" {
			return errors.New("缺少 --to <本地目录>")
		}
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		src := rest[1]
		name := path.Base(src)
		if src == "/" {
			name = "root"
		}
		dstRoot := filepath.Join(st, name)
		n, files, err := apfsExport(ct, *vol, src, dstRoot, 0)
		if err != nil {
			return err
		}
		fmt.Printf("已导出 %d 个文件，%s → %s\n", files, humanBytes(n), dstRoot)
		return nil

	case "import":
		if len(rest) < 4 {
			return errors.New("用法: mdrive apfs import <盘/镜像> <APFS 路径> <mdrive 镜像> <目标目录> [--vol N] [--pass 口令]")
		}
		// 第二个 --pass 是 mdrive 镜像的口令，单独从环境变量/全局参数里取，避免和 dmg 口令混
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		mxArgs := []string{rest[2]}
		if p := os.Getenv("MDRIVE_PASS"); p != "" {
			_ = p // withFSOpts 自己会读环境变量
		}
		return withFSOpts(mxArgs, fs.OpenOptions{}, func(f *fs.FS, _ []string) error {
			src := rest[1]
			dst := rest[3]
			n, files, err := apfsImportTo(ct, *vol, src, f, dst, 0)
			if err != nil {
				return err
			}
			fmt.Printf("已导入 %d 个文件，%s → %s:%s\n", files, humanBytes(n), rest[2], dst)
			return nil
		})

	case "snaps":
		if len(rest) < 1 {
			return errors.New("用法: mdrive apfs snaps <盘/镜像>")
		}
		ct, err := apfsOpen(rest[0], *pass)
		if err != nil {
			return err
		}
		defer ct.Close()
		snaps, err := ct.Snapshots(*vol)
		if err != nil {
			return err
		}
		if len(snaps) == 0 {
			fmt.Println("这个卷没有快照")
			return nil
		}
		for _, s := range snaps {
			fmt.Printf("%-32s xid=%d  %s\n", s.Name, s.Xid, apfsTimeStr(s.Created))
		}
		return nil
	}
	return fmt.Errorf("未知的 apfs 子命令: %s", sub)
}

func apfsType(e apfs.Entry) string {
	if e.Dir {
		return "dir"
	}
	if e.Link {
		return "link"
	}
	return "file"
}

func apfsTimeStr(ns int64) string {
	if ns == 0 {
		return "—"
	}
	return time.Unix(0, ns).Format("2006-01-02 15:04")
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// apfsExport 把 APFS 里的一棵树导到本地目录（只读源）。
func apfsExport(ct *apfs.Container, vol int, src, dst string, depth int) (int64, int, error) {
	if depth > 64 {
		return 0, 0, errors.New("目录太深（超过 64 层），疑似环状链接，已停止")
	}
	st, err := ct.Stat(vol, src)
	if err != nil {
		return 0, 0, err
	}
	if st.Type != "dir" {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return 0, 0, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return 0, 0, err
		}
		n, rerr := ct.Read(vol, src, f)
		cerr := f.Close()
		if rerr != nil {
			return n, 0, rerr
		}
		if cerr != nil {
			return n, 0, cerr
		}
		return n, 1, nil
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, 0, err
	}
	ents, err := ct.List(vol, src)
	if err != nil {
		return 0, 0, err
	}
	var total int64
	var files int
	for _, e := range ents {
		if e.Name == "." || e.Name == ".." {
			continue
		}
		p := src
		if !strings.HasSuffix(p, "/") {
			p += "/"
		}
		n, fc, err := apfsExport(ct, vol, p+e.Name, filepath.Join(dst, e.Name), depth+1)
		if err != nil {
			// 单个条目读不了不该让整次导出失败：报出来，继续下一个
			fmt.Fprintf(os.Stderr, "  跳过 %s/%s：%v\n", strings.TrimSuffix(p, "/"), e.Name, err)
			continue
		}
		total += n
		files += fc
	}
	return total, files, nil
}

// apfsImportTo 把 APFS 里的一棵树写进 MergeDrive 卷的 dst 目录。
func apfsImportTo(ct *apfs.Container, vol int, src string, f *fs.FS, dst string, depth int) (int64, int, error) {
	if depth > 64 {
		return 0, 0, errors.New("目录太深（超过 64 层），已停止")
	}
	st, err := ct.Stat(vol, src)
	if err != nil {
		return 0, 0, err
	}
	if st.Type != "dir" {
		pr, pw := io.Pipe()
		go func() {
			_, e := ct.Read(vol, src, pw)
			pw.CloseWithError(e)
		}()
		n, werr := f.WriteFrom(dst, pr)
		io.Copy(io.Discard, pr) // 写失败时把管道排空，避免读侧卡住
		pr.Close()
		return n, 1, werr
	}
	if err := f.MkdirAll(dst, 0o755); err != nil {
		return 0, 0, err
	}
	ents, err := ct.List(vol, src)
	if err != nil {
		return 0, 0, err
	}
	var total int64
	var files int
	for _, e := range ents {
		if e.Name == "." || e.Name == ".." {
			continue
		}
		p := strings.TrimSuffix(src, "/") + "/" + e.Name
		n, fc, err := apfsImportTo(ct, vol, p, f, path.Join(dst, e.Name), depth+1)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  跳过 %s：%v\n", p, err)
			continue
		}
		total += n
		files += fc
	}
	return total, files, nil
}
