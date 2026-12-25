package fs

import (
	"fmt"
	"testing"
)

// TestTinyFilesDoNotFakeNoSpace 钉住"小文件写多了不该假报空间不足"。
//
// 写时复制每提交一次都要重写"根 → 内节点 → 叶子"这条路径，上一代的节点块在
// gc/重开之前仍然挂在占用位图上。以前往一个 64 MiB 的卷里灌几千个 1 字节文件，
// 会在还剩 60 MiB 时就报"空间不足"——那是句假话。现在空闲低于 10% 会自动回收一次。
func TestTinyFilesDoNotFakeNoSpace(t *testing.T) {
	f, dev := mkfsMem(t, 16384, FormatOptions{Compress: true, Dedup: true}) // 64 MiB
	if err := f.Mkdir("/photo", 0o755); err != nil {
		t.Fatal(err)
	}
	const n = 6000
	for i := 0; i < n; i++ {
		if err := f.WriteFile(fmt.Sprintf("/photo/f-%05d.txt", i), []byte("x")); err != nil {
			t.Fatalf("第 %d 个文件就失败了（回收没生效？）: %v", i, err)
		}
	}
	// 内容仍然对
	got, err := f.ReadAll("/photo/f-05999.txt")
	if err != nil || string(got) != "x" {
		t.Fatalf("读回失败: %v %q", err, got)
	}
	// 活跃数据其实很少（内容都一样，去重后共享一个数据块）：显式 GC 之后
	// 占用必须掉下来，证明之前占着的是写时复制留下的垃圾，而不是真数据。
	before := f.used.count()
	if _, err := f.GC(); err != nil {
		t.Fatalf("gc: %v", err)
	}
	after := f.used.count()
	if after > 4000 {
		t.Fatalf("GC 之后仍占 %d 块（共 %d），活跃数据不可能这么多", after, dev.NumBlocks())
	}
	t.Logf("写到 %d 块 → GC 后 %d 块", before, after)
	// 重开后仍然健康，且文件都在
	f2 := reopen(t, dev, "")
	defer f2.Close()
	if _, err := f2.Stat("/photo/f-05999.txt"); err != nil {
		t.Fatalf("重开后文件不见了: %v", err)
	}
	if rep, err := f2.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("重开后 fsck 不干净: %v %v", rep.Errors, err)
	}
}
