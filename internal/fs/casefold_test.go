package fs

import (
	"strings"
	"testing"
)

func mkfsCasefold(t *testing.T, blocks uint64) *FS {
	t.Helper()
	f, _ := mkfsMem(t, blocks, FormatOptions{Casefold: true})
	return f
}

// TestCasefoldLookup 不区分大小写的卷：大小写随便写都能找到同一个文件。
func TestCasefoldLookup(t *testing.T) {
	f := mkfsCasefold(t, 512)
	defer f.Close()

	if err := f.WriteFile("/README", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/readme", "/ReadMe", "/rEaDmE"} {
		in, err := f.Stat(p)
		if err != nil {
			t.Fatalf("用 %s 找不到 /README: %v", p, err)
		}
		if in.Size != 2 {
			t.Fatalf("%s 找到的 inode 大小 %d", p, in.Size)
		}
	}
	got, err := f.ReadAll("/readme")
	if err != nil || string(got) != "hi" {
		t.Fatalf("按不同大小写读取失败: %v", err)
	}
	// 列表里仍然是用户写的原始大小写
	ents, err := f.List("/")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ents {
		if e.Name == "README" {
			found = true
		}
		if strings.EqualFold(e.Name, "readme") && e.Name != "README" {
			t.Fatalf("目录里出现了第二个同名的项: %q", e.Name)
		}
	}
	if !found {
		t.Fatal("原始大小写丢了")
	}
}

// TestCasefoldRejectDuplicate 折叠后同名的新文件要拒掉，并指出已有写法。
func TestCasefoldRejectDuplicate(t *testing.T) {
	f := mkfsCasefold(t, 512)
	defer f.Close()

	if err := f.WriteFile("/README", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	// 跟 macOS 一样：用另一种写法"创建"其实是打开已有文件（截断），不会多出一份
	if err := f.Create("/Readme", 0644); err != nil {
		t.Fatalf("按不同大小写打开已有文件不该报错: %v", err)
	}
	if in, err := f.Stat("/README"); err != nil || in.Size != 0 {
		t.Fatalf("应打开同一份文件并截断: size=%d err=%v", in.Size, err)
	}
	if ents, _ := f.List("/"); len(ents) != 1 {
		t.Fatalf("文件数变成了 %d，应当仍只有一份", len(ents))
	}
	err := f.Mkdir("/ReAdMe", 0755)
	if err == nil {
		t.Fatal("折叠同名的目录应当被拒绝")
	}
	if !strings.Contains(err.Error(), "已有") || !strings.Contains(err.Error(), "README") {
		t.Fatalf("报错没说明撞上的是哪个名字: %v", err)
	}
}

// TestCasefoldUnicodeNFD macOS 写 NFD、Windows 写 NFC，在这类卷上应视为同一个名字。
func TestCasefoldUnicodeNFD(t *testing.T) {
	f := mkfsCasefold(t, 512)
	defer f.Close()

	nfc := "café.txt"       // U+00E9
	nfd := "cafe\u0301.txt" // e + U+0301
	if err := f.WriteFile("/"+nfc, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("/" + nfd); err != nil {
		t.Fatalf("NFD 写法找不到 NFC 名字: %v", err)
	}
	if err := f.Mkdir("/CAFÉ.txt", 0755); err == nil {
		t.Fatal("大小写+分解都不同的同名目录应当被拒绝")
	} else if !strings.Contains(err.Error(), "已有") {
		t.Fatalf("报错不够清楚: %v", err)
	}
	// 重音不同的名字仍然是两个文件（不能把 café 和 cafe 混成一个）
	if err := f.WriteFile("/cafe.txt", []byte("y")); err != nil {
		t.Fatalf("cafe.txt 与 café.txt 应当可以共存: %v", err)
	}
}

// TestCasefoldRenameAndRemove 改名/删除也走折叠比较。
func TestCasefoldRenameAndRemove(t *testing.T) {
	f := mkfsCasefold(t, 512)
	defer f.Close()

	if err := f.WriteFile("/Data.TXT", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := f.Rename("/data.txt", "/moved.txt"); err != nil {
		t.Fatalf("按不同大小写改名失败: %v", err)
	}
	if _, err := f.Stat("/DATA.TXT"); err == nil {
		t.Fatal("改名后旧名字还在")
	}
	if err := f.WriteFile("/Moved.txt", []byte("v2")); err != nil {
		t.Fatalf("改名后按不同大小写写入失败: %v", err)
	}
	got, err := f.ReadAll("/moved.txt")
	if err != nil || string(got) != "v2" {
		t.Fatalf("覆盖写失败: %v", err)
	}
	if err := f.Remove("/MOVED.TXT"); err != nil {
		t.Fatalf("按不同大小写删除失败: %v", err)
	}
	if _, err := f.Stat("/moved.txt"); err == nil {
		t.Fatal("删除后还能找到")
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
}

// TestCaseSensitiveStillDistinguishes 默认卷仍然是区分大小写的（Linux 习惯）。
func TestCaseSensitiveStillDistinguishes(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/README", []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/readme", []byte("b")); err != nil {
		t.Fatalf("区分大小写的卷应允许 README 与 readme 共存: %v", err)
	}
	if _, err := f.Stat("/Readme"); err == nil {
		t.Fatal("区分大小写的卷不该模糊匹配")
	}
}

// TestCasefoldFsckFlagsDuplicates 卷上已经存在折叠重名（第三方镜像/历史数据）时，体检要点出来。
func TestCasefoldFsckFlagsDuplicates(t *testing.T) {
	f := mkfsCasefold(t, 512)
	defer f.Close()

	if err := f.WriteFile("/a.txt", []byte("1")); err != nil {
		t.Fatal(err)
	}
	// 绕过重名检查，直接在同一个哈希桶里塞第二个折叠同名的项，模拟外部构造的镜像
	tx := f.Begin()
	key := f.direntKey(1, "A.TXT")
	v, ok, err := tx.fs.tree.Get(key)
	if err != nil || !ok {
		t.Fatalf("读桶失败: %v ok=%v", err, ok)
	}
	es, err := decodeDirents(v)
	if err != nil {
		t.Fatal(err)
	}
	ino, err := tx.newInode(0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.putInode(ino); err != nil {
		t.Fatal(err)
	}
	es = append(es, DirEntry{Name: "A.TXT", Ino: ino.Ino, Type: TypeFile})
	if err := tx.fs.tree.Put(key, encodeDirents(es)); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rep, err := f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatal("折叠重名没有被体检发现")
	}
	joined := strings.Join(rep.Errors, "；")
	if !strings.Contains(joined, "折叠后同名") {
		t.Fatalf("体检报错不可读: %s", joined)
	}
}
