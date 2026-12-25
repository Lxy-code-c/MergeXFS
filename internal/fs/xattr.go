package fs

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"sort"

	"mergedrive/internal/btree"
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
	for i := range cand {
		if cand[i].Name == name {
			old, hasOld = cand[i], true
			cand[i].Value = append([]byte(nil), value...)
			break
		}
	}
	if !hasOld {
		cand = append(cand, Xattr{Name: name, Value: append([]byte(nil), value...)})
	}
	probe := *in
	probe.Xattrs = cand
	if len(probe.encode()) > maxRecordValue {
		// inode 里放不下：把属性按"大的先走"逐条转成外置块，直到整体装得下。
		// 只把当前这一条外置是不够的——属性条数一多（macOS 的 com.apple.* 一大把、
		// 备份工具还会塞 user.* 元数据），剩下的内联值依然撑爆 inode。
		spilled, err := tx.spillUntilFits(&probe, cand)
		if err != nil {
			return err
		}
		if len(probe.encode()) > maxRecordValue {
			// 连"名字 + 25 字节标记"都放不下：收回刚写的块，明确报错
			tx.releaseBlobs(cand, spilled)
			return fmt.Errorf("扩展属性过多: 该文件已有 %d 条，连外置标记都放不下（上限 %s）", len(cand), fmtSize(maxRecordValue))
		}
	}
	if hasOld {
		// 旧值如果原来是外置块，现在要么被新值取代、要么已经转成新块，都该回收
		if err := tx.deleteXattrBlob(old); err != nil {
			return err
		}
	}
	in.Xattrs = cand
	return nil
}

// spillUntilFits 依次把最大的内联值转成外置标记，直到 inode 记录放得下。
// 返回本次新写出的属性下标，供失败回滚。
func (tx *Txn) spillUntilFits(probe *Inode, cand []Xattr) ([]int, error) {
	fits := func() bool {
		probe.Xattrs = cand
		return len(probe.encode()) <= maxRecordValue
	}
	if fits() {
		return nil, nil
	}
	order := make([]int, 0, len(cand))
	for i := range cand {
		order = append(order, i)
	}
	sort.SliceStable(order, func(a, b int) bool { return len(cand[order[a]].Value) > len(cand[order[b]].Value) })
	var spilled []int
	for _, i := range order {
		if fits() {
			break
		}
		if _, _, isBlob := parseXattrMarker(cand[i].Name, cand[i].Value); isBlob {
			continue // 已经是外置标记，再外置没有意义
		}
		if len(cand[i].Value) == 0 {
			continue
		}
		marker, err := tx.putXattrBlob(cand[i].Name, cand[i].Value)
		if err != nil {
			tx.releaseBlobs(cand, spilled)
			return nil, err
		}
		cand[i].Value = marker
		spilled = append(spilled, i)
	}
	probe.Xattrs = cand
	return spilled, nil
}

// releaseBlobs 回收刚写出但最终没用上的外置块。
func (tx *Txn) releaseBlobs(cand []Xattr, idx []int) {
	for _, i := range idx {
		_ = tx.deleteXattrBlob(cand[i])
	}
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
