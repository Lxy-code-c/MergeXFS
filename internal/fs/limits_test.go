package fs

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"mergedrive/internal/disk"
)

// TestTruncateZeroesTail 截短再伸长时，旧的尾巴不能重新露出来。
func TestTruncateZeroesTail(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()

	body := bytes.Repeat([]byte("机密内容"), 1000) // 12000 字节，跨 3 个块
	if err := f.WriteFile("/s", body); err != nil {
		t.Fatal(err)
	}
	if err := f.TruncatePath("/s", 100); err != nil {
		t.Fatal(err)
	}
	if err := f.TruncatePath("/s", int64(len(body))); err != nil {
		t.Fatal(err)
	}
	got, err := f.ReadAll("/s")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(body) {
		t.Fatalf("长度 %d，期望 %d", len(got), len(body))
	}
	if !bytes.Equal(got[:100], body[:100]) {
		t.Fatal("保留的部分被改坏了")
	}
	if !bytes.Equal(got[100:], make([]byte, len(body)-100)) {
		t.Fatal("截断前的内容在伸长后又出现了（数据残留）")
	}
}

// TestXattrLimitClearError 超上限的扩展属性必须是可读的报错，且原有属性不受影响。
func TestXattrLimitClearError(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/x", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	// 多个大属性现在会走外置存储，都能成功
	big := bytes.Repeat([]byte("a"), 3000)
	if err := f.SetXattr("/x", "user.big", big); err != nil {
		t.Fatalf("3000 字节属性应当能存下: %v", err)
	}
	another := bytes.Repeat([]byte("b"), 2000)
	if err := f.SetXattr("/x", "user.another", another); err != nil {
		t.Fatalf("第二个大属性应当走外置存储成功: %v", err)
	}
	// 超过单条上限才报错，而且要说清是哪个属性、上限多少
	err := f.SetXattr("/x", "user.tooBig", make([]byte, MaxXattrSize+1))
	if err == nil {
		t.Fatal("超过 16 MiB 的属性应当报错")
	}
	msg := err.Error()
	if !strings.Contains(msg, "扩展属性过大") || !strings.Contains(msg, "user.tooBig") || !strings.Contains(msg, "上限") {
		t.Fatalf("报错没说清是哪个属性超限: %v", err)
	}
	if v, err := f.GetXattr("/x", "user.big"); err != nil || !bytes.Equal(v, big) {
		t.Fatalf("失败的设置把原有属性弄丢了: %v", err)
	}
	if v, err := f.GetXattr("/x", "user.another"); err != nil || !bytes.Equal(v, another) {
		t.Fatalf("第二个大属性读回来不对: %v", err)
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
}

// TestSymlinkTargetLimit 超长符号链接必须被明确拒绝，而不是含糊的"键值过大"。
func TestSymlinkTargetLimit(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	defer f.Close()

	if err := f.Symlink(strings.Repeat("d", MaxSymlinkTarget), "/ok"); err != nil {
		t.Fatalf("上限内的目标应当可以创建: %v", err)
	}
	err := f.Symlink(strings.Repeat("d", MaxSymlinkTarget+1), "/bad")
	if err == nil {
		t.Fatal("超过上限的目标应当被拒绝")
	}
	if !strings.Contains(err.Error(), "符号链接目标过长") {
		t.Fatalf("报错不清楚: %v", err)
	}
	if err := f.Symlink("", "/empty"); err == nil {
		t.Fatal("空目标应当被拒绝")
	}
}

// TestCreateTruncatesExistingFile Create 到已存在文件时必须是"打开并截断"，
// 而且截断要真的落盘（以前事务没提交，静默什么都没做）。
func TestCreateTruncatesExistingFile(t *testing.T) {
	f, dev := mkfsMem(t, 512, FormatOptions{})
	defer f.Close()

	if err := f.WriteFile("/a", bytes.Repeat([]byte("x"), 5000)); err != nil {
		t.Fatal(err)
	}
	if err := f.Create("/a", 0644); err != nil {
		t.Fatal(err)
	}
	if in, err := f.Stat("/a"); err != nil || in.Size != 0 {
		t.Fatalf("Create 后大小应为 0: size=%d err=%v", in.Size, err)
	}
	f.Close()
	f2 := reopen(t, dev, "")
	defer f2.Close()
	if in, err := f2.Stat("/a"); err != nil || in.Size != 0 {
		t.Fatalf("重开后截断丢失: size=%d err=%v", in.Size, err)
	}
}

// TestUnknownFlagsReadOnly 卷上带着本版本不认识的特性位时，必须只读打开：
// 读得到，写要拒，并说清原因（而不是闷头按自己理解去写坏别人的新格式）。
func TestUnknownFlagsReadOnly(t *testing.T) {
	f, dev := mkfsMem(t, 256, FormatOptions{})
	if err := f.WriteFile("/a", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// 手工给两个超级块都塞上未知特性位（模拟"新版本卷被老版本打开"）
	buf := make([]byte, disk.BlockSize)
	for _, slot := range []uint64{SuperA, SuperB} {
		if err := dev.ReadRaw(slot, buf); err != nil {
			t.Fatal(err)
		}
		sup, err := decodeSuper(buf)
		if err != nil {
			t.Fatal(err)
		}
		sup.Flags |= 1 << 20
		if err := dev.WriteRaw(slot, sup.encode()); err != nil {
			t.Fatal(err)
		}
	}

	f2, err := Open(dev, OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer f2.Close()
	got, err := f2.ReadAll("/a")
	if err != nil || string(got) != "hello" {
		t.Fatalf("只读打开后读不到数据: %v", err)
	}
	err = f2.WriteFile("/b", []byte("x"))
	if err == nil {
		t.Fatal("未知特性位下写入应当被拒绝")
	}
	if !strings.Contains(err.Error(), "不认识的特性位") {
		t.Fatalf("只读原因不清楚: %v", err)
	}
}

// TestKDFIterUpperBound 超级块里的 KDF 迭代次数是不可信输入：
// 一个伪造镜像把它写成 0xFFFFFFFF，打开时就要空转约 4 亿次 PBKDF2 HMAC
// （实测 4000 万次已卡 15 秒以上），等于拿一个镜像当武器白耗一个核。
// 解超级块时必须直接判损坏，而不是老老实实跑下去。
func TestKDFIterUpperBound(t *testing.T) {
	// 先构造一份"迭代次数被改成天文数字"的超级块，确认解码层直接拒
	bad := &Super{Magic: [8]byte{'M', 'X', 'F', 'S', '0', '0', '0', '1'}, Version: 2, BlockSize: disk.BlockSize, TotalBlocks: 256, KDFIter: 0xFFFFFFFF}
	raw := bad.encode()
	if _, err := decodeSuper(raw); err == nil {
		t.Fatal("KDFIter 超上限时 decodeSuper 应当报损坏")
	} else if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("应当是 ErrCorrupt，实际 %v", err)
	}
	// 边界：正好等于上限要放行，上限 +1 要拒
	ok := &Super{Magic: bad.Magic, Version: 2, BlockSize: disk.BlockSize, TotalBlocks: 256, KDFIter: maxKDFIter}
	if _, err := decodeSuper(ok.encode()); err != nil {
		t.Fatalf("迭代次数正好等于上限时不该报错: %v", err)
	}
	over := &Super{Magic: bad.Magic, Version: 2, BlockSize: disk.BlockSize, TotalBlocks: 256, KDFIter: maxKDFIter + 1}
	if _, err := decodeSuper(over.encode()); err == nil {
		t.Fatal("上限 +1 应当被拒")
	}

	// 再验证打开路径：真卷被改成天文数字后，Open 必须毫秒级失败，不能空转
	f, dev := mkfsMem(t, 256, FormatOptions{Passphrase: "testpass123"})
	f.sup.KDFIter = 0xFFFFFFFF
	if err := f.writeSuper(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := Open(dev, OpenOptions{Passphrase: "testpass123"}); err == nil {
		t.Fatal("迭代次数异常的镜像不该打开成功")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("应当在毫秒级就失败，实际花了 %v", d)
	}
}
