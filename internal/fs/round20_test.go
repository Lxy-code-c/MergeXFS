package fs

import (
	"bytes"
	"strings"
	"testing"

	"mergedrive/internal/disk"
)

// mkfsMemPass 建一个加密卷（带口令），返回 FS 与设备。
func mkfsMemPass(t *testing.T, blocks uint64, pass string, opt FormatOptions) (*FS, *disk.MemDevice) {
	t.Helper()
	opt.Passphrase = pass
	return mkfsMem(t, blocks, opt)
}

// 换口令：数据不动、旧口令立刻失效、新口令能读回原内容。
func TestRekeyKeepsDataAndSwitchesPass(t *testing.T) {
	f, dev := mkfsMemPass(t, 1024, "oldpass88", FormatOptions{Compress: true})
	content := bytes.Repeat([]byte("k"), 20000)
	if err := f.WriteFile("/f", content); err != nil {
		t.Fatal(err)
	}
	if !f.KeySlot() {
		t.Fatal("新卷应该用钥匙槽保存数据密钥")
	}
	if err := f.Rekey("newpass99"); err != nil {
		t.Fatalf("换口令失败: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(dev, OpenOptions{Passphrase: "oldpass88"}); err == nil {
		t.Fatal("旧口令换完之后还能开，等于没换")
	}
	f2, err := Open(dev, OpenOptions{Passphrase: "newpass99"})
	if err != nil {
		t.Fatalf("新口令打不开: %v", err)
	}
	defer f2.Close()
	got, err := f2.ReadAll("/f")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("换口令后内容变了: %d 字节 vs %d 字节", len(got), len(content))
	}
	rep, err := f2.Fsck(false)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK() {
		t.Fatalf("换口令后体检不干净: %v", rep.Errors)
	}
}

// 换口令不能把"数据密钥"本身换掉：换完除超级块外，整卷原始字节必须一个都没变。
func TestRekeyDoesNotTouchDataBlocks(t *testing.T) {
	f, dev := mkfsMemPass(t, 512, "oldpass88", FormatOptions{})
	if err := f.WriteFile("/f", bytes.Repeat([]byte("z"), 9000)); err != nil {
		t.Fatal(err)
	}
	snap := func() [][]byte {
		out := make([][]byte, dev.NumBlocks())
		for b := uint64(0); b < dev.NumBlocks(); b++ {
			buf := make([]byte, disk.BlockSize)
			if err := dev.ReadRaw(b, buf); err != nil {
				t.Fatal(err)
			}
			out[b] = buf
		}
		return out
	}
	before := snap()
	if err := f.Rekey("newpass99"); err != nil {
		t.Fatal(err)
	}
	after := snap()
	// 0/1 是超级块、2 是事务日志：换口令只该动这三块。
	for b := uint64(0); b < dev.NumBlocks(); b++ {
		if b < DataStart {
			continue
		}
		if !bytes.Equal(before[b], after[b]) {
			t.Fatalf("块 %d 在换口令时被改写了（应该只用同一把数据密钥、一个字节都不碰）", b)
		}
	}
	if bytes.Equal(before[SuperA], after[SuperA]) && bytes.Equal(before[SuperB], after[SuperB]) {
		t.Fatal("超级块没变，说明钥匙槽根本没更新")
	}
}

func TestRekeyRejectsBadInput(t *testing.T) {
	// 没加密的卷没有口令可换
	plain, _ := mkfsMem(t, 256, FormatOptions{})
	defer plain.Close()
	if err := plain.Rekey("newpass99"); err == nil {
		t.Fatal("未加密卷不该允许换口令")
	}
	// 新口令太短
	enc, _ := mkfsMemPass(t, 256, "oldpass88", FormatOptions{})
	defer enc.Close()
	if err := enc.Rekey("short"); err == nil || !strings.Contains(err.Error(), "8 个字符") {
		t.Fatalf("短口令应被拒: %v", err)
	}
}

// 树节点镜像：正本坏掉时用镜像顶上，并且把正本修回去。
func TestMetaMirrorHealsCorruptRoot(t *testing.T) {
	f, dev := mkfsMem(t, 2048, FormatOptions{Compress: true, Replicas: 2})
	content := bytes.Repeat([]byte("m"), 30000)
	if err := f.WriteFile("/f", content); err != nil {
		t.Fatal(err)
	}
	if !f.metaMirror() {
		t.Fatal("--replicas 2 的卷应该启用树节点镜像")
	}
	root := f.Tree().RootPtr()
	if root%2 != 0 {
		t.Fatalf("镜像卷的根块号应该是偶数（正本 2k、镜像 2k+1），得到 %d", root)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	dev.CorruptBlock(root) // 只坏正本

	f2 := reopen(t, dev, "")
	defer f2.Close()
	got, err := f2.ReadAll("/f")
	if err != nil {
		t.Fatalf("正本坏了、镜像还在，却读不出文件: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("自愈后内容不对")
	}
	if f2.ReplicaHeals == 0 {
		t.Fatal("应该记一次自愈")
	}
	// 自愈是否真的把正本写回去了：再开一次读同一块，不该再触发自愈
	f3 := reopen(t, dev, "")
	if f3.ReplicaHeals != 0 {
		t.Fatalf("正本没被修回去（第二次打开又自愈了 %d 次）", f3.ReplicaHeals)
	}
	f3.Close()
}

// 正本与镜像都坏：普通打开要明确报错，fsck --repair 才能回退上一代次。
func TestMetaMirrorBothBadReportsClearly(t *testing.T) {
	f, dev := mkfsMem(t, 2048, FormatOptions{Replicas: 2})
	if err := f.WriteFile("/f", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	root := f.Tree().RootPtr()
	f.Close()
	dev.CorruptBlock(root)
	dev.CorruptBlock(root + 1)
	_, err := Open(dev, OpenOptions{})
	if err == nil {
		t.Fatal("两份都坏了还能打开，说明校验没生效")
	}
	if !strings.Contains(err.Error(), "正本与镜像都读不出来") {
		t.Fatalf("报错没说清是两份都坏: %v", err)
	}
}

// 根节点两份都坏时，fsck --repair 回退到另一个超级槽里上一代次的树。
func TestRootFallbackToOlderGen(t *testing.T) {
	f, dev := mkfsMem(t, 2048, FormatOptions{Replicas: 2})
	if err := f.WriteFile("/keep", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	// 再提交一次，让两个槽里的根指针不同
	if err := f.WriteFile("/later", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	root := f.Tree().RootPtr()
	f.Close()

	// 当前代次的根（正本 + 镜像）都打断
	dev.CorruptBlock(root)
	dev.CorruptBlock(root + 1)

	if _, err := Open(dev, OpenOptions{}); err == nil {
		t.Fatal("根坏了不该悄悄打开")
	}
	f2, err := Open(dev, OpenOptions{RecoverRoot: true})
	if err != nil {
		t.Fatalf("fsck --repair 都救不回来: %v", err)
	}
	defer f2.Close()
	if f2.RecoverNote() == "" {
		t.Fatal("回退了代次却没留下说明")
	}
	// 上一代次的树里应该有 /keep
	if _, err := f2.Stat("/keep"); err != nil {
		t.Fatalf("回退后的树里找不到上一代次写进去的文件: %v", err)
	}
	got, err := f2.ReadAll("/keep")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v1" {
		t.Fatalf("回退后内容不对: %q", got)
	}
}

// 回滚不能把已删除的快照复活（复活会指向已被回收复用的块，读出来是别人的数据）。
func TestRollbackDoesNotResurrectDeletedSnapshot(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	defer f.Close()
	if err := f.WriteFile("/f", bytes.Repeat([]byte("a"), 3000)); err != nil {
		t.Fatal(err)
	}
	s1, err := f.Snapshot("s1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/f", bytes.Repeat([]byte("b"), 5000)); err != nil {
		t.Fatal(err)
	}
	s2, err := f.Snapshot("s2")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteSnapshot(s1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/f", bytes.Repeat([]byte("c"), 7000)); err != nil {
		t.Fatal(err)
	}
	if err := f.Rollback(s2.ID); err != nil {
		t.Fatal(err)
	}
	snaps, err := f.Snapshots()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snaps {
		if s.ID == s1.ID {
			t.Fatalf("快照 #%d 删了又回滚活了", s1.ID)
		}
	}
	if err := f.Rollback(s1.ID); err == nil {
		t.Fatal("已删除的快照还能回滚，说明撤销没生效")
	}
	got, err := f.ReadAll("/f")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.Repeat([]byte("b"), 5000)) {
		t.Fatalf("回滚到 s2 后内容不对（长度 %d）", len(got))
	}
}

// v2 日志的钥匙槽段被改坏时，不能被当成"v1 老日志"收下：
// 那样回滚日志会把超级块里的钥匙槽写成垃圾，整个加密卷打不开。
func TestJournalTailCorruptionNotMistakenForV1(t *testing.T) {
	f, dev := mkfsMemPass(t, 512, "oldpass88", FormatOptions{})
	if err := f.WriteFile("/f", []byte("data")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	buf := make([]byte, disk.BlockSize)
	if err := dev.ReadRaw(Reserved, buf); err != nil {
		t.Fatal(err)
	}
	buf[190] ^= 0xFF // 落在钥匙槽段（144..204）
	if err := dev.WriteRaw(Reserved, buf); err != nil {
		t.Fatal(err)
	}
	g := reopen(t, dev, "oldpass88")
	defer g.Close()
	got, err := g.ReadAll("/f")
	if err != nil {
		t.Fatalf("坏日志不该影响读文件: %v", err)
	}
	if string(got) != "data" {
		t.Fatalf("内容不对: %q", got)
	}
	// 关键：日志没被当成有效记录收下（收下就会拿它去覆盖超级块）
	if g.journalReplayed {
		t.Fatal("尾巴坏掉的日志被当成了有效日志并回滚")
	}
	if g.vkey == nil || len(g.vkey) != dekLen {
		t.Fatal("数据密钥丢了")
	}
}
