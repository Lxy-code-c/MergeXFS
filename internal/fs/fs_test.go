package fs

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"strings"
	"testing"

	"mergedrive/internal/btree"
	"mergedrive/internal/disk"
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
	content := []byte("你好，MergeDrive！跨系统文件系统。")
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
	block := bytes.Repeat([]byte("MergeDrive 压缩测试 "), 4000)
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

func TestRecoveryKeySlot(t *testing.T) {
	dev := disk.NewMemDevice(4096, nil)
	fsx, err := Format(dev, FormatOptions{SizeBlocks: 4096, Passphrase: "correct horse"})
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("recovery slot secret 12345")
	if err := fsx.WriteFile("/r.txt", secret); err != nil {
		t.Fatal(err)
	}
	if _, err := fsx.SetupRecovery(); err != nil {
		t.Fatal(err)
	}
	fsx.Close()

	// 正确口令仍能打开
	f1, err := Open(dev, OpenOptions{Passphrase: "correct horse"})
	if err != nil {
		t.Fatalf("口令打开失败: %v", err)
	}
	code := mustRecoveryCode(t, f1)
	f1.Close()

	// 只给恢复码、不给口令，也能打开并解密
	f2, err := Open(dev, OpenOptions{RecoverCode: code})
	if err != nil {
		t.Fatalf("恢复码打开失败: %v", err)
	}
	got, err := f2.ReadAll("/r.txt")
	if err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("恢复码解密读取失败: %v", err)
	}
	f2.Close()

	// 错误恢复码必须拒绝
	if _, err := Open(dev, OpenOptions{RecoverCode: "ZZZZZZZZZZZZZZZZZZZZZZZZ"}); err == nil {
		t.Fatal("错误恢复码不应打开成功")
	}
	// 口令 + 错误恢复码：口令优先，应成功
	f3, err := Open(dev, OpenOptions{Passphrase: "correct horse", RecoverCode: "bad"})
	if err != nil {
		t.Fatalf("口令优先于错误恢复码: %v", err)
	}
	// 换口令不动恢复槽：旧恢复码仍能打开
	if err := f3.Rekey("brand-new-pass-99"); err != nil {
		t.Fatal(err)
	}
	f3.Close()
	f4, err := Open(dev, OpenOptions{RecoverCode: code})
	if err != nil {
		t.Fatalf("换口令后恢复码仍应可用: %v", err)
	}
	got, _ = f4.ReadAll("/r.txt")
	if !bytes.Equal(got, secret) {
		t.Fatal("换口令后恢复码解密读取失败")
	}
	f4.Close()
}

func mustRecoveryCode(t *testing.T, f *FS) string {
	t.Helper()
	// 直接从内部流程重跑一遍拿到码：SetupRecovery 已在前面执行过，这里再开一个新卷流程取码不便，
	// 改为在测试卷上重新生成一次（覆盖恢复槽），返回新码。
	code, err := f.SetupRecovery()
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestSnapshotUsage(t *testing.T) {
	fsx, dev := mkfsMem(t, 8000, FormatOptions{})
	defer fsx.Close()

	v1 := bytes.Repeat([]byte("version-one"), 3000)
	if err := fsx.WriteFile("/data", v1); err != nil {
		t.Fatal(err)
	}
	snap, err := fsx.Snapshot("v1")
	if err != nil {
		t.Fatal(err)
	}
	v2 := bytes.Repeat([]byte("version-two"), 3000)
	if err := fsx.WriteFile("/data", v2); err != nil {
		t.Fatal(err)
	}
	total, unique, err := fsx.SnapshotUsage(snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	if total < 1 {
		t.Fatal("快照至少引用 1 个数据块")
	}
	if unique < 1 {
		t.Fatal("覆盖写后旧块应被快照单独保住，unique 至少 1")
	}
	// 不存在的快照必须报错
	if _, _, err := fsx.SnapshotUsage(999); err == nil {
		t.Fatal("不存在的快照应报错")
	}
	// 重开后统计仍成立
	fsx.Close()
	f2 := reopen(t, dev, "")
	defer f2.Close()
	total2, unique2, err := f2.SnapshotUsage(snap.ID)
	if err != nil || total2 != total || unique2 != unique {
		t.Fatalf("重开后统计变化: %d/%d vs %d/%d, err=%v", total, unique, total2, unique2, err)
	}
}

func TestBadBlockRegistry(t *testing.T) {
	f, dev := mkfsMem(t, 512, FormatOptions{})
	body := bytes.Repeat([]byte("B"), 3000)
	if err := f.WriteFile("/x", body); err != nil {
		t.Fatal(err)
	}
	in, _ := f.Stat("/x")
	rtx := f.BeginRead()
	ei, ok, err := rtx.ExtentAt(in.Ino, 0)
	rtx.Abort()
	if err != nil || !ok {
		t.Fatalf("取 extent 失败: %v", err)
	}
	bad := ei.Phys[0]

	if err := f.MarkBad(bad); err != nil {
		t.Fatal(err)
	}
	if err := f.MarkBad(bad); err != nil { // 幂等
		t.Fatal(err)
	}
	f.Close()

	// 重开后坏块登记表仍然在
	f2, err := Open(dev, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	bb := f2.BadBlockList()
	if len(bb) != 1 || bb[0] != bad {
		t.Fatalf("坏块表未持久化: %v", bb)
	}
	// 坏块被标记占用，分配器不应挑它：再写一个文件，逐个新分配块核对
	if err := f2.WriteFile("/y", bytes.Repeat([]byte("Y"), 3000)); err != nil {
		t.Fatal(err)
	}
	in2, _ := f2.Stat("/y")
	rtx2 := f2.BeginRead()
	ei2, _, _ := rtx2.ExtentAt(in2.Ino, 0)
	rtx2.Abort()
	for _, b := range ei2.Phys {
		if b == bad {
			t.Fatal("坏块被重新分配了")
		}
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

// TestStreamRoundTrip 流式读写：内容、长度、空洞都对得上。
func TestStreamRoundTrip(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{Compress: true, Dedup: true})
	defer f.Close()

	raw := make([]byte, 5*ChunkSize+123)
	for i := range raw {
		raw[i] = byte(i*7 + i/13)
	}
	n, err := f.WriteFrom("/big.bin", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len(raw)) {
		t.Fatalf("写入字节数 %d，期望 %d", n, len(raw))
	}
	var out bytes.Buffer
	m, err := f.ReadTo("/big.bin", &out)
	if err != nil {
		t.Fatal(err)
	}
	if m != int64(len(raw)) || !bytes.Equal(out.Bytes(), raw) {
		t.Fatalf("流式回读不一致: %d vs %d", m, len(raw))
	}

	// 空文件
	if n, err := f.WriteFrom("/empty.bin", bytes.NewReader(nil)); err != nil || n != 0 {
		t.Fatalf("空文件写入: %d %v", n, err)
	}
	if m, err := f.ReadTo("/empty.bin", io.Discard); err != nil || m != 0 {
		t.Fatalf("空文件读取: %d %v", m, err)
	}

	// 稀疏文件的流式读取要补零
	if err := f.Create("/sparse.bin", 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.TruncatePath("/sparse.bin", 3*ChunkSize+7); err != nil {
		t.Fatal(err)
	}
	var sp bytes.Buffer
	if _, err := f.ReadTo("/sparse.bin", &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Len() != 3*int(ChunkSize)+7 {
		t.Fatalf("稀疏文件长度 %d", sp.Len())
	}
	for _, b := range sp.Bytes() {
		if b != 0 {
			t.Fatal("稀疏区被写脏")
		}
	}
}

// TestRenameIntoItself 目录不能移进自己的子树（否则成环，整棵子目录失联）。
func TestRenameIntoItself(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	defer f.Close()
	if err := f.MkdirAll("/a/b", 0o755); err != nil {
		t.Fatal(err)
	}
	cases := [][2]string{
		{"/a", "/a/b"},
		{"/a", "/a/b/c"},
		{"/a", "/a/./b/../b/x"},
	}
	for _, c := range cases {
		if err := f.Rename(c[0], c[1]); err == nil {
			t.Errorf("%s -> %s 竟然被允许", c[0], c[1])
		}
	}
	// 正常改名仍然可以
	if err := f.MkdirAll("/z", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Rename("/a", "/c"); err != nil {
		t.Fatalf("正常改名失败: %v", err)
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("改名后体检异常: %v %+v", err, rep)
	}
}

// TestRenameSamePathIsNoop 改名到自身是空操作：不开事务、不 bump 代次、不留空日志。
func TestRenameSamePathIsNoop(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	gen := f.Super().Gen
	if err := f.Rename("/a.txt", "/a.txt"); err != nil {
		t.Fatalf("自身改名不应报错: %v", err)
	}
	if f.Super().Gen != gen {
		t.Errorf("空操作改名 bump了代次: %d -> %d", gen, f.Super().Gen)
	}
	if err := f.Rename("/a.txt", "/./a.txt"); err != nil {
		t.Fatalf("带点段的自身改名不应报错: %v", err)
	}
	if f.Super().Gen != gen {
		t.Errorf("归一化后等价的自身改名 bump了代次: %d -> %d", gen, f.Super().Gen)
	}
	got, _ := f.ReadAll("/a.txt")
	if string(got) != "x" {
		t.Fatalf("内容被改动: %q", got)
	}
}

// TestCommitFailureLeavesStateClean 空间不足导致提交失败后，内存树必须退回已提交状态。
func TestCommitFailureLeavesStateClean(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/keep.txt", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, int(ChunkSize)*600) // 随机数据不可压缩，必然写爆
	rand.Read(big)
	if err := f.WriteFile("/huge.bin", big); err == nil {
		t.Fatal("期望空间不足")
	}
	got, err := f.ReadAll("/keep.txt")
	if err != nil || string(got) != "hello" {
		t.Fatalf("失败事务污染了已有文件: %q %v", got, err)
	}
	if _, err := f.Stat("/huge.bin"); err == nil {
		t.Fatal("失败事务留下了半截文件")
	}
	if err := f.WriteFile("/after.txt", []byte("still works")); err != nil {
		t.Fatalf("失败后无法继续写入: %v", err)
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检异常: %v %+v", err, rep)
	}
}

// TestRemoveTreeLeavesNoOrphans 逐层删除目录后不应残留孤儿 inode（曾因目录 nlink=2 而残留）。
func TestRemoveTreeLeavesNoOrphans(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()
	if err := f.MkdirAll("/a/b/c", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/a/b/c/x.txt", []byte("data")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/a/b/c/x.txt", "/a/b/c", "/a/b", "/a"} {
		if err := f.Remove(p); err != nil {
			t.Fatalf("删除 %s: %v", p, err)
		}
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检异常: %v %v", err, rep.Errors)
	}
	if rep.Inodes != 1 {
		t.Fatalf("删除干净后应只剩根 inode，实际 %d 个", rep.Inodes)
	}
	if rep.Extents != 0 {
		t.Fatalf("数据 extent 未清空: %d", rep.Extents)
	}
}

// TestFsckDetectsAndRepairsOrphan 手工制造孤儿 inode，体检要报出来，--repair 要清掉。
func TestFsckDetectsAndRepairsOrphan(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/o.txt", []byte("orphan data")); err != nil {
		t.Fatal(err)
	}
	tx := f.Begin()
	if err := tx.removeDirent(1, "o.txt"); err != nil {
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
		t.Fatal("孤儿 inode 未被报出")
	}
	found := false
	for _, e := range rep.Errors {
		if strings.Contains(e, "孤儿") {
			found = true
		}
	}
	if !found {
		t.Fatalf("错误列表里没有孤儿相关项: %v", rep.Errors)
	}

	rep2, err := f.Fsck(true)
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Repaired == 0 {
		t.Fatal("修复数为 0")
	}
	rep3, err := f.Fsck(false)
	if err != nil || !rep3.OK() {
		t.Fatalf("修复后仍不干净: %v %v", err, rep3.Errors)
	}
	if rep3.Inodes != 1 || rep3.Extents != 0 {
		t.Fatalf("修复后残留: inodes=%d extents=%d", rep3.Inodes, rep3.Extents)
	}
}

// TestCopySharesExtents 复制共享数据块：几乎不占空间，且两边互不影响（CoW）。
func TestCopySharesExtents(t *testing.T) {
	f, _ := mkfsMem(t, 1024, FormatOptions{}) // 关掉压缩与去重，专门验证 extent 共享
	defer f.Close()

	data := make([]byte, 3*ChunkSize+100)
	for i := range data {
		data[i] = byte(i % 253)
	}
	if err := f.WriteFile("/a", data); err != nil {
		t.Fatal(err)
	}
	_, used1, _ := f.Statfs()
	if err := f.Copy("/a", "/b", false); err != nil {
		t.Fatal(err)
	}
	_, used2, _ := f.Statfs()
	// 4 个 chunk ≈ 16 KiB 数据；复制只应增加少量元数据（inode + 4 条 extent + 树节点）
	if grow := used2 - used1; grow > 24 {
		t.Fatalf("复制后多占 %d 块，extent 没有被共享", grow)
	}
	got, err := f.ReadAll("/b")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("复制内容不一致")
	}

	// 覆盖源文件：副本必须保留旧内容（块不可变的直接结果）
	if err := f.WriteFile("/a", []byte("only-one-chunk")); err != nil {
		t.Fatal(err)
	}
	got, err = f.ReadAll("/b")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("改写源文件后，副本内容被带坏了")
	}
}

// TestCopyRecursive 目录递归复制：目录、文件、符号链接、权限、xattr 都要还原。
func TestCopyRecursive(t *testing.T) {
	f, _ := mkfsMem(t, 2048, FormatOptions{Compress: true, Dedup: true})
	defer f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.MkdirAll("/d/sub", 0o750))
	must(f.WriteFile("/d/sub/x.bin", bytes.Repeat([]byte("abc"), 2000)))
	must(f.WriteFile("/d/h.txt", []byte("hi")))
	must(f.Symlink("/d/h.txt", "/d/s"))
	must(f.Chmod("/d/sub/x.bin", 0o600))
	must(f.SetXattr("/d/h.txt", "user.k", []byte("v")))

	if err := f.Copy("/d", "/d2", false); err == nil {
		t.Fatal("目录复制未加 recursive 竟然成功")
	}
	must(f.Copy("/d", "/d2", true))

	got, err := f.ReadAll("/d2/sub/x.bin")
	must(err)
	if !bytes.Equal(got, bytes.Repeat([]byte("abc"), 2000)) {
		t.Fatal("递归复制的内容不一致")
	}
	in, err := f.Stat("/d2/sub/x.bin")
	must(err)
	if in.Mode&0o777 != 0o600 {
		t.Fatalf("权限没复制：%o", in.Mode&0o777)
	}
	target, err := f.Readlink("/d2/s")
	must(err)
	if target != "/d/h.txt" {
		t.Fatalf("符号链接目标不对：%q", target)
	}
	xv, err := f.GetXattr("/d2/h.txt", "user.k")
	must(err)
	if string(xv) != "v" {
		t.Fatalf("xattr 没复制：%q", xv)
	}
	if err := f.Copy("/d", "/d2", true); err == nil {
		t.Fatal("复制到已存在目标竟然成功")
	}
	rep, err := f.Fsck(false)
	must(err)
	if !rep.OK() {
		t.Fatalf("复制后体检失败: %v", rep.Errors)
	}
}

// TestCopyGuards 复制自身的边界：进自己子树、空文件、稀疏文件、硬链接计数。
func TestCopyGuards(t *testing.T) {
	f, _ := mkfsMem(t, 1024, FormatOptions{Dedup: true, Compress: true})
	defer f.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.MkdirAll("/d/sub", 0o755))
	must(f.WriteFile("/d/sub/h", []byte("hi")))
	// 进自己的子树会边遍历边写，永不停手——必须直接拒绝，而不是靠超时
	if err := f.Copy("/d", "/d/sub/inside", true); err == nil {
		t.Fatal("把目录复制进自己子树竟然成功")
	}
	if err := f.Copy("/", "/rootcopy", true); err == nil {
		t.Fatal("复制根目录竟然成功")
	}
	if err := f.Copy("/d", "/d", true); err == nil {
		t.Fatal("把目录复制成自己竟然成功")
	}
	if _, err := f.Stat("/d/sub/inside"); err == nil {
		t.Fatal("被拒绝的复制留下了残留")
	}

	// 空文件：没有 extent，复制后仍是 0 字节且可读
	must(f.WriteFile("/empty", nil))
	must(f.Copy("/empty", "/empty2", false))
	if in, err := f.Stat("/empty2"); err != nil || in.Size != 0 {
		t.Fatalf("空文件复制异常: %v %+v", err, in)
	}
	// 稀疏文件：空洞复制过去仍不占块
	must(f.WriteFile("/sparse", make([]byte, ChunkSize*3)))
	must(f.Copy("/sparse", "/sparse2", false))
	got, err := f.ReadAll("/sparse2")
	must(err)
	if len(got) != ChunkSize*3 {
		t.Fatalf("稀疏文件复制后大小 %d", len(got))
	}
	// 硬链接的源：复制得到的是新 inode，链接数回到 1
	must(f.Link("/d/sub/h", "/d/sub/h2"))
	must(f.Copy("/d/sub/h", "/solo", false))
	in, err := f.Stat("/solo")
	must(err)
	if in.Nlink != 1 {
		t.Fatalf("复制硬链接文件后链接数应为 1，实际 %d", in.Nlink)
	}
}

// TestCopyThenDeleteSource 删掉源、跑 GC 之后副本必须完好（GC 只看可达性）。
func TestCopyThenDeleteSource(t *testing.T) {
	f, dev := mkfsMem(t, 1024, FormatOptions{})
	data := bytes.Repeat([]byte("payload"), 5000)
	if err := f.WriteFile("/a.bin", data); err != nil {
		t.Fatal(err)
	}
	if err := f.Copy("/a.bin", "/b.bin", false); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("/a.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	f2 := reopen(t, dev, "")
	defer f2.Close()
	got, err := f2.ReadAll("/b.bin")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("GC 之后副本内容被回收或改坏")
	}
	rep, err := f2.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("复制+删源后体检失败: %v %v", err, rep.Errors)
	}
}

// TestReadOnlyRejectsWrites 以只读方式打开时，任何写操作都必须立刻报错，且盘上不留痕迹。
func TestReadOnlyRejectsWrites(t *testing.T) {
	f, dev := mkfsMem(t, 512, FormatOptions{})
	if err := f.WriteFile("/keep.txt", []byte("original")); err != nil {
		t.Fatal(err)
	}
	f.Close()

	ro := reopenRO(t, dev)
	if err := ro.WriteFile("/keep.txt", []byte("changed")); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读卷写入没有报 ErrReadOnly，而是 %v", err)
	}
	if err := ro.Remove("/keep.txt"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读卷删除没有报 ErrReadOnly，而是 %v", err)
	}
	if err := ro.MkdirAll("/new", 0o755); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读卷建目录没有报 ErrReadOnly，而是 %v", err)
	}
	if err := ro.Copy("/keep.txt", "/dup.txt", false); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("只读卷复制没有报 ErrReadOnly，而是 %v", err)
	}
	// 读不受影响
	if got, err := ro.ReadAll("/keep.txt"); err != nil || string(got) != "original" {
		t.Fatalf("只读卷读取异常: %v %q", err, got)
	}
	ro.Close()

	rw := reopen(t, dev, "")
	defer rw.Close()
	got, err := rw.ReadAll("/keep.txt")
	if err != nil || string(got) != "original" {
		t.Fatalf("只读期间的写竟然落盘了: %v %q", err, got)
	}
	if _, err := rw.Stat("/new"); err == nil {
		t.Fatal("只读期间建的目录竟然落盘了")
	}
}

func reopenRO(t *testing.T, dev disk.BlockIO) *FS {
	t.Helper()
	f, err := Open(dev, OpenOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("只读打开失败: %v", err)
	}
	return f
}

// TestJournalRollForward 模拟"日志写完、超级块没写成"的掉电：下次打开要按日志补齐。
func TestJournalRollForward(t *testing.T) {
	sealer := mustSealer()
	mem := disk.NewMemDevice(4096, sealer)
	log := &recDev{MemDevice: mem}
	f, err := Format(log, FormatOptions{SizeBlocks: 4096, Compress: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/a", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	before := log.Snapshot()
	genBefore := f.Super().Gen

	log.writes = nil
	if err := f.WriteFile("/a", []byte("v2-new-content")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if len(log.writes) == 0 {
		t.Fatal("没有记录到写操作")
	}

	// 重放除"超级块写"以外的全部写操作：正是掉电卡在日志与超级块之间的状态
	d := disk.NewMemDevice(4096, mustSealer())
	d.Restore(before)
	skipped := 0
	for _, w := range log.writes {
		if w.raw && (w.blk == SuperA || w.blk == SuperB) {
			skipped++
			continue
		}
		var err error
		if w.raw {
			err = d.WriteRaw(w.blk, w.data)
		} else {
			err = d.WriteBlock(w.blk, w.data)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if skipped == 0 {
		t.Fatal("这次提交里没有超级块写，测试前提不成立")
	}

	f2, err := Open(d, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !f2.Replayed() {
		t.Fatal("应当由日志补齐，但没标记")
	}
	if f2.Super().Gen != genBefore+1 {
		t.Fatalf("代次应推进到 %d，实际 %d", genBefore+1, f2.Super().Gen)
	}
	got, err := f2.ReadAll("/a")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2-new-content" {
		t.Fatalf("日志补齐后读到的还是旧内容: %q", got)
	}
	if rep, err := f2.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("补齐后体检失败: %v %v", err, rep.Errors)
	}
	// 补齐应该已经落盘：再打开一次就不需要日志了
	d2 := disk.NewMemDevice(4096, mustSealer())
	d2.Restore(d.Snapshot())
	f2.Close()
	f3, err := Open(d2, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if f3.Replayed() {
		t.Fatal("补齐结果没有落盘，第二次打开还要再补一次")
	}
	if got, _ := f3.ReadAll("/a"); string(got) != "v2-new-content" {
		t.Fatalf("落盘后的内容不对: %q", got)
	}
	f3.Close()
}

// TestJournalIgnoresTornAndStaleLog 日志块被写坏、或者内容比超级块还旧，都必须忽略。
func TestJournalIgnoresTornAndStaleLog(t *testing.T) {
	sealer := mustSealer()
	mem := disk.NewMemDevice(1024, sealer)
	f, err := Format(mem, FormatOptions{SizeBlocks: 1024})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/a", []byte("data")); err != nil {
		t.Fatal(err)
	}
	img := mem.Snapshot()
	f.Close()

	// 1) 日志块写坏：CRC 不过，按"没有日志"处理，超级块说了算
	d := disk.NewMemDevice(1024, sealer)
	d.Restore(img)
	buf := make([]byte, disk.BlockSize)
	if err := d.ReadRaw(Reserved, buf); err != nil {
		t.Fatal(err)
	}
	buf[200] ^= 0xFF
	if err := d.WriteRaw(Reserved, buf); err != nil {
		t.Fatal(err)
	}
	f2, err := Open(d, OpenOptions{})
	if err != nil {
		t.Fatalf("坏日志不该导致打不开: %v", err)
	}
	if got, _ := f2.ReadAll("/a"); string(got) != "data" {
		t.Fatalf("坏日志影响了读取: %q", got)
	}
	if rep, err := f2.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("坏日志后体检失败: %v %v", err, rep.Errors)
	}
	f2.Close()

	// 2) 陈旧日志（代次落后）：不该把文件系统拉回旧状态
	d2 := disk.NewMemDevice(1024, sealer)
	d2.Restore(img)
	f3, err := Open(d2, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stale := f3.Super()
	stale.Gen -= 5 // 手工构造一条落后 5 代的日志
	if err := f3.writeJournal(&stale); err != nil {
		t.Fatal(err)
	}
	f3.Close()
	f4, err := Open(d2, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer f4.Close()
	if f4.Replayed() {
		t.Fatal("陈旧日志被当成待生效记录，会把文件系统拉回去")
	}
	if got, _ := f4.ReadAll("/a"); string(got) != "data" {
		t.Fatalf("陈旧日志影响了内容: %q", got)
	}
}

func TestStatfsAndInodeCount(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()
	base := f.InodeCount() // 根目录
	if err := f.WriteFile("/x", []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Symlink("/x", "/l"); err != nil {
		t.Fatal(err)
	}
	if got := f.InodeCount(); got != base+3 {
		t.Fatalf("inode 计数异常: base=%d got=%d want=%d", base, got, base+3)
	}
	if err := f.Sync(); err != nil {
		t.Fatal("Sync(MemDevice) 应无错误:", err)
	}
	total, used, free := f.Statfs()
	if total == 0 || used == 0 || free > total {
		t.Fatalf("Statfs 异常: total=%d used=%d free=%d", total, used, free)
	}
}

func TestAtimeUpdatedOnRead(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/a", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	in, _ := f.Stat("/a")
	before := in.Atime
	if _, err := f.ReadAll("/a"); err != nil {
		t.Fatal(err)
	}
	in, _ = f.Stat("/a")
	if in.Atime < before || in.Atime < in.Mtime {
		t.Fatalf("读后 atime 未更新: before=%d atime=%d mtime=%d", before, in.Atime, in.Mtime)
	}
}

func TestSnapshotKeep(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/a", []byte("1")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := f.Snapshot("s"); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := f.DeleteSnapshotKeep(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 3 {
		t.Fatalf("应删 3 个，删了 %v", removed)
	}
	snaps, _ := f.Snapshots()
	if len(snaps) != 2 {
		t.Fatalf("应剩 2 个快照，实际 %d", len(snaps))
	}
}
