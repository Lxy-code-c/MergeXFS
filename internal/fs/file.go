package fs

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"

	"mergedrive/internal/btree"
	"mergedrive/internal/disk"
)

// 压缩算法
const (
	CompNone    uint8 = 0
	CompDeflate uint8 = 1
)

// extent 是一条数据块描述符，对应一个 ChunkSize 的文件区间。
type extent struct {
	RawLen    uint32
	StoredLen uint32
	Comp      uint8
	Nrep      uint8
	Phys      [2]uint64
}

func (e *extent) encode() []byte {
	buf := make([]byte, 28)
	binary.BigEndian.PutUint32(buf[0:4], e.RawLen)
	binary.BigEndian.PutUint32(buf[4:8], e.StoredLen)
	buf[8] = e.Comp
	buf[9] = e.Nrep
	binary.BigEndian.PutUint16(buf[10:12], 0)
	binary.BigEndian.PutUint64(buf[12:20], e.Phys[0])
	binary.BigEndian.PutUint64(buf[20:28], e.Phys[1])
	return buf
}

func decodeExtent(buf []byte) (*extent, error) {
	if len(buf) < 28 {
		return nil, ErrCorrupt
	}
	e := &extent{
		RawLen:    binary.BigEndian.Uint32(buf[0:4]),
		StoredLen: binary.BigEndian.Uint32(buf[4:8]),
		Comp:      buf[8],
		Nrep:      buf[9],
		Phys:      [2]uint64{binary.BigEndian.Uint64(buf[12:20]), binary.BigEndian.Uint64(buf[20:28])},
	}
	// 一条 extent 最多承载 ChunkSize 字节，压缩后不超过磁盘负载大小。
	// 不校验的话，损坏/构造过的镜像可以塞一个 RawLen = 4e9 的记录，
	// 读文件时 make([]byte, e.RawLen) 直接顶到 4 GB —— 单条记录就够把进程拖垮。
	if e.RawLen > ChunkSize || e.StoredLen > disk.PayloadSize {
		return nil, ErrCorrupt
	}
	return e, nil
}

func (fs *FS) compressEnabled() bool { return fs.sup.Flags&FlagCompress != 0 }
func (fs *FS) dedupEnabled() bool    { return fs.sup.Flags&FlagDedup != 0 }
func (fs *FS) replicas() int {
	if fs.sup.Flags&FlagReplicas != 0 {
		return 2
	}
	return 1
}

// getExtent 读取某块的描述符。
// ExtentsOf 返回这个 inode 真正有数据的 chunk 下标（升序）。
// 稀疏文件可能有几十亿个 chunk，逐个 getExtent 探测是 O(文件大小/4KiB) 次查找，
// 1 TiB 稀疏文件要 2.7 亿次——导出会等上十几秒。这里直接按 key 区间扫一遍。
func (fs *FS) ExtentsOf(ino uint64) ([]uint64, error) {
	var out []uint64
	hi := btreeExtentKey(ino+1, 0)
	err := fs.tree.Scan(btreeExtentKey(ino, 0), &hi, func(k btree.Key, v []byte) bool {
		if k.Type() != btree.TExtent {
			return false
		}
		if k.Ino() != ino {
			return false
		}
		out = append(out, k.Arg())
		return true
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (tx *Txn) getExtent(ino, chunk uint64) (*extent, bool, error) {
	v, ok, err := tx.fs.tree.Get(btreeExtentKey(ino, chunk))
	if err != nil || !ok {
		return nil, ok, err
	}
	e, err := decodeExtent(v)
	return e, true, err
}

// flate 的 Writer/Reader 结构体很大（数百 KB），必须复用，否则每个 4KiB 块
// 都要清零一次大对象，写吞吐会掉到个位数 MiB/s。
var (
	flateWriterPool = sync.Pool{New: func() any {
		w, _ := flate.NewWriter(io.Discard, 1)
		return w
	}}
	flateReaderPool = sync.Pool{New: func() any {
		return flate.NewReader(bytes.NewReader(nil))
	}}
)

// compressBufPool 复用压缩输出缓冲：每块新建 2 KiB Buffer 在 10 GiB 写入里
// 就是 260 万次分配，GC 全耗在这上面。
var compressBufPool = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// looksIncompressible 用字节直方图估熵，判断这块值不值得压。
//
// 为什么需要：deflate 在 4 KiB 随机数据上几乎不省一个字节，却要花掉 90 微秒，
// 实测让 2 GiB 随机数据的写入从 247 MiB/s 掉到 35 MiB/s。视频、图片、加密盘、
// 已压缩归档都长得像随机数据，先花 1 微秒算个熵就知道不用压。
//
// 判据：香农熵 > 7.6 bit/byte。纯随机 ≈ 8.0（4 KiB 采样大约 7.95），
// 文本 ≈ 4.5，可执行文件 ≈ 6，都不会被误判。
func looksIncompressible(raw []byte) bool {
	if len(raw) < 1024 {
		return false
	}
	var hist [256]uint32
	for _, c := range raw {
		hist[c]++
	}
	n := float64(len(raw))
	var ent float64
	for _, c := range hist {
		if c == 0 {
			continue
		}
		p := float64(c) / n
		ent -= p * math.Log2(p)
	}
	return ent > 7.6
}

// compressChunkInto 把 raw 压进 dst 缓冲（dst 由调用方从池里取、用完归还）。
func compressChunkInto(raw []byte, dst *bytes.Buffer) bool {
	if looksIncompressible(raw) {
		return false // 压了也是白压，直接原样存
	}
	dst.Reset()
	w := flateWriterPool.Get().(*flate.Writer)
	w.Reset(dst)
	_, err := w.Write(raw)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	flateWriterPool.Put(w)
	if err != nil {
		return false
	}
	return dst.Len() < len(raw)-16
}

func compressChunk(raw []byte) ([]byte, bool) {
	buf := compressBufPool.Get().(*bytes.Buffer)
	if !compressChunkInto(raw, buf) {
		compressBufPool.Put(buf)
		return nil, false
	}
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	compressBufPool.Put(buf)
	return out, true
}

// sameStoredBytes 校验去重候选块里存的确实是同一份数据。
// 只信索引是不够的：索引可能指向一个已被回收、又被重新分配成树节点的块
// （重新打开卷时位图会重建，而索引要等 GC 才剪枝），那时长度全对、内容全错。
func (fs *FS) sameStoredBytes(e *extent, stored []byte) bool {
	if e.StoredLen > disk.PayloadSize || int(e.StoredLen) > len(stored) {
		return false
	}
	buf := make([]byte, disk.PayloadSize)
	if err := fs.dev.ReadBlock(e.Phys[0], buf); err != nil {
		return false
	}
	return bytes.Equal(buf[:e.StoredLen], stored[:e.StoredLen])
}

// preparedChunk 是把"压缩 + 哈希"做完的块：可以并行准备、按顺序落盘。
type preparedChunk struct {
	raw    []byte        // 4 KiB 原始内容
	stored []byte        // 实际要写的字节（压缩后或原样）
	cbuf   *bytes.Buffer // 压缩输出缓冲，写完归还池子
	comp   uint8         // CompNone / CompDeflate
	h1, h2 uint64        // 去重哈希，未开去重时为 0
	zero   bool          // 全零块：留空洞，不写数据
}

func (p *preparedChunk) release() {
	if p.cbuf != nil {
		compressBufPool.Put(p.cbuf)
		p.cbuf = nil
	}
}

var blockBufPool = sync.Pool{New: func() any { b := make([]byte, disk.PayloadSize); return &b }}

// prepareInto 压缩并算哈希。纯 CPU，不碰树，所以可以多 goroutine 并行。
func (fs *FS) prepareInto(p *preparedChunk) {
	p.stored = p.raw
	p.comp = CompNone
	if fs.compressEnabled() {
		buf := compressBufPool.Get().(*bytes.Buffer)
		if compressChunkInto(p.raw, buf) {
			p.stored = buf.Bytes()
			p.cbuf = buf
			p.comp = CompDeflate
		} else {
			compressBufPool.Put(buf)
		}
	}
	if fs.dedupEnabled() {
		p.h1, p.h2 = hashBytes(p.raw)
	}
}

// writeChunk 写入一个完整 chunk（长度必须为 ChunkSize）。
func (tx *Txn) writeChunk(ino, chunk uint64, raw []byte) error {
	p := &preparedChunk{raw: raw}
	tx.fs.prepareInto(p)
	return tx.writePrepared(ino, chunk, p)
}

// writePrepared 把准备好的块落盘。必须在同一个事务里按 chunk 顺序调用。
func (tx *Txn) writePrepared(ino, chunk uint64, p *preparedChunk) error {
	if err := tx.writable(); err != nil {
		return err
	}
	fs := tx.fs
	if len(p.raw) != ChunkSize {
		return fmt.Errorf("内部错误：chunk 长度 %d", len(p.raw))
	}
	stored, comp := p.stored, p.comp
	e := &extent{RawLen: uint32(len(p.raw)), StoredLen: uint32(len(stored)), Comp: comp, Nrep: uint8(fs.replicas())}

	// 去重：同内容只存一份（哈希只在 prepareInto 里算一次，别重复算）
	if fs.dedupEnabled() {
		if v, ok, err := fs.tree.Get(btreeDedupKey(p.h1, p.h2)); err == nil && ok {
			if old, err := decodeExtent(v); err == nil && old.RawLen == uint32(len(p.raw)) &&
				old.StoredLen == uint32(len(stored)) && old.Comp == comp &&
				old.Nrep == e.Nrep && fs.used.test(old.Phys[0]) &&
				fs.sameStoredBytes(old, stored) {
				fs.DedupHits++
				return fs.tree.Put(btreeExtentKey(ino, chunk), v)
			}
		}
	}

	if p.zero {
		p.release()
		return nil
	}
	bp := blockBufPool.Get().(*[]byte)
	buf := *bp
	copy(buf, stored)
	for i := len(stored); i < len(buf); i++ {
		buf[i] = 0
	}
	for i := 0; i < int(e.Nrep); i++ {
		b, err := fs.allocBlock()
		if err != nil {
			blockBufPool.Put(bp)
			p.release()
			return err
		}
		if err := fs.dev.WriteBlock(b, buf); err != nil {
			blockBufPool.Put(bp)
			p.release()
			return err
		}
		e.Phys[i] = b
	}
	blockBufPool.Put(bp)
	p.release()
	enc := e.encode()
	if fs.dedupEnabled() {
		if err := fs.tree.Put(btreeDedupKey(p.h1, p.h2), enc); err != nil {
			return err
		}
	}
	fs.RawBytes += uint64(len(p.raw))
	fs.CompressedBytes += uint64(len(stored))
	return fs.tree.Put(btreeExtentKey(ino, chunk), enc)
}

// readBlockWithHeal 读数据块，主副本损坏时用第二副本修复（自愈）。
func (tx *Txn) readBlockWithHeal(e *extent, idx int) ([]byte, error) {
	fs := tx.fs
	buf := make([]byte, disk.PayloadSize)
	if err := fs.dev.ReadBlock(e.Phys[idx], buf); err == nil {
		return buf, nil
	}
	if e.Nrep < 2 || idx != 0 {
		return nil, ErrCorrupt
	}
	alt := make([]byte, disk.PayloadSize)
	if err := fs.dev.ReadBlock(e.Phys[1], alt); err != nil {
		return nil, ErrCorrupt
	}
	if err := fs.dev.WriteBlock(e.Phys[0], alt); err != nil {
		return nil, err
	}
	fs.ReplicaHeals++
	copy(buf, alt)
	return buf, nil
}

// readChunk 读出原始数据（ChunkSize 字节）。
func (tx *Txn) readChunk(ino, chunk uint64) ([]byte, bool, error) {
	e, ok, err := tx.getExtent(ino, chunk)
	if err != nil || !ok {
		return nil, ok, err
	}
	payload, err := tx.readBlockWithHeal(e, 0)
	if err != nil {
		return nil, false, err
	}
	stored := payload[:e.StoredLen]
	if e.Comp == CompDeflate {
		rr := flateReaderPool.Get().(io.ReadCloser)
		if err := rr.(flate.Resetter).Reset(bytes.NewReader(stored), nil); err != nil {
			return nil, false, ErrCorrupt
		}
		r := rr
		defer func() {
			r.Close()
			flateReaderPool.Put(r)
		}()
		out := make([]byte, e.RawLen)
		if _, err := io.ReadFull(r, out); err != nil {
			return nil, false, ErrCorrupt
		}
		return out, true, nil
	}
	out := make([]byte, e.RawLen)
	copy(out, stored)
	return out, true, nil
}

// ReadAt 读取文件区间，空洞补零。
func (tx *Txn) ReadAt(in *Inode, off int64, buf []byte) (int, error) {
	if off < 0 {
		return 0, ErrInvalid
	}
	if off >= int64(in.Size) {
		return 0, io.EOF
	}
	max := int(int64(in.Size) - off)
	n := len(buf)
	if n > max {
		n = max
	}
	fs := tx.fs
	fs.Reads++
	startChunk := uint64(off) / ChunkSize
	endChunk := uint64(off+int64(n)-1) / ChunkSize
	var cur []byte
	curValid := false
	curIdx := ^uint64(0)
	for i := 0; i < n; {
		abs := off + int64(i)
		chunk := uint64(abs) / ChunkSize
		_ = startChunk
		_ = endChunk
		if chunk != curIdx {
			data, ok, err := tx.readChunk(in.Ino, chunk)
			if err != nil {
				return i, err
			}
			cur, curValid, curIdx = data, ok, chunk
		}
		within := int(uint64(abs) % ChunkSize)
		cnt := ChunkSize - within
		if cnt > n-i {
			cnt = n - i
		}
		if curValid {
			copy(buf[i:i+cnt], cur[within:within+cnt])
		} else {
			for j := 0; j < cnt; j++ {
				buf[i+j] = 0
			}
		}
		i += cnt
	}
	if n == max {
		return n, io.EOF
	}
	return n, nil
}

// WriteAt 写入文件区间（部分写走读-改-写）。
func (tx *Txn) WriteAt(in *Inode, off int64, data []byte) (int, error) {
	if off < 0 {
		return 0, ErrInvalid
	}
	if off > 1<<48 {
		return 0, ErrInvalid
	}
	fs := tx.fs
	written := 0
	for written < len(data) {
		abs := off + int64(written)
		chunk := uint64(abs) / ChunkSize
		within := int(uint64(abs) % ChunkSize)
		cnt := ChunkSize - within
		if cnt > len(data)-written {
			cnt = len(data) - written
		}
		if within == 0 && cnt == ChunkSize {
			if err := tx.writeChunk(in.Ino, chunk, data[written:written+cnt]); err != nil {
				return written, err
			}
		} else {
			cur, ok, err := tx.readChunk(in.Ino, chunk)
			if err != nil {
				return written, err
			}
			if !ok {
				cur = make([]byte, ChunkSize)
			}
			copy(cur[within:within+cnt], data[written:written+cnt])
			if err := tx.writeChunk(in.Ino, chunk, cur); err != nil {
				return written, err
			}
		}
		fs.Writes++
		written += cnt
	}
	if end := uint64(off) + uint64(len(data)); end > in.Size {
		in.Size = end
	}
	in.Mtime = now()
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return written, err
	}
	return written, nil
}

// Truncate 截断/扩展文件（扩展为稀疏空洞）。
func (tx *Txn) Truncate(in *Inode, size int64) error {
	if size < 0 {
		return ErrInvalid
	}
	if in.IsDir() {
		return ErrIsDir
	}
	if size < int64(in.Size) {
		lastKeep := uint64(size) / ChunkSize
		if uint64(size)%ChunkSize == 0 && size > 0 {
			// 保留 [0, lastKeep) 的块
		} else {
			lastKeep = lastKeep + 1
		}
		lo := btree.MakeKey(btree.TExtent, in.Ino, lastKeep)
		hi := prefixEnd(btree.TExtent, in.Ino)
		var keys []btree.Key
		if err := tx.fs.tree.Scan(lo, &hi, func(k btree.Key, _ []byte) bool {
			keys = append(keys, k)
			return true
		}); err != nil {
			return err
		}
		for _, k := range keys {
			if _, err := tx.fs.tree.Delete(k); err != nil {
				return err
			}
		}
		// 半块的尾巴必须清零：否则"截短再伸长"会把截断前的旧内容重新露出来，
		// 这既是数据泄露（旧东西本该消失），也不符合 truncate 的语义。
		if rem := uint64(size) % ChunkSize; rem != 0 {
			last := uint64(size) / ChunkSize
			cur, ok, err := tx.readChunk(in.Ino, last)
			if err != nil {
				return err
			}
			if ok {
				for i := rem; i < ChunkSize; i++ {
					cur[i] = 0
				}
				if err := tx.writeChunk(in.Ino, last, cur); err != nil {
					return err
				}
			}
		}
	}
	in.Size = uint64(size)
	in.Mtime = now()
	in.Ctime = now()
	return tx.putInode(in)
}

// ReadAll 一次性读入内存的上限：超过就拒绝，避免按假 Size 预分配炸内存。
const readAllCap = 1 << 30

// ReadAll 读取整个文件。
func (fs *FS) ReadAll(path string) ([]byte, error) {
	tx := fs.BeginRead()
	in, err := tx.resolve(path)
	if err != nil {
		tx.Abort()
		return nil, err
	}
	if in.IsDir() {
		tx.Abort()
		return nil, ErrIsDir
	}
	if in.IsSymlink() {
		tx.Abort()
		return nil, ErrIsSymlink
	}
	// 不按 in.Size 一次性预分配：坏镜像里 inode 的 Size 可以被改成几个 GiB，
	// 先 make 就直接 OOM 了，读 extent 时再报错已经太晚。改成按 chunk 流式攒，
	// 攒到上限就拒绝——真实内容多少就读多少，不跟着假的 Size 走。
	if in.Size > readAllCap {
		tx.Abort()
		return nil, ErrTooBig
	}
	var buf bytes.Buffer
	buf.Grow(int(min(in.Size, 1<<20)))
	b := make([]byte, ChunkSize)
	var off int64
	for off < int64(in.Size) {
		n := int64(ChunkSize)
		if rem := int64(in.Size) - off; rem < n {
			n = rem
		}
		m, rerr := tx.ReadAt(in, off, b[:n])
		if m > 0 {
			buf.Write(b[:m])
			off += int64(m)
		}
		if rerr != nil && rerr != io.EOF {
			tx.Abort()
			return nil, rerr
		}
		if m == 0 {
			break
		}
	}
	tx.Abort() // 先放读锁，atime 写事务才能拿写锁
	fs.touchAtime(in.Ino)
	return buf.Bytes(), nil
}

// touchAtime 按 relatime 规则更新访问时间：只读卷不写；Atime 为零或早于 Mtime 才落盘，
// 避免每次读都开写事务。
func (fs *FS) touchAtime(ino uint64) {
	if fs.ro {
		return
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
	if err != nil {
		return
	}
	if in.Atime != 0 && in.Atime >= in.Mtime {
		return
	}
	in.Atime = now()
	_ = tx.putInode(in)
	_ = tx.Commit()
}

// WriteFile 覆盖写整个文件（一次事务、一次提交）。
func (fs *FS) WriteFile(path string, data []byte) error {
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
		return err
	}
	if in.IsDir() {
		return ErrIsDir
	}
	if err := tx.Truncate(in, 0); err != nil {
		return err
	}
	if _, err := tx.WriteAt(in, 0, data); err != nil {
		return err
	}
	return tx.Commit()
}

var _ = disk.ErrCorrupt
