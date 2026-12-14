package fs

import (
	"io"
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

	buf := make([]byte, ChunkSize)
	var chunk uint64
	var total int64
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			for i := n; i < ChunkSize; i++ {
				buf[i] = 0
			}
			if werr := tx.writeChunk(in.Ino, chunk, buf); werr != nil {
				return total, werr
			}
			chunk++
			total += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return total, rerr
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
