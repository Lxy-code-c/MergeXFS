package fs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"mergedrive/internal/btree"
)

func bigXattr(n int, ch byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = ch + byte(i%7)
	}
	return b
}

// TestXattrBlobRoundTrip 1.5 MiB 的资源分支式大属性：写入、重开、读回、体检。
func TestXattrBlobRoundTrip(t *testing.T) {
	f, dev := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	val := bigXattr(1500*1024, 'A')
	if err := f.SetXattr("/f", "user.resourcefork", val); err != nil {
		t.Fatalf("1.5 MiB 属性写入失败: %v", err)
	}
	got, err := f.GetXattr("/f", "user.resourcefork")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatalf("读回内容不一致：%d 字节 vs %d 字节", len(got), len(val))
	}
	in, err := f.Stat("/f")
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Xattrs) != 1 {
		t.Fatalf("属性条数 %d", len(in.Xattrs))
	}
	if size, ok := IsXattrBlob(in.Xattrs[0].Value); !ok || size != uint64(len(val)) {
		t.Fatalf("inode 里应当只留 25 字节标记，实际 %d 字节", len(in.Xattrs[0].Value))
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if rep.XattrChunks != xattrChunks(uint64(len(val))) {
		t.Fatalf("体检统计块数 %d，期望 %d", rep.XattrChunks, xattrChunks(uint64(len(val))))
	}
	f.Close()

	f2 := reopen(t, dev, "")
	defer f2.Close()
	got, err = f2.GetXattr("/f", "user.resourcefork")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatal("重开后大属性内容变了")
	}
}

// TestXattrBlobReplaceShrinkReclaim 覆盖写小值后，原来的块要全部回收。
func TestXattrBlobReplaceShrinkReclaim(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	_, _, free0 := f.Statfs()
	val := bigXattr(600*1024, 'B')
	if err := f.SetXattr("/f", "user.blob", val); err != nil {
		t.Fatal(err)
	}
	_, _, free1 := f.Statfs()
	if free1 >= free0 {
		t.Fatalf("写大属性后空闲块没有减少：%d -> %d", free0, free1)
	}
	if err := f.SetXattr("/f", "user.blob", []byte("small")); err != nil {
		t.Fatal(err)
	}
	got, err := f.GetXattr("/f", "user.blob")
	if err != nil || string(got) != "small" {
		t.Fatalf("覆盖成小值后读回 %q, %v", got, err)
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if rep.XattrChunks != 0 {
		t.Fatalf("旧块没有回收，还剩 %d 块", rep.XattrChunks)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	_, _, free2 := f.Statfs()
	if free2 < free0-2 {
		t.Fatalf("块没有归还：初始 %d，现在 %d", free0, free2)
	}

	// 删除属性同样要回收
	if err := f.SetXattr("/f", "user.blob2", bigXattr(400*1024, 'C')); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveXattr("/f", "user.blob2"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GetXattr("/f", "user.blob2"); err == nil {
		t.Fatal("删除后还能读到")
	}
	rep, err = f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if rep.XattrChunks != 0 {
		t.Fatalf("删除后仍残留 %d 个属性块（孤儿块）", rep.XattrChunks)
	}
}

// TestXattrBlobCopyIndependent 复制文件后两份属性互不影响（不能共用块）。
func TestXattrBlobCopyIndependent(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/a", []byte("data")); err != nil {
		t.Fatal(err)
	}
	val := bigXattr(300*1024, 'D')
	if err := f.SetXattr("/a", "user.blob", val); err != nil {
		t.Fatal(err)
	}
	if err := f.Copy("/a", "/b", false); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveXattr("/b", "user.blob"); err != nil {
		t.Fatal(err)
	}
	got, err := f.GetXattr("/a", "user.blob")
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("删副本的属性把源文件的属性带走了: %v", err)
	}
	if err := f.SetXattr("/a", "user.blob", []byte("host")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GetXattr("/b", "user.blob"); err == nil {
		t.Fatal("副本上已删除的属性又出现了")
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if rep.XattrChunks != 0 {
		t.Fatalf("复制+改写的块没有回收，剩 %d", rep.XattrChunks)
	}
}

// TestXattrBlobSnapshotRollback 快照回滚要能恢复属性（外置块也算在快照里）。
func TestXattrBlobSnapshotRollback(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	val := bigXattr(200*1024, 'E')
	if err := f.SetXattr("/f", "user.blob", val); err != nil {
		t.Fatal(err)
	}
	snap, err := f.Snapshot("before")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.SetXattr("/f", "user.blob", []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if err := f.Rollback(snap.ID); err != nil {
		t.Fatal(err)
	}
	got, err := f.GetXattr("/f", "user.blob")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatalf("回滚后属性没有恢复：%d 字节", len(got))
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
}

// TestXattrBlobFsckMissingChunk 块被删掉后，体检要发现并给出可读错误，--repair 能修好。
func TestXattrBlobFsckMissingChunk(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	val := bigXattr(100*1024, 'F')
	if err := f.SetXattr("/f", "user.blob", val); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/f")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := IsXattrBlob(in.Xattrs[0].Value); !ok {
		t.Fatal("应当已经是外置属性")
	}
	xid := binary.BigEndian.Uint64(in.Xattrs[0].Value[5:13])
	tx := f.Begin()
	if _, err := tx.fs.tree.Delete(btree.MakeKey(btree.TXattr, xid, 3)); err != nil {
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
		t.Fatal("缺块的属性没有被体检发现")
	}
	joined := strings.Join(rep.Errors, "；")
	if !strings.Contains(joined, "扩展属性") {
		t.Fatalf("体检报错不可读: %s", joined)
	}
	rep, err = f.Fsck(true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Repaired == 0 {
		t.Fatalf("修复没做任何事: %v", rep.Errors)
	}
	if _, err := f.GetXattr("/f", "user.blob"); err == nil {
		t.Fatal("坏属性应当被摘掉")
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("修复后体检仍有问题: %v %v", err, rep.Errors)
	}
}

// TestXattrBlobRenameKeepsValue 改名、改权限都不该影响外置属性。
func TestXattrBlobRenameKeepsValue(t *testing.T) {
	f, _ := mkfsMem(t, 2048, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/old", []byte("data")); err != nil {
		t.Fatal(err)
	}
	val := bigXattr(80*1024, 'G')
	if err := f.SetXattr("/old", "user.blob", val); err != nil {
		t.Fatal(err)
	}
	if err := f.Rename("/old", "/new"); err != nil {
		t.Fatal(err)
	}
	if err := f.Chmod("/new", 0600); err != nil {
		t.Fatal(err)
	}
	got, err := f.GetXattr("/new", "user.blob")
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("改名后属性丢了: %v", err)
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
}

// TestXattrManySmallStayInline 小属性仍内联，老版本可读（不产生外置块）。
func TestXattrManySmallStayInline(t *testing.T) {
	f, _ := mkfsMem(t, 1024, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	if err := f.SetXattr("/f", "user.a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := f.SetXattr("/f", "user.b", []byte("2")); err != nil {
		t.Fatal(err)
	}
	in, err := f.Stat("/f")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range in.Xattrs {
		if _, ok := IsXattrBlob(x.Value); ok {
			t.Fatalf("小属性 %s 不该外置", x.Name)
		}
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if rep.XattrChunks != 0 {
		t.Fatalf("没写大属性却出现了 %d 个属性块", rep.XattrChunks)
	}
}

// TestManyXattrsSpillAll：属性条数不再受 inode 记录大小限制。
// 以前只会把"刚写的那一条"外置，其余仍内联，属性一多照样撑爆；
// 现在按"大的先走"逐条外置，直到整体装得下。
func TestManyXattrsSpillAll(t *testing.T) {
	f, dev := mkfsMem(t, 2048, FormatOptions{})
	if err := f.WriteFile("/many", []byte("data")); err != nil {
		t.Fatal(err)
	}
	const n = 16
	val := func(i int) []byte {
		b := make([]byte, 700)
		for j := range b {
			b[j] = byte(i*37 + j)
		}
		return b
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("user.k%02d", i)
		if err := f.SetXattr("/many", name, val(i)); err != nil {
			t.Fatalf("第 %d 条属性写不进去: %v", i, err)
		}
	}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("user.k%02d", i)
		got, err := f.GetXattr("/many", name)
		if err != nil {
			t.Fatalf("读第 %d 条: %v", i, err)
		}
		if !bytes.Equal(got, val(i)) {
			t.Fatalf("第 %d 条内容不一致: %d 字节", i, len(got))
		}
	}
	st, err := f.Stat("/many")
	if err != nil {
		t.Fatal(err)
	}
	blobs := 0
	for _, x := range st.Xattrs {
		if _, _, ok := parseXattrMarker(x.Name, x.Value); ok {
			blobs++
		}
	}
	if blobs == 0 {
		t.Fatal("16 条 700 字节属性不可能全塞进 4 KiB 的 inode，应当有外置的")
	}
	if report, err := f.Fsck(false); err != nil || report == nil {
		t.Fatalf("fsck 报错: %v", err)
	}

	// 重开：标记要能解析，内容不丢
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f = reopen(t, dev, "")
	defer f.Close()
	for i := 0; i < n; i++ {
		got, err := f.GetXattr("/many", fmt.Sprintf("user.k%02d", i))
		if err != nil || !bytes.Equal(got, val(i)) {
			t.Fatalf("重开后第 %d 条不一致: %v", i, err)
		}
	}
	// 删掉几条，剩下仍可读，且不留下垃圾块
	for i := 0; i < 4; i++ {
		if err := f.RemoveXattr("/many", fmt.Sprintf("user.k%02d", i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 4; i < n; i++ {
		if got, err := f.GetXattr("/many", fmt.Sprintf("user.k%02d", i)); err != nil || !bytes.Equal(got, val(i)) {
			t.Fatalf("删除后第 %d 条不一致: %v", i, err)
		}
	}
	if _, err := f.Fsck(false); err != nil {
		t.Fatalf("删除后 fsck 报错: %v", err)
	}
	// 把外置的大值换成小值，应当能回到内联
	if err := f.SetXattr("/many", "user.k05", []byte("small")); err != nil {
		t.Fatal(err)
	}
	st, _ = f.Stat("/many")
	for _, x := range st.Xattrs {
		if x.Name == "user.k05" {
			if _, _, ok := parseXattrMarker(x.Name, x.Value); ok {
				t.Fatal("换成小值后仍是外置标记")
			}
		}
	}
	if got, _ := f.GetXattr("/many", "user.k05"); string(got) != "small" {
		t.Fatalf("换成小值后读回: %q", got)
	}
}
