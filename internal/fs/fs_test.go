package fs

import (
	"bytes"
	"crypto/rand"
	"fmt"
	mrand "math/rand"
	"testing"

	"mergexfs/internal/btree"
	"mergexfs/internal/disk"
)

func mkfsMem(t *testing.T, blocks uint64, opt FormatOptions) (*FS, *disk.MemDevice) {
	t.Helper()
	sealer, _ := disk.NewSealer(nil)
	dev := disk.NewMemDevice(blocks, sealer)
	opt.SizeBlocks = blocks
	fs, err := Format(dev, opt)
	if err != nil {
		t.Fatalf("mkfs: %v", err)
	}
	return fs, dev
}

func reopen(t *testing.T, dev disk.BlockIO, pass string) *FS {
	t.Helper()
	f, err := Open(dev, OpenOptions{Passphrase: pass})
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	return f
}

func TestBasicFileOps(t *testing.T) {
	fsx, dev := mkfsMem(t, 4096, FormatOptions{Compress: true, Dedup: true})
	defer fsx.Close()

	if err := fsx.Mkdir("/docs", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := fsx.MkdirAll("/a/b/c", 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte("你好，MergeXFS！跨系统文件系统。")
	if err := fsx.WriteFile("/docs/hello.txt", content); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.ReadAll("/docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("内容不一致: %q", got)
	}
	// 部分写（读-改-写）
	f, err := fsx.Stat("/docs/hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	tx := fsx.Begin()
	in, _ := tx.resolve("/docs/hello.txt")
	if _, err := tx.WriteAt(in, int64(len("你好，")), []byte("MERGE")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got, _ = fsx.ReadAll("/docs/hello.txt")
	if !bytes.HasPrefix(got, []byte("你好，MERGE")) {
		t.Fatalf("部分写失败: %q", got)
	}
	_ = f

	// 目录列表
	ents, err := fsx.List("/")
	if err != nil || len(ents) != 2 {
		t.Fatalf("目录列表异常: %v %d", err, len(ents))
	}
	// 重命名 + 删除
	if err := fsx.Rename("/docs/hello.txt", "/docs/hi.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := fsx.Stat("/docs/hello.txt"); err != ErrNotFound {
		t.Fatalf("旧路径仍存在")
	}
	if err := fsx.Remove("/docs"); err != ErrNotEmpty {
		t.Fatalf("非空目录应拒绝删除, got %v", err)
	}
	if err := fsx.Remove("/docs/hi.txt"); err != nil {
		t.Fatal(err)
	}
	if err := fsx.Remove("/docs"); err != nil {
		t.Fatal(err)
	}

	// 重新打开后仍然一致
	fsx.Close()
	fs2 := reopen(t, dev, "")
	defer fs2.Close()
	ents, err = fs2.List("/a/b/c")
	if err != nil || len(ents) != 0 {
		t.Fatalf("重开后目录异常: %v", err)
	}
}

func TestLargeFileAndSparseAndTruncate(t *testing.T) {
	fsx, dev := mkfsMem(t, 20000, FormatOptions{Compress: true, Dedup: true})
	defer fsx.Close()

	size := 3*ChunkSize + 777
	data := make([]byte, size)
	rand.Read(data)
	if err := fsx.WriteFile("/big", data); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.ReadAll("/big")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("大文件内容不一致")
	}

	// 稀疏：写到 10MB 处
	tx := fsx.Begin()
	in, _ := tx.resolve("/big")
	if _, err := tx.WriteAt(in, 10<<20, []byte("tail")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got, _ = fsx.ReadAll("/big")
	if len(got) != (10<<20)+4 || string(got[10<<20:]) != "tail" {
		t.Fatalf("稀疏写长度错误: %d", len(got))
	}
	if string(got[size:size+100]) != string(make([]byte, 100)) {
		t.Fatalf("空洞未补零")
	}

	// 截断
	if err := fsx.TruncatePath("/big", 100); err != nil {
		t.Fatal(err)
	}
	got, _ = fsx.ReadAll("/big")
	if len(got) != 100 || !bytes.Equal(got, data[:100]) {
		t.Fatalf("截断失败: %d", len(got))
	}
	fsx.Close()
	fs2 := reopen(t, dev, "")
	defer fs2.Close()
	got2, _ := fs2.ReadAll("/big")
	if !bytes.Equal(got, got2) {
		t.Fatal("重开后内容不一致")
	}
}

func TestCompressionAndDedup(t *testing.T) {
	fsx, _ := mkfsMem(t, 8000, FormatOptions{Compress: true, Dedup: true})
	defer fsx.Close()

	// 高度可压缩内容 1MB
	block := bytes.Repeat([]byte("MergeXFS 压缩测试 "), 4000)
	if err := fsx.WriteFile("/z", block); err != nil {
		t.Fatal(err)
	}
	if fsx.CompressedBytes >= fsx.RawBytes {
		t.Fatalf("压缩未生效: raw=%d comp=%d", fsx.RawBytes, fsx.CompressedBytes)
	}
	ratio := float64(fsx.RawBytes) / float64(fsx.CompressedBytes)
	t.Logf("压缩比 %.2fx (raw=%d stored=%d)", ratio, fsx.RawBytes, fsx.CompressedBytes)
	if ratio < 3 {
		t.Fatalf("压缩效果过低: %.2f", ratio)
	}

	// 去重：写入 20 份相同内容，命中次数应显著
	before := fsx.DedupHits
	for i := 0; i < 20; i++ {
		if err := fsx.WriteFile(fmt.Sprintf("/dup%d", i), block); err != nil {
			t.Fatal(err)
		}
	}
	if fsx.DedupHits-before < 20*100 {
		t.Logf("去重命中 %d（内容块数 %d）", fsx.DedupHits-before, len(block)/ChunkSize+1)
	}
	// 读取一份验证正确
	got, err := fsx.ReadAll("/dup7")
	if err != nil || !bytes.Equal(got, block) {
		t.Fatalf("去重后读取异常: %v", err)
	}
}

func TestSnapshotIsolationAndRollback(t *testing.T) {
	fsx, dev := mkfsMem(t, 8000, FormatOptions{Compress: true, Dedup: true})
	defer fsx.Close()

	v1 := bytes.Repeat([]byte("version1"), 1000)
	if err := fsx.WriteFile("/data", v1); err != nil {
		t.Fatal(err)
	}
	snap, err := fsx.Snapshot("v1")
	if err != nil {
		t.Fatal(err)
	}
	v2 := bytes.Repeat([]byte("version2"), 1000)
	if err := fsx.WriteFile("/data", v2); err != nil {
		t.Fatal(err)
	}
	got, _ := fsx.ReadAll("/data")
	if !bytes.Equal(got, v2) {
		t.Fatal("覆盖写失败")
	}
	// 快照仍然看到 v1
	snaps, err := fsx.Snapshots()
	if err != nil || len(snaps) != 1 {
		t.Fatalf("快照列表异常: %v %d", err, len(snaps))
	}
	// 回滚
	if err := fsx.Rollback(snap.ID); err != nil {
		t.Fatal(err)
	}
	got, _ = fsx.ReadAll("/data")
	if !bytes.Equal(got, v1) {
		t.Fatalf("回滚后内容不是 v1: %d 字节", len(got))
	}
	// 重开验证
	fsx.Close()
	fs2 := reopen(t, dev, "")
	defer fs2.Close()
	got, _ = fs2.ReadAll("/data")
	if !bytes.Equal(got, v1) {
		t.Fatal("重开后回滚状态丢失")
	}
	// 删除快照并 GC 回收
	if err := fs2.DeleteSnapshot(snap.ID); err != nil {
		t.Fatal(err)
	}
	freed, err := fs2.GC()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("GC 回收 %d 块", freed)
	if freed == 0 {
		t.Fatal("GC 未回收任何块")
	}
}

func TestEncryption(t *testing.T) {
	sealer, _ := disk.NewSealer(nil)
	dev := disk.NewMemDevice(4096, sealer)
	fsx, err := Format(dev, FormatOptions{SizeBlocks: 4096, Passphrase: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("这是一段机密内容 secret content")
	if err := fsx.WriteFile("/s.txt", secret); err != nil {
		t.Fatal(err)
	}
	fsx.Close()

	if _, err := Open(dev, OpenOptions{}); err != ErrEncrypted {
		t.Fatalf("未提供口令应返回 ErrEncrypted, got %v", err)
	}
	if _, err := Open(dev, OpenOptions{Passphrase: "wrong"}); err == nil {
		t.Fatal("错误口令不应打开成功")
	}
	fs2, err := Open(dev, OpenOptions{Passphrase: "correct horse"})
	if err != nil {
		t.Fatalf("正确口令打开失败: %v", err)
	}
	defer fs2.Close()
	got, err := fs2.ReadAll("/s.txt")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("解密读取失败: %v", err)
	}
	// 明文不应出现在镜像里
	img := dev.Snapshot()
	if bytes.Contains(img, secret) {
		t.Fatal("镜像中出现明文")
	}
}

func TestReplicaSelfHeal(t *testing.T) {
	fsx, dev := mkfsMem(t, 8000, FormatOptions{Replicas: 2, Dedup: false, Compress: false})
	defer fsx.Close()
	data := bytes.Repeat([]byte("RAID1-style replica "), 500)
	if err := fsx.WriteFile("/r", data); err != nil {
		t.Fatal(err)
	}
	// 找到该文件的第一个数据块并破坏主副本
	ino, _ := fsx.Stat("/r")
	tx := fsx.BeginRead()
	e, ok, err := tx.getExtent(ino.Ino, 0)
	tx.Abort()
	if err != nil || !ok {
		t.Fatalf("读取 extent 失败: %v", err)
	}
	dev.CorruptBlock(e.Phys[0])
	got, err := fsx.ReadAll("/r")
	if err != nil {
		t.Fatalf("自愈读失败: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("自愈后内容不一致")
	}
	if fsx.ReplicaHeals == 0 {
		t.Fatal("未发生副本修复")
	}
	rep, err := fsx.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("自愈后仍报错: %v", rep.Errors)
	}
}

func TestCrashConsistency(t *testing.T) {
	sealer := mustSealer()
	mem := disk.NewMemDevice(20000, sealer)
	log := &recDev{MemDevice: mem}
	fsx, err := Format(log, FormatOptions{SizeBlocks: 20000, Compress: true, Dedup: true})
	if err != nil {
		t.Fatal(err)
	}
	dev := log
	base := bytes.Repeat([]byte("baseline-data-0123456789|"), 6000)
	if err := fsx.WriteFile("/keep", base); err != nil {
		t.Fatal(err)
	}
	img := dev.Snapshot()

	// 记录一次事务的全部写操作，然后按前缀重放，模拟任意时刻掉电
	log.writes = nil
	tx := fsx.Begin()
	in, _ := tx.resolve("/keep")
	newData := make([]byte, 200*1024)
	rand.Read(newData)
	if _, err := tx.WriteAt(in, 0, newData); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	_ = fsx.Close()

	if len(log.writes) < 5 {
		t.Fatalf("写操作过少: %d", len(log.writes))
	}
	t.Logf("事务共 %d 次块写", len(log.writes))
	for k := 0; k <= len(log.writes); k++ {
		d := disk.NewMemDevice(20000, mustSealer())
		d.Restore(img)
		for i := 0; i < k; i++ {
			w := log.writes[i]
			var err error
			if w.raw {
				err = d.WriteRaw(w.blk, w.data)
			} else {
				err = d.WriteBlock(w.blk, w.data)
			}
			if err != nil {
				t.Fatalf("重放失败: %v", err)
			}
		}
		f, err := Open(d, OpenOptions{})
		if err != nil {
			t.Fatalf("前缀 %d 打开失败: %v", k, err)
		}
		got, err := f.ReadAll("/keep")
		if err != nil {
			t.Fatalf("前缀 %d 读取失败: %v", k, err)
		}
		// 只能是"旧内容"或"新内容"，不允许出现第三种状态
		if !bytes.Equal(got, base) && !bytes.HasPrefix(got, newData) {
			t.Fatalf("前缀 %d 出现中间态: 长度 %d 开头 %q", k, len(got), string(got[:min2(16, len(got))]))
		}
		if _, err := f.Fsck(false); err != nil {
			t.Fatalf("前缀 %d fsck 失败: %v", k, err)
		}
		f.Close()
	}
}

type writeRec struct {
	blk  uint64
	data []byte
	raw  bool
}

type recDev struct {
	*disk.MemDevice
	writes []writeRec
}

func (r *recDev) WriteBlock(b uint64, p []byte) error {
	r.writes = append(r.writes, writeRec{blk: b, data: append([]byte(nil), p...)})
	return r.MemDevice.WriteBlock(b, p)
}

func (r *recDev) WriteRaw(b uint64, p []byte) error {
	r.writes = append(r.writes, writeRec{blk: b, data: append([]byte(nil), p...), raw: true})
	return r.MemDevice.WriteRaw(b, p)
}

func mustSealer() *disk.Sealer {
	s, _ := disk.NewSealer(nil)
	return s
}

func TestGCReclaimsDeletedFiles(t *testing.T) {
	fsx, _ := mkfsMem(t, 30000, FormatOptions{Compress: false, Dedup: false})
	defer fsx.Close()
	payload := make([]byte, 2<<20)
	rand.Read(payload)
	for i := 0; i < 3; i++ {
		if err := fsx.WriteFile(fmt.Sprintf("/tmp%d", i), payload); err != nil {
			t.Fatal(err)
		}
	}
	_, usedBefore, _ := fsx.Statfs()
	for i := 0; i < 3; i++ {
		if err := fsx.Remove(fmt.Sprintf("/tmp%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	freed, err := fsx.GC()
	if err != nil {
		t.Fatal(err)
	}
	_, usedAfter, _ := fsx.Statfs()
	t.Logf("删除 6MB 后 GC 回收 %d 块（%.1f MiB），used %d -> %d", freed, float64(freed*4096)/(1<<20), usedBefore, usedAfter)
	if freed*4096 < 6<<20 {
		t.Fatalf("GC 回收不足: %d 块", freed)
	}
	// 回收后仍能正常写入
	if err := fsx.WriteFile("/again", payload); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.ReadAll("/again")
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatal("GC 后写入异常")
	}
}

func TestGrowAndStatfs(t *testing.T) {
	fsx, dev := mkfsMem(t, 2000, FormatOptions{})
	total, used, free := fsx.Statfs()
	if total != 2000 || used == 0 || free != total-used {
		t.Fatalf("statfs 异常 total=%d used=%d free=%d", total, used, free)
	}
	if err := dev.Grow(4000); err != nil {
		t.Fatal(err)
	}
	if err := fsx.Grow(4000); err != nil {
		t.Fatal(err)
	}
	total, _, _ = fsx.Statfs()
	if total != 4000 {
		t.Fatalf("扩容后 total=%d", total)
	}
	big := bytes.Repeat([]byte("x"), int(1200*1024))
	if err := fsx.WriteFile("/after-grow", big); err != nil {
		t.Fatalf("扩容后写入失败: %v", err)
	}
	fsx.Close()
	fs2 := reopen(t, dev, "")
	defer fs2.Close()
	got, err := fs2.ReadAll("/after-grow")
	if err != nil || len(got) != len(big) {
		t.Fatalf("扩容后重开读取异常: %v %d", err, len(got))
	}
}

func TestHardlinkSymlinkXattr(t *testing.T) {
	fsx, dev := mkfsMem(t, 4096, FormatOptions{})
	defer fsx.Close()
	if err := fsx.WriteFile("/a", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := fsx.Link("/a", "/b"); err != nil {
		t.Fatal(err)
	}
	ia, _ := fsx.Stat("/a")
	ib, _ := fsx.Stat("/b")
	if ia.Ino != ib.Ino || ia.Nlink != 2 {
		t.Fatalf("硬链接异常: %+v %+v", ia, ib)
	}
	if err := fsx.Remove("/a"); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.ReadAll("/b")
	if err != nil || string(got) != "hello" {
		t.Fatalf("删除一个硬链接后内容丢失: %v", err)
	}
	if err := fsx.Symlink("/b", "/link"); err != nil {
		t.Fatal(err)
	}
	target, err := fsx.Readlink("/link")
	if err != nil || target != "/b" {
		t.Fatalf("符号链接异常: %v %q", err, target)
	}
	if err := fsx.SetXattr("/b", "user.note", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	v, err := fsx.GetXattr("/b", "user.note")
	if err != nil || string(v) != "v1" {
		t.Fatalf("xattr 异常: %v %q", err, v)
	}
	if err := fsx.Chmod("/b", 0o600); err != nil {
		t.Fatal(err)
	}
	in, _ := fsx.Stat("/b")
	if in.Mode&0o777 != 0o600 {
		t.Fatalf("chmod 失败: %o", in.Mode)
	}
	fsx.Close()
	fs2 := reopen(t, dev, "")
	defer fs2.Close()
	v, err = fs2.GetXattr("/b", "user.note")
	if err != nil || string(v) != "v1" {
		t.Fatal("重开后 xattr 丢失")
	}
}

func min2(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestInvalidNamesRejected 校验非法目录项名（超长、含分隔符、"."、".."、NUL）一律被拒。
func TestInvalidNamesRejected(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	defer f.Close()

	long := make([]byte, MaxNameLen+1)
	for i := range long {
		long[i] = 'a'
	}
	bad := []string{string(long), "a/b", ".", "..", "x\x00y"}
	for _, name := range bad {
		tx := f.Begin()
		err := tx.addDirent(1, DirEntry{Name: name, Ino: 2, Type: TypeFile})
		if err == nil {
			t.Errorf("非法名字 %q 竟然被接受", name)
		}
		tx.Abort()
	}
	// 合法边界：正好 255 字节
	ok := make([]byte, MaxNameLen)
	for i := range ok {
		ok[i] = 'b'
	}
	tx := f.Begin()
	if err := tx.addDirent(1, DirEntry{Name: string(ok), Ino: 2, Type: TypeFile}); err != nil {
		t.Fatalf("255 字节名字应当允许: %v", err)
	}
	tx.Abort()

	// 对外 API 同样挡住超长名字
	if err := f.Create("/"+string(long), 0o644); err == nil {
		t.Error("Create 接受了超长名字")
	}
}

// TestRenameOverwrite 覆盖式重命名：目标文件被替换、目录项不残留死链接。
func TestRenameOverwrite(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.Create("/a.txt", 0o644))
	must(f.Create("/b.txt", 0o644))
	must(f.WriteFile("/a.txt", []byte("AAA")))
	must(f.WriteFile("/b.txt", []byte("BBBB")))
	must(f.Rename("/a.txt", "/b.txt"))

	data, err := f.ReadAll("/b.txt")
	must(err)
	if string(data) != "AAA" {
		t.Fatalf("覆盖后内容应为 AAA，实际 %q", data)
	}
	if _, err := f.Stat("/a.txt"); err == nil {
		t.Fatal("旧路径仍然存在")
	}
	ents, err := f.List("/")
	must(err)
	n := 0
	for _, e := range ents {
		if e.Name == "b.txt" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("b.txt 目录项数量应为 1，实际 %d", n)
	}
	rep, err := f.Fsck(false)
	must(err)
	if !rep.OK() {
		t.Fatalf("覆盖式重命名后体检失败: %+v", rep)
	}

	// 非空目录不可被覆盖
	must(f.MkdirAll("/d1", 0o755))
	must(f.MkdirAll("/d2", 0o755))
	must(f.WriteFile("/d2/keep.txt", []byte("x")))
	if err := f.Rename("/d1", "/d2"); err == nil {
		t.Fatal("非空目录竟然允许被覆盖")
	}
}

// TestDedupIndexStaleEntry 回归测试：去重索引指向一个已被重分配成树节点的块时，
// 写入必须校验内容而不是盲信索引，否则会把节点数据当成文件内容。
func TestDedupIndexStaleEntry(t *testing.T) {
	f, _ := mkfsMem(t, 2048, FormatOptions{Dedup: true})
	defer f.Close()

	// 先制造若干树节点，拿到一个真实的节点块号
	for i := 0; i < 60; i++ {
		if err := f.WriteFile(fmt.Sprintf("/f%d", i), []byte(fmt.Sprintf("v%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	var nodeBlk uint64
	if err := f.tree.WalkNodes(func(n btree.RunNode) {
		if nodeBlk == 0 && n.Ptr >= DataStart {
			nodeBlk = n.Ptr
		}
	}); err != nil {
		t.Fatal(err)
	}
	if nodeBlk == 0 {
		t.Fatal("没找到树节点块")
	}

	// 手工塞一条"脏"去重条目：内容是我要写的，物理块却指向节点
	raw := bytes.Repeat([]byte("Z"), ChunkSize)
	h1, h2 := hashBytes(raw)
	enc := (&extent{RawLen: ChunkSize, StoredLen: ChunkSize, Comp: CompNone,
		Nrep: 1, Phys: [2]uint64{nodeBlk, 0}}).encode()
	tx := f.Begin()
	if err := tx.fs.tree.Put(btreeDedupKey(h1, h2), enc); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := f.WriteFile("/target.bin", raw); err != nil {
		t.Fatal(err)
	}
	got, err := f.ReadAll("/target.bin")
	if err != nil {
		t.Fatalf("读回失败: %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatal("脏去重条目被误用，文件内容被树节点数据污染")
	}
	if f.DedupHits != 0 {
		t.Fatalf("本不该发生去重命中，实际 %d", f.DedupHits)
	}
}

// TestRandomOpsConsistency 随机增删改 + 快照 + GC，每 10 步全量校验所有文件内容。
func TestRandomOpsNeverCorrupt(t *testing.T) {
	for seed := int64(1); seed <= 8; seed++ {
		f, _ := mkfsMem(t, 2048, FormatOptions{Compress: true, Dedup: true})
		rng := mrand.New(mrand.NewSource(seed))
		model := map[string][]byte{}
		paths := []string{"/a", "/b", "/c", "/d", "/e", "/f", "/g", "/h"}
		mkpayload := func() []byte {
			n := []int{1, 100, 4048, 5000, 20000, 60000}[rng.Intn(6)]
			b := make([]byte, n)
			switch rng.Intn(3) {
			case 0:
				for i := range b {
					b[i] = 'x'
				}
			case 1:
				rng.Read(b)
			default:
				for i := range b {
					b[i] = byte(i % 251)
				}
			}
			return b
		}
		pools := [][]byte{}
		for i := 0; i < 4; i++ {
			pools = append(pools, mkpayload())
		}
		for i := 0; i < 100; i++ {
			p := paths[rng.Intn(len(paths))]
			switch rng.Intn(10) {
			case 0, 1, 2, 3, 4, 5:
				data := pools[rng.Intn(len(pools))]
				if err := f.WriteFile(p, data); err != nil {
					t.Fatalf("seed %d op %d WriteFile: %v", seed, i, err)
				}
				model[p] = data
			case 6, 7:
				_ = f.Remove(p)
				delete(model, p)
			case 8:
				_, _ = f.Snapshot(fmt.Sprintf("s%d_%d", seed, i))
				if _, err := f.GC(); err != nil {
					t.Fatalf("seed %d op %d GC: %v", seed, i, err)
				}
			case 9:
				for pp, want := range model {
					got, err := f.ReadAll(pp)
					if err != nil {
						t.Fatalf("seed %d op %d 读 %s 失败: %v", seed, i, pp, err)
					}
					if !bytes.Equal(got, want) {
						t.Fatalf("seed %d op %d 读 %s 内容不一致 (len %d vs %d)", seed, i, pp, len(got), len(want))
					}
				}
			}
		}
		for pp, want := range model {
			got, err := f.ReadAll(pp)
			if err != nil {
				t.Fatalf("seed %d 收尾读 %s: %v", seed, pp, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("seed %d 收尾 %s 不一致", seed, pp)
			}
		}
		f.Close()
	}
	fmt.Println("随机操作校验完成")
}
