package fs

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"mergexfs/internal/btree"
)

// 扩展属性外置存储
//
// 小属性直接内联在 inode 记录里（老版本也能读），大属性（macOS 资源分支常几十 KB 到几 MB）
// 拆成定长块，存成 TXattr 记录，inode 里只留 25 字节的"指针"：
//
//	"MXFX1" | xid u64 | size u64 | crc32c(name|xid|size) u32
//
// 为什么用"标记值"而不是改 inode 记录布局：老版本读到时只会看到一个 25 字节的怪值，
// 既不会解码失败，也不会把数据写坏；它再写回 inode 时标记原样保留，块仍然有效。
const (
	xattrChunkSize = 4000 // 每块有效负载，留出记录开销
	// MaxXattrSize 是单个扩展属性的上限。
	MaxXattrSize = 16 << 20

	xattrMarkerMagic = "MXFX1"
	xattrMarkerLen   = 5 + 8 + 8 + 4
)

func btreeXattrKey(xid, idx uint64) btree.Key {
	return btree.MakeKey(btree.TXattr, xid, idx)
}

func xattrMarkerCRC(name string, xid, size uint64) uint32 {
	h := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	h.Write([]byte(name))
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:8], xid)
	binary.BigEndian.PutUint64(b[8:16], size)
	h.Write(b[:])
	return h.Sum32()
}

func makeXattrMarker(name string, xid, size uint64) []byte {
	b := make([]byte, xattrMarkerLen)
	copy(b, xattrMarkerMagic)
	binary.BigEndian.PutUint64(b[5:13], xid)
	binary.BigEndian.PutUint64(b[13:21], size)
	binary.BigEndian.PutUint32(b[21:25], xattrMarkerCRC(name, xid, size))
	return b
}

func parseXattrMarker(name string, v []byte) (xid, size uint64, ok bool) {
	if len(v) != xattrMarkerLen || string(v[:5]) != xattrMarkerMagic {
		return 0, 0, false
	}
	xid = binary.BigEndian.Uint64(v[5:13])
	size = binary.BigEndian.Uint64(v[13:21])
	if binary.BigEndian.Uint32(v[21:25]) != xattrMarkerCRC(name, xid, size) {
		return 0, 0, false
	}
	return xid, size, true
}

// IsXattrBlob 供展示层判断"这个属性是不是外置的"（crc 校验需要属性名，这里只看外形）。
func IsXattrBlob(v []byte) (uint64, bool) {
	if len(v) != xattrMarkerLen || string(v[:5]) != xattrMarkerMagic {
		return 0, false
	}
	return binary.BigEndian.Uint64(v[13:21]), true
}

func xattrChunks(size uint64) int {
	return int((size + xattrChunkSize - 1) / xattrChunkSize)
}

func xattrChunkLen(size uint64, i int) int {
	off := uint64(i) * xattrChunkSize
	if off >= size {
		return 0
	}
	if rest := size - off; rest < xattrChunkSize {
		return int(rest)
	}
	return xattrChunkSize
}

// putXattrBlob 把值拆块写入树，返回要放进 inode 的标记值。
func (tx *Txn) putXattrBlob(name string, data []byte) ([]byte, error) {
	size := uint64(len(data))
	if size > MaxXattrSize {
		return nil, fmt.Errorf("扩展属性过大: %s 共 %s，单条上限 %s", name, fmtSize(int(size)), fmtSize(MaxXattrSize))
	}
	tx.fs.sup.NextIno++
	xid := tx.fs.sup.NextIno
	for i := 0; i < xattrChunks(size); i++ {
		off := i * xattrChunkSize
		n := xattrChunkLen(size, i)
		if err := tx.fs.tree.Put(btreeXattrKey(xid, uint64(i)), data[off:off+n]); err != nil {
			return nil, err
		}
	}
	return makeXattrMarker(name, xid, size), nil
}

// getXattrValue 返回属性的真实值（外置的按块拼回来）。
func (tx *Txn) getXattrValue(x Xattr) ([]byte, error) {
	xid, size, ok := parseXattrMarker(x.Name, x.Value)
	if !ok {
		return x.Value, nil
	}
	if size > MaxXattrSize {
		return nil, fmt.Errorf("%w: 扩展属性 %s 声明的大小 %d 超出上限，记录可能被篡改", ErrCorrupt, x.Name, size)
	}
	out := make([]byte, 0, size)
	for i := 0; i < xattrChunks(size); i++ {
		v, found, err := tx.fs.tree.Get(btreeXattrKey(xid, uint64(i)))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("%w: 扩展属性 %s 的第 %d/%d 块丢失", ErrCorrupt, x.Name, i+1, xattrChunks(size))
		}
		if want := xattrChunkLen(size, i); len(v) != want {
			return nil, fmt.Errorf("%w: 扩展属性 %s 的第 %d 块长度 %d，应为 %d", ErrCorrupt, x.Name, i+1, len(v), want)
		}
		out = append(out, v...)
	}
	return out, nil
}

// deleteXattrBlob 删掉外置值占用的块（内联值什么都不做）。
func (tx *Txn) deleteXattrBlob(x Xattr) error {
	xid, size, ok := parseXattrMarker(x.Name, x.Value)
	if !ok {
		return nil
	}
	for i := 0; i < xattrChunks(size); i++ {
		if _, err := tx.fs.tree.Delete(btreeXattrKey(xid, uint64(i))); err != nil {
			return err
		}
	}
	return nil
}

func (tx *Txn) deleteXattrsChunks(in *Inode) error {
	for _, x := range in.Xattrs {
		if err := tx.deleteXattrBlob(x); err != nil {
			return err
		}
	}
	return nil
}

func cloneXattrList(in []Xattr) []Xattr {
	out := make([]Xattr, len(in))
	for i, x := range in {
		out[i] = Xattr{Name: x.Name, Value: append([]byte(nil), x.Value...)}
	}
	return out
}

// setXattrCore 决定这条属性内联还是外置，并维护旧外置块的回收。
func (tx *Txn) setXattrCore(in *Inode, name string, value []byte) error {
	if len(value) > MaxXattrSize {
		return fmt.Errorf("扩展属性过大: %s 共 %s，单条上限 %s", name, fmtSize(len(value)), fmtSize(MaxXattrSize))
	}
	cand := cloneXattrList(in.Xattrs)
	var old Xattr
	hasOld := false
	replaced := false
	for i := range cand {
		if cand[i].Name == name {
			old, hasOld = cand[i], true
			cand[i].Value = append([]byte(nil), value...)
			replaced = true
			break
		}
	}
	if !replaced {
		cand = append(cand, Xattr{Name: name, Value: append([]byte(nil), value...)})
	}
	probe := *in
	probe.Xattrs = cand
	if len(probe.encode()) <= maxRecordValue {
		// 放得下就内联：老版本读到的就是真值，兼容性最好
		if hasOld {
			if err := tx.deleteXattrBlob(old); err != nil {
				return err
			}
		}
		in.Xattrs = cand
		return nil
	}
	marker, err := tx.putXattrBlob(name, value)
	if err != nil {
		return err
	}
	cand = cloneXattrList(in.Xattrs)
	for i := range cand {
		if cand[i].Name == name {
			cand[i].Value = marker
			replaced = true
			break
		}
	}
	if !replaced {
		cand = append(cand, Xattr{Name: name, Value: marker})
	}
	probe.Xattrs = cand
	if len(probe.encode()) > maxRecordValue {
		// 属性名太多太长，连标记都放不下：把刚写的块收回去
		_ = tx.deleteXattrBlob(Xattr{Name: name, Value: marker})
		return fmt.Errorf("扩展属性过多: 该文件已有 %d 条，inode 记录放不下新属性（上限 %s）", len(in.Xattrs), fmtSize(maxRecordValue))
	}
	if hasOld {
		if err := tx.deleteXattrBlob(old); err != nil {
			return err
		}
	}
	in.Xattrs = cand
	return nil
}

func (tx *Txn) removeXattrCore(in *Inode, name string) error {
	out := in.Xattrs[:0]
	for _, x := range in.Xattrs {
		if x.Name == name {
			if err := tx.deleteXattrBlob(x); err != nil {
				return err
			}
			continue
		}
		out = append(out, x)
	}
	in.Xattrs = out
	return nil
}

// cloneXattrs 为复制出的 inode 深拷贝属性：外置值会重新落一份块，
// 这样两个 inode 各删各的，不会互相带走对方的属性。
func (tx *Txn) cloneXattrs(in []Xattr) ([]Xattr, error) {
	tmp := &Inode{}
	for _, x := range in {
		v, err := tx.getXattrValue(x)
		if err != nil {
			return nil, err
		}
		if err := tx.setXattrCore(tmp, x.Name, v); err != nil {
			return nil, err
		}
	}
	return tmp.Xattrs, nil
}
