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

// 单副本数据块损坏：修完必须能读（坏的那一段读作零），且 fsck 干净退出。
// 旧版本这里只报不修，坏块让整个文件永远打不开。
func TestFsckRepairsCorruptDataBlock(t *testing.T) {
	f, dev := mkfsMem(t, 512, FormatOptions{})
	body := bytes.Repeat([]byte("A"), 5000) // 两个 chunk，坏第一个
	if err := f.WriteFile("/bad", body); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/bad")
	if err != nil {
		t.Fatal(err)
	}
	rtx := f.BeginRead()
	ei, ok, err := rtx.ExtentAt(in.Ino, 0)
	rtx.Abort()
	if err != nil || !ok {
		t.Fatalf("取 extent 失败: %v", err)
	}
	dev.CorruptBlock(ei.Phys[0])

	rep, err := f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatal("坏块必须被报出来")
	}
	rep, err = f.Fsck(true)
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("修完仍报错: %v", rep.Errors)
	}
	if rep.Repaired == 0 || len(rep.Notes) == 0 {
		t.Fatalf("应记录修复项与代价说明: %+v", rep)
	}
	// 救不回来的单副本坏块应登记进持久化坏块表
	registered := f.BadBlockList()
	found := false
	for _, b := range registered {
		if b == ei.Phys[0] {
			found = true
		}
	}
	if !found {
		t.Fatalf("坏块 %d 未登记，登记表: %v", ei.Phys[0], registered)
	}
	got, err := f.ReadAll("/bad")
	if err != nil {
		t.Fatalf("修完应能读: %v", err)
	}
	if len(got) != len(body) {
		t.Fatalf("大小变了: %d != %d", len(got), len(body))
	}
	if !bytes.Equal(got[:ChunkSize], make([]byte, ChunkSize)) {
		t.Fatal("坏掉的第 0 块应读作零")
	}
	if !bytes.Equal(got[ChunkSize:], body[ChunkSize:]) {
		t.Fatal("后面的块不该受影响")
	}
	if rep2, err := f.Fsck(false); err != nil || !rep2.OK() {
		t.Fatalf("修完再查应健康: %v %v", err, rep2.Errors)
	}
}

// 双副本：一份坏、一份好，修完数据必须一模一样地还原。
func TestFsckHealsBadReplica(t *testing.T) {
	f, dev := mkfsMem(t, 512, FormatOptions{Replicas: 2})
	body := bytes.Repeat([]byte("Z"), 3000)
	if err := f.WriteFile("/r", body); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/r")
	if err != nil {
		t.Fatal(err)
	}
	rtx := f.BeginRead()
	ei, ok, err := rtx.ExtentAt(in.Ino, 0)
	rtx.Abort()
	if err != nil || !ok {
		t.Fatalf("取 extent 失败: %v", err)
	}
	dev.CorruptBlock(ei.Phys[0])
	rep, err := f.Fsck(true)
	if err != nil {
		t.Fatalf("修复失败: %v", err)
	}
	if !rep.OK() {
		t.Fatalf("有副可救却报错: %v", rep.Errors)
	}
	got, err := f.ReadAll("/r")
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("副本自愈后内容应完好: %v", err)
	}
}

// 目录项键哈希与名字不符：文件在盘上但按名字查不到，必须报出来并重挂回去。
func TestFsckRepairsDirentHashMismatch(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	if err := f.WriteFile("/here.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/here.txt")
	if err != nil {
		t.Fatal(err)
	}
	tx := f.Begin()
	if _, err := tx.fs.tree.Delete(f.direntKey(1, "here.txt")); err != nil {
		t.Fatal(err)
	}
	// 故意挂到一个错哈希上（模拟元数据被改写）
	wrong := btreeDirentKey(1, hashName("here.txt")+12345)
	if err := tx.fs.tree.Put(wrong, encodeDirents([]DirEntry{{Name: "here.txt", Ino: in.Ino, Type: TypeFile}})); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Stat("/here.txt"); err == nil {
		t.Fatal("挂错哈希之后按名字不该还能查到")
	}
	rep, err := f.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	hit := false
	for _, e := range rep.Errors {
		if strings.Contains(e, "哈希与名字不符") {
			hit = true
		}
	}
	if !hit {
		t.Fatalf("没报出哈希错位: %v", rep.Errors)
	}
	rep, err = f.Fsck(true)
	if err != nil || !rep.OK() {
		t.Fatalf("修复失败: %v %v", err, rep.Errors)
	}
	got, err := f.ReadAll("/here.txt")
	if err != nil || string(got) != "x" {
		t.Fatalf("重挂后应能按名字读到: %v", err)
	}
}
