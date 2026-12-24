package fs

import (
	"bytes"
	"io"
	"testing"
)

// 定格读取：打开之后别人把文件覆盖成更短的内容，本次读取仍必须是完整旧内容，
// 且读到 size 就 EOF（不能提前 EOF，也不能拖出新内容）。
func TestSnapReaderIsStableUnderOverwrite(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	orig := bytes.Repeat([]byte("0123456789abcdef"), 40000) // ~640 KiB
	if err := f.WriteFile("/f", orig); err != nil {
		t.Fatal(err)
	}
	snap, err := f.OpenSnap("/f")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Size() != int64(len(orig)) {
		t.Fatalf("大小 %d", snap.Size())
	}
	if err := f.WriteFile("/f", []byte("short")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(orig)+10)
	n, err := snap.ReadAt(got, 0)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != len(orig) {
		t.Fatalf("读到 %d 字节，期望 %d（被覆盖影响了）", n, len(orig))
	}
	if !bytes.Equal(got[:n], orig) {
		t.Fatal("内容被覆盖影响了")
	}
}

// Range 读取：从中间读一小段，读到的必须是原内容对应位置。
func TestSnapReaderRange(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	body := bytes.Repeat([]byte("ABCDEFGH"), 20000)
	if err := f.WriteFile("/r", body); err != nil {
		t.Fatal(err)
	}
	snap, err := f.OpenSnap("/r")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	if _, err := snap.Seek(12345, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	n, err := snap.Read(buf)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != 100 || !bytes.Equal(buf, body[12345:12445]) {
		t.Fatalf("Range 读错: n=%d", n)
	}
}

// 2026-12-25 审计回归：GC 把旧块放回空闲表、紧接着写事务复用这些块时，
// 已打开的 SnapReader 不能被污染（此前会读到新写进去的内容，长度还对得上）。
// 修法：OpenSnap 钉块，GC 的 mark 阶段把钉住的块当活块。
func TestSnapReaderPinnedAcrossGC(t *testing.T) {
	f, _ := mkfsMem(t, 2048, FormatOptions{})
	A := bytes.Repeat([]byte("AAAA"), 100000) // ~400 KiB
	B := bytes.Repeat([]byte("BBBB"), 100000)
	C := bytes.Repeat([]byte("CCCC"), 100000)
	if err := f.WriteFile("/f", A); err != nil {
		t.Fatal(err)
	}
	snap, err := f.OpenSnap("/f")
	if err != nil {
		t.Fatal(err)
	}
	// 覆盖 /f：旧块被释放（要等 GC 才真正回到空闲表）
	if err := f.WriteFile("/f", B); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	// 再写几个大文件把空闲块吃干净，逼迫分配器复用刚释放的块
	for i := 0; i < 8; i++ {
		if err := f.WriteFile("/g"+string(rune('a'+i)), C); err != nil {
			t.Logf("第 %d 个填充文件失败（空间可能不够，正常）：%v", i, err)
			break
		}
	}
	got := make([]byte, len(A)+16)
	n, err := snap.ReadAt(got, 0)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != len(A) {
		t.Fatalf("读到 %d 字节", n)
	}
	if !bytes.Equal(got[:n], A) {
		// 找出第一处差异，方便判断是不是块被复用
		idx := 0
		for i := range A {
			if got[i] != A[i] {
				idx = i
				break
			}
		}
		t.Fatalf("定格读取被破坏：首个差异在偏移 %d（块号 %d），读到 %q", idx, idx/4048, got[idx:idx+8])
	}
}

// Close 之后必须松手：钉住的块要能重新被 GC 回收，否则一次下载漏掉 Close
// 就把那批块永久占住（对 4 GiB 文件等于整卷漏空间）。
func TestSnapReaderUnpinAfterClose(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	if err := f.WriteFile("/f", bytes.Repeat([]byte("x"), 100000)); err != nil {
		t.Fatal(err)
	}
	snap, err := f.OpenSnap("/f")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/f", []byte("short")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	pinned := f.used.count()
	if err := snap.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	if after := f.used.count(); after >= pinned {
		t.Fatalf("Close 之后块没被回收：%d -> %d", pinned, after)
	}
}
