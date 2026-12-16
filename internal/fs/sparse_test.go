package fs

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// bytesReader / sliceWriter 让测试不必依赖 os 文件也能走流式接口。
func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

type sliceWriter struct {
	b   []byte
	off int
}

func (w *sliceWriter) Write(p []byte) (int, error) {
	n := copy(w.b[w.off:], p)
	w.off += n
	return n, nil
}

// TestReadToSparseKeepsHoles：稀疏文件导出不该把空洞写成零字节。
// 以前 1 TiB 稀疏文件导出要 1 TiB 磁盘（审计里真的撞到写满盘）。
func TestReadToSparseKeepsHoles(t *testing.T) {
	f, _ := mkfsMem(t, 1024, FormatOptions{})
	if err := f.WriteFile("/sp", []byte("head")); err != nil {
		t.Fatal(err)
	}
	// 扩到 64 MiB：中间全空洞
	if err := f.TruncatePath("/sp", 64<<20); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "sp.bin")
	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	size, written, err := f.ReadToSparse("/sp", out)
	if err != nil {
		t.Fatal(err)
	}
	out.Close()
	if size != 64<<20 {
		t.Fatalf("逻辑大小 %d，期望 %d", size, 64<<20)
	}
	if written > 1<<20 {
		t.Fatalf("实际写了 %d 字节，空洞没被跳过", written)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != 64<<20 {
		t.Fatalf("目标文件大小 %d，期望 64 MiB（Truncate 要撑出长度）", st.Size())
	}
	// 内容必须仍然正确：开头是 head，中间是 0
	back, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	buf := make([]byte, 4)
	if _, err := back.ReadAt(buf, 0); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if string(buf) != "head" {
		t.Fatalf("开头内容 %q", buf)
	}
	buf = make([]byte, 16)
	if _, err := back.ReadAt(buf, 32<<20); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	for _, b := range buf {
		if b != 0 {
			t.Fatalf("空洞位置读到了 %q", buf)
		}
	}
}

// TestRemoveAllDeep：超过 32 层的目录也必须删干净。
// 旧实现走 ListTree（深度截断 32），深层文件删不到，最后 Remove 报"目录非空"。
func TestRemoveAllDeep(t *testing.T) {
	f, _ := mkfsMem(t, 512, FormatOptions{})
	deep := "/d1"
	for i := 2; i <= 40; i++ {
		deep += "/d" + itoa(i)
	}
	if err := f.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile(deep+"/leaf.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := f.RemoveAll("/d1"); err != nil {
		t.Fatalf("深层目录删不掉: %v", err)
	}
	if _, err := f.Stat("/d1"); err == nil {
		t.Fatal("/d1 还在")
	}
	// 幂等：再删一次不该报错
	if err := f.RemoveAll("/d1"); err != nil {
		t.Fatalf("重复删除应当幂等: %v", err)
	}
}

// TestExtentsOf：只返回真有数据的 chunk，稀疏部分不出现。
func TestExtentsOf(t *testing.T) {
	f, _ := mkfsMem(t, 1024, FormatOptions{})
	if err := f.WriteFile("/e", []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := f.TruncatePath("/e", 100<<20); err != nil {
		t.Fatal(err)
	}
	chs, err := f.ExtentsOf(1 << 20) // 不存在的 ino
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) != 0 {
		t.Fatalf("不存在的 inode 不该有 extent: %v", chs)
	}
	in, err := f.Stat("/e")
	if err != nil {
		t.Fatal(err)
	}
	chs, err = f.ExtentsOf(in.Ino)
	if err != nil {
		t.Fatal(err)
	}
	if len(chs) != 1 || chs[0] != 0 {
		t.Fatalf("只应有 chunk 0，实际 %v", chs)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestWriteFromLeavesZeroChunksHole：导入全零内容是常态（dd 出来的镜像、空分区、虚拟机磁盘），
// 这些块不该在卷里各占一份数据块——以前一个 1 GiB 零文件会实打实占满卷。
func TestWriteFromLeavesZeroChunksHole(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	zeros := make([]byte, 8<<20) // 8 MiB 全零
	if _, err := f.WriteFrom("/zero", bytesReader(zeros)); err != nil {
		t.Fatal(err)
	}
	st, err := f.Stat("/zero")
	if err != nil {
		t.Fatal(err)
	}
	if st.Size != 8<<20 {
		t.Fatalf("大小 %d，期望 %d", st.Size, 8<<20)
	}
	ex, err := f.ExtentsOf(st.Ino)
	if err != nil {
		t.Fatal(err)
	}
	if len(ex) != 0 {
		t.Fatalf("全零文件不该有数据块，却有 %d 个", len(ex))
	}
	// 内容读回来还得是零
	buf := make([]byte, 8<<20)
	n, err := f.ReadTo("/zero", &sliceWriter{b: buf})
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if n != 8<<20 {
		t.Fatalf("读回 %d 字节", n)
	}
	for i, c := range buf {
		if c != 0 {
			t.Fatalf("第 %d 字节是 %d，应该是 0", i, c)
		}
	}
}

// TestReadToSparseSkipsZeroChunk：零块如果是历史数据（老版本写进去的），
// 导出时也要认出来当空洞，别把 1 GiB 的零写进目标盘。
func TestReadToSparseSkipsZeroChunk(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{})
	if err := f.WriteFile("/z", make([]byte, 4<<20)); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "z.bin")
	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	size, written, err := f.ReadToSparse("/z", out)
	if err != nil {
		t.Fatal(err)
	}
	if size != 4<<20 {
		t.Fatalf("逻辑大小 %d", size)
	}
	if written > 64<<10 {
		t.Fatalf("写了 %d 字节零数据，应该都当空洞跳过", written)
	}
}
