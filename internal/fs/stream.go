package fs

import (
	"io"
	"os"
	"sync"
)

// ReadTo 把文件内容流式写到 w：一次只占一个 chunk 的内存，空洞照常补零。
// 大文件导出/打印走这里，避免 ReadAll 把整个文件读进内存。
func (fs *FS) ReadTo(path string, w io.Writer) (int64, error) {
	tx := fs.BeginRead()
	defer tx.Abort()

	in, err := tx.resolve(path)
	if err != nil {
		return 0, err
	}
	if in.IsDir() {
		return 0, ErrIsDir
	}
	if in.IsSymlink() {
		return 0, ErrIsSymlink
	}
	buf := make([]byte, ChunkSize)
	var off int64
	for off < int64(in.Size) {
		n := int64(ChunkSize)
		if rem := int64(in.Size) - off; rem < n {
			n = rem
		}
		m, rerr := tx.ReadAt(in, off, buf[:n])
		if m > 0 {
			if _, werr := w.Write(buf[:m]); werr != nil {
				return off, werr
			}
			off += int64(m)
		}
		if rerr != nil && rerr != io.EOF {
			return off, rerr
		}
		if m == 0 {
			break
		}
	}
	return off, nil
}

// WriteFrom 用 r 的内容覆盖文件（流式，一次事务一次提交）。
// 读取端只占一个 chunk 的缓冲；最后一块不足 ChunkSize 时补零。
//
// 压缩和哈希是纯 CPU，按批并行做（2 核机器上 10 GiB 写入从 43 MiB/s 提到 90+），
// 落盘和 B+ 树写入仍严格按 chunk 顺序串行，语义不变。
func (fs *FS) WriteFrom(path string, r io.Reader) (int64, error) {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()

	in, err := tx.resolve(path)
	if err == ErrNotFound {
		in, err = tx.createFile(path, 0o644, 0, 0)
	}
	if err != nil {
		return 0, err
	}
	if in.IsDir() {
		return 0, ErrIsDir
	}
	if err := tx.Truncate(in, 0); err != nil {
		return 0, err
	}

	const batchN = 8
	batch := make([]*preparedChunk, 0, batchN)
	// 每批固定复用这几个 4 KiB 缓冲，别每块都新分配
	rawBufs := make([][]byte, batchN)
	for i := range rawBufs {
		rawBufs[i] = make([]byte, ChunkSize)
	}
	buf := make([]byte, ChunkSize)
	var chunk uint64
	var total int64

	flush := func() error {
		var wg sync.WaitGroup
		for _, p := range batch {
			if p == nil || p.zero {
				continue
			}
			wg.Add(1)
			go func(p *preparedChunk) {
				defer wg.Done()
				fs.prepareInto(p)
			}(p)
		}
		wg.Wait()
		for _, p := range batch {
			if p == nil || p.zero {
				chunk++ // 全零块：留空洞，块号照样推进
				if p != nil {
					p.release()
				}
				continue
			}
			if err := tx.writePrepared(in.Ino, chunk, p); err != nil {
				return err
			}
			p.release()
			chunk++
		}
		batch = batch[:0]
		return nil
	}

	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			for i := n; i < ChunkSize; i++ {
				buf[i] = 0
			}
			if allZero(buf) {
				batch = append(batch, &preparedChunk{zero: true})
			} else {
				raw := rawBufs[len(batch)]
				copy(raw, buf)
				batch = append(batch, &preparedChunk{raw: raw})
			}
			total += int64(n)
			if len(batch) == batchN {
				if err := flush(); err != nil {
					return total, err
				}
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return total, rerr
		}
	}
	if len(batch) > 0 {
		if err := flush(); err != nil {
			return total, err
		}
	}

	in.Size = uint64(total)
	in.Mtime = now()
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return total, err
	}
	if err := tx.Commit(); err != nil {
		return total, err
	}
	return total, nil
}

// allZero 判断一段字节是否全为 0。
func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// ReadToSparse 把文件内容写进一个可定位的文件句柄，**空洞不落盘**：
// 只有真的有数据的 chunk 才写，其余靠 Seek 跳过，最后 Truncate 到逻辑大小。
//
// 为什么单独做：`ReadTo` 会把空洞补成零字节写出去，一个 1 TiB 的稀疏文件
// 导出就要 1 TiB 磁盘——这是真事（审计里就撞到 "no space left on device"）。
// 稀疏导出在 Linux/macOS 上得到真正的空洞；Windows 上至少不会写一堆零。
//
// 返回（逻辑大小, 实际写出字节数, 错误）。
func (fs *FS) ReadToSparse(path string, out *os.File) (int64, int64, error) {
	tx := fs.BeginRead()
	defer tx.Abort()

	in, err := tx.resolve(path)
	if err != nil {
		return 0, 0, err
	}
	if in.IsDir() {
		return 0, 0, ErrIsDir
	}
	if in.IsSymlink() {
		return 0, 0, ErrIsSymlink
	}
	size := int64(in.Size)
	// 先清空目标：下面会跳过全零块，目标里原有的旧字节必须不能留下来
	// （get/export 传进来的通常是新建文件，但同一句柄被复用时也不会出错）。
	if err := out.Truncate(0); err != nil {
		return 0, 0, err
	}
	buf := make([]byte, ChunkSize)
	// 只遍历真的有数据的 chunk：稀疏文件的空洞靠最后的 Truncate 撑出来。
	// （逐个 chunk 探测在 1 TiB 稀疏文件上要 2.7 亿次查找，见 ExtentsOf 的注释）
	chunks, err := fs.ExtentsOf(in.Ino)
	if err != nil {
		return size, 0, err
	}
	var written int64
	for _, c := range chunks {
		off := int64(c) * ChunkSize
		if off >= size {
			break
		}
		n := int64(ChunkSize)
		if rem := size - off; rem < n {
			n = rem
		}
		m, rerr := tx.ReadAt(in, off, buf[:n])
		if m > 0 && !allZero(buf[:m]) {
			if _, werr := out.WriteAt(buf[:m], off); werr != nil {
				return size, written, werr
			}
			written += int64(m)
		}
		if rerr != nil && rerr != io.EOF {
			return size, written, rerr
		}
	}
	if err := out.Truncate(size); err != nil {
		return size, written, err
	}
	return size, written, nil
}
