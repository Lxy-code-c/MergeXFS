package fs

import (
	"bytes"
	"strings"
	"testing"
)

// 文件缩短后遗留的"末尾之外的块"必须被报出来并清掉。
func TestFsckRepairsExtentBeyondEOF(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	if err := f.WriteFile("/c", bytes.Repeat([]byte("C"), 9000)); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/c")
	if err != nil {
		t.Fatal(err)
	}
	tx := f.Begin()
	in.Size = 10 // 只改大小、不动 extent：模拟"截短没清块"
	if err := tx.putInode(in); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rep, err := f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range rep.Errors {
		if strings.Contains(e, "文件末尾之外") {
			found = true
		}
	}
	if !found {
		t.Fatalf("没报出末尾之外的块: %v", rep.Errors)
	}
	if _, err := f.Fsck(true); err != nil {
		t.Fatal(err)
	}
	rep, err = f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("修复后还有问题: %v", rep.Errors)
	}
	got, err := f.ReadAll("/c")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != strings.Repeat("C", 10) {
		t.Fatalf("内容不对: %q", got)
	}
}

// ".." 这种名字在真实系统里是目录项保留名，出现在数据里只能删掉。
func TestFsckRepairsIllegalDirentName(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	if err := f.WriteFile("/ok", []byte("x")); err != nil {
		t.Fatal(err)
	}
	tx := f.Begin()
	k := f.direntKey(1, "..")
	v := encodeDirents([]DirEntry{{Name: "..", Ino: 1, Type: TypeDir}})
	if err := tx.fs.tree.Put(k, v); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	rep, err := f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range rep.Errors {
		if strings.Contains(e, "非法名字") {
			found = true
		}
	}
	if !found {
		t.Fatalf("没报出非法名字: %v", rep.Errors)
	}
	if _, err := f.Fsck(true); err != nil {
		t.Fatal(err)
	}
	rep, err = f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("修复后还有问题: %v", rep.Errors)
	}
}

// 掉电在"镜像已扩容、超级块未写"窗口：重开必须认领尾部，且之后还能继续扩容。
func TestOpenAdoptsGrownDevice(t *testing.T) {
	f, dev := mkfsMem(t, 256, FormatOptions{})
	if err := f.WriteFile("/k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	old := f.Super().TotalBlocks
	f.Close()
	if err := dev.Grow(512); err != nil {
		t.Fatal(err)
	}
	f2 := reopen(t, dev, "")
	if got := f2.Super().TotalBlocks; got != 512 {
		t.Fatalf("打开后容量 %d，期望认领到 512（原来 %d）", got, old)
	}
	if err := f2.Grow(512); err == nil {
		t.Fatal("目标与当前一致时应报错或幂等，不该静默")
	}
	if err := dev.Grow(768); err != nil {
		t.Fatal(err)
	}
	if err := f2.Grow(768); err != nil {
		t.Fatalf("认领后应能继续扩容: %v", err)
	}
	if got := f2.Super().TotalBlocks; got != 768 {
		t.Fatalf("扩容后 %d", got)
	}
	rep, err := f2.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("扩容后 fsck: %v %v", err, rep.Errors)
	}
}
