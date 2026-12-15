package fs

import (
	"bytes"
	"strings"
	"testing"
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
