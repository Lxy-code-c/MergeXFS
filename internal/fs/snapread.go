package fs

import (
	"bytes"
	"compress/flate"
	"io"
	"sort"

	"mergexfs/internal/btree"
	"mergexfs/internal/disk"
)

// SnapReader 是"打开即定格"的文件读取器：文件大小和块映射在打开的一瞬间拍下来，
// 之后别人覆盖、截短、删除这个文件，读到的仍然是那一刻的内容。
//
// 为什么必须有：WebDAV/FUSE 下载一个文件时，如果同时有人 PUT 覆盖同名文件，
// 按"实时 inode"读会在中途撞到新的大小，HTTP 的 Content-Length 就对不上——
// 客户端收到的是"半截文件 + 连接异常"，Windows 资源管理器会直接报复制失败。
// 数据块本身是写时复制的，旧块在 GC 之前不会被复用，所以定格读取是安全的。
type SnapReader struct {
	fs     *FS
	size   int64
	chunks []uint64 // 升序
	exts   []extent
	pos    int64
}

// maxSnapChunks 是定格读取愿意缓存的最大块数（约 16 GiB 稠密文件）。
// 再大就退化成流式读：那种体量的下载本来就要跑很久，内存更值钱。
const maxSnapChunks = 4 << 20

// OpenSnap 打开一个定格读取器。返回 ErrTooBig 时调用方应改用流式读。
func (fs *FS) OpenSnap(path string) (*SnapReader, error) {
	in, err := fs.Stat(path)
	if err != nil {
		return nil, err
	}
	if in.IsDir() {
		return nil, ErrIsDir
	}
	if in.IsSymlink() {
		return nil, ErrIsSymlink
	}
	hi := btreeExtentKey(in.Ino+1, 0)
	var chunks []uint64
	var exts []extent
	err = fs.tree.Scan(btreeExtentKey(in.Ino, 0), &hi, func(k btree.Key, v []byte) bool {
		e, err := decodeExtent(v)
		if err != nil {
			return false
		}
		cp := *e
		chunks = append(chunks, k.Arg())
		exts = append(exts, cp)
		return true
	})
	if err != nil {
		return nil, err
	}
	if len(chunks) > maxSnapChunks {
		return nil, ErrTooBig
	}
	sort.Slice(chunks, func(i, j int) bool { return chunks[i] < chunks[j] })
	return &SnapReader{fs: fs, size: int64(in.Size), chunks: chunks, exts: exts}, nil
}

// Size 是打开那一刻的文件大小。
func (r *SnapReader) Size() int64 { return r.size }

func (r *SnapReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		off += r.pos
	case io.SeekEnd:
		off += r.size
	default:
		return 0, ErrInvalid
	}
	if off < 0 {
		return 0, ErrInvalid
	}
	r.pos = off
	return off, nil
}

// ReadAt 读取定格内容，空洞补零。
func (r *SnapReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, ErrInvalid
	}
	if off >= r.size {
		return 0, io.EOF
	}
	n := len(p)
	if max := int(r.size - off); n > max {
		n = max
	}
	// 先把整段清零：没有 extent 的块就是空洞
	for i := range p[:n] {
		p[i] = 0
	}
	firstChunk := uint64(off) / ChunkSize
	lastChunk := uint64(off+int64(n)-1) / ChunkSize
	idx := sort.Search(len(r.chunks), func(i int) bool { return r.chunks[i] >= firstChunk })
	for ; idx < len(r.chunks) && r.chunks[idx] <= lastChunk; idx++ {
		chunk := r.chunks[idx]
		want, err := r.chunkData(r.exts[idx])
		if err != nil {
			return 0, err
		}
		base := int64(chunk) * ChunkSize
		srcStart := int64(0)
		if base < off {
			srcStart = off - base
		}
		dstStart := base + srcStart - off
		cnt := int64(len(want)) - srcStart
		if rem := int64(n) - dstStart; cnt > rem {
			cnt = rem
		}
		if cnt > 0 {
			copy(p[dstStart:dstStart+cnt], want[srcStart:srcStart+cnt])
		}
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Read 实现 io.Reader（给 ServeContent 用 Seek+Read 时兜底）。
func (r *SnapReader) Read(p []byte) (int, error) {
	n, err := r.ReadAt(p, r.pos)
	r.pos += int64(n)
	return n, err
}

func (r *SnapReader) chunkData(e extent) ([]byte, error) {
	payload := make([]byte, disk.PayloadSize)
	if err := r.fs.dev.ReadBlock(e.Phys[0], payload); err != nil {
		return nil, err
	}
	stored := payload[:e.StoredLen]
	if e.Comp == CompDeflate {
		rr := flateReaderPool.Get().(io.ReadCloser)
		if err := rr.(flate.Resetter).Reset(bytes.NewReader(stored), nil); err != nil {
			return nil, ErrCorrupt
		}
		defer func() {
			rr.Close()
			flateReaderPool.Put(rr)
		}()
		out := make([]byte, e.RawLen)
		if _, err := io.ReadFull(rr, out); err != nil {
			return nil, ErrCorrupt
		}
		return out, nil
	}
	out := make([]byte, e.RawLen)
	copy(out, stored)
	return out, nil
}
