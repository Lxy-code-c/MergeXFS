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
