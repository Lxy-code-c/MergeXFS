package fs

import (
	"bytes"
	"compress/flate"
	"io"
	"sort"

	"mergedrive/internal/btree"
	"mergedrive/internal/disk"
)

// SnapReader 是"打开即定格"的文件读取器：文件大小和块映射在打开的一瞬间拍下来，
// 之后别人覆盖、截短、删除这个文件，读到的仍然是那一刻的内容。
//
// 为什么必须有：WebDAV/FUSE 下载一个文件时，如果同时有人 PUT 覆盖同名文件，
// 按"实时 inode"读会在中途撞到新的大小，HTTP 的 Content-Length 就对不上——
// 客户端收到的是"半截文件 + 连接异常"，Windows 资源管理器会直接报复制失败。
// 注意：光把块号拍下来还不够——那些块在树里已经不再被引用，一次 GC 就会把它们
// 放回空闲表，紧接着的写事务会把别的内容写进去，下载到的是"半截旧内容 + 新内容"
// 且长度还对得上（2026-12-25 审计复现）。所以打开时要把块钉住（pin），
// GC 的 mark 阶段把钉住的块当活块，Close 时再松手。
type SnapReader struct {
	fs     *FS
	size   int64
	chunks []uint64 // 升序
	exts   []extent
	pos    int64
	pinned []uint64 // 已钉住的物理块号
	closed bool
}

// maxSnapChunks 是定格读取愿意缓存的最大块数（约 16 GiB 稠密文件）。
// 再大就退化成流式读：那种体量的下载本来就要跑很久，内存更值钱。
const maxSnapChunks = 4 << 20

// OpenSnap 打开一个定格读取器。返回 ErrTooBig 时调用方应改用流式读。
// 整个过程在读事务里完成：查 inode、扫 extent、钉块三件事不能被 GC 插进来，
// 否则可能钉到已经被回收的块号上。
func (fs *FS) OpenSnap(path string) (*SnapReader, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.resolve(path)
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
	// chunks 与 exts 必须成对排序：只排 chunks 会让块号和 extent 错位，
	// 读出来的是别的块的内容（静默错数据，比报错难查得多）。
	idx := make([]int, len(chunks))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return chunks[idx[a]] < chunks[idx[b]] })
	sortedChunks := make([]uint64, len(chunks))
	sortedExts := make([]extent, len(exts))
	for i, j := range idx {
		sortedChunks[i] = chunks[j]
		sortedExts[i] = exts[j]
	}
	var pinList []uint64
	for _, e := range sortedExts {
		pinList = append(pinList, e.Phys[0])
		if e.Nrep >= 2 {
			pinList = append(pinList, e.Phys[1])
		}
	}
	fs.pinBlocks(pinList)
	return &SnapReader{fs: fs, size: int64(in.Size), chunks: sortedChunks, exts: sortedExts, pinned: pinList}, nil
}

// Close 松开钉住的块。重复调用安全。
func (r *SnapReader) Close() error {
	if r.closed {
		return nil
	}
	r.closed = true
	r.fs.unpinBlocks(r.pinned)
	r.pinned = nil
	return nil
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

func (fs *FS) pinBlocks(bs []uint64) {
	fs.pinsMu.Lock()
	defer fs.pinsMu.Unlock()
	if fs.pins == nil {
		fs.pins = make(map[uint64]int)
	}
	for _, b := range bs {
		fs.pins[b]++
	}
}

func (fs *FS) unpinBlocks(bs []uint64) {
	fs.pinsMu.Lock()
	defer fs.pinsMu.Unlock()
	for _, b := range bs {
		if n := fs.pins[b]; n > 1 {
			fs.pins[b] = n - 1
		} else {
			delete(fs.pins, b)
		}
	}
}

// markPinned 把钉住的块标成活块，GC 的 mark 阶段调用。
func (fs *FS) markPinned(bs *bitset) {
	fs.pinsMu.Lock()
	defer fs.pinsMu.Unlock()
	for b := range fs.pins {
		bs.set(b)
	}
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
