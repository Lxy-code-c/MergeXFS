package fs

import (
	"errors"
	"testing"
)

func TestFollowSymlinkFileAndDir(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.Mkdir("/dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/dir/file.txt", []byte("DATA")); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/real", []byte("REAL")); err != nil {
		t.Fatal(err)
	}

	// 文件软链：单跳 + 三跳链
	if err := f.Symlink("/real", "/l1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("/l1", "/l2"); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("/l2", "/l3"); err != nil {
		t.Fatal(err)
	}
	p, in, err := f.Follow("/l3")
	if err != nil {
		t.Fatalf("跟随三跳链失败: %v", err)
	}
	if p != "/real" || in.IsDir() || in.IsSymlink() {
		t.Fatalf("三跳链解析结果: %s ino=%d type=%d", p, in.Ino, in.Type())
	}
	got, _ := f.ReadAll(p)
	if string(got) != "REAL" {
		t.Fatalf("跟随后内容不符: %q", got)
	}

	// 目录软链：Follow 必须落到目标目录，可列目录
	if err := f.Symlink("/dir", "/sdir"); err != nil {
		t.Fatal(err)
	}
	dp, din, err := f.Follow("/sdir")
	if err != nil {
		t.Fatalf("跟随目录软链失败: %v", err)
	}
	if !din.IsDir() {
		t.Fatalf("目录软链未解析到目录: type=%d", din.Type())
	}
	ents, err := f.List(dp)
	if err != nil {
		t.Fatalf("列跟随后的目录失败: %v", err)
	}
	if len(ents) != 1 || ents[0].Name != "file.txt" {
		t.Fatalf("目录软链列目录异常: %+v", ents)
	}

	// 中间段软链：/sdir/file.txt 也要能解析到目标文件
	got, err = f.ReadAll("/sdir/file.txt")
	if err != nil {
		t.Fatalf("穿过目录软链读文件失败: %v", err)
	}
	if string(got) != "DATA" {
		t.Fatalf("穿链读回内容不符: %q", got)
	}

	// stat 软链本体仍要看到链接，而不是被解析成目标
	st, serr := f.Stat("/sdir")
	if serr != nil || !st.IsSymlink() {
		t.Fatalf("stat 应保留软链本体: %+v %v", st, err)
	}
}

func TestFollowRelativeTarget(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()
	if err := f.Mkdir("/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/real", []byte("R")); err != nil {
		t.Fatal(err)
	}
	// 相对目标 ../real 挂在 /sub 下，应解析到 /real
	if err := f.Symlink("../real", "/sub/rel"); err != nil {
		t.Fatal(err)
	}
	p, in, err := f.Follow("/sub/rel")
	if err != nil {
		t.Fatalf("相对软链跟随失败: %v", err)
	}
	if p != "/real" {
		t.Fatalf("相对目标解析路径: %s", p)
	}
	_ = in
}

func TestFollowDanglingAndCycle(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	// 悬空软链：目标不存在，报 ErrNotFound
	if err := f.Symlink("/nope", "/dangle"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Follow("/dangle"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("悬空软链应报 ErrNotFound: %v", err)
	}

	// 软链环：c1 -> c2 -> c1
	if err := f.Symlink("/c2", "/c1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("/c1", "/c2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Follow("/c1"); !errors.Is(err, ErrSymlinkCycle) {
		t.Fatalf("软链环应报 ErrSymlinkCycle: %v", err)
	}
}
