package fs

import (
	"fmt"

	"mergedrive/internal/btree"
)

// roots 返回所有需要保持可达的树根：当前根 + 所有快照根。
func (tx *Txn) roots() ([]uint64, error) {
	roots := []uint64{tx.fs.sup.RootPtr}
	snaps, err := tx.snapshots()
	if err != nil {
		return nil, err
	}
	for _, s := range snaps {
		roots = append(roots, s.Root)
	}
	return roots, nil
}

// markTree 把一棵树的所有节点块与数据块标记进 bs。
func (fs *FS) markTree(root uint64, bs *bitset, stats *gcStats) error {
	if root == 0 {
		return nil
	}
	tr, err := btree.Open(fs, root)
	if err != nil {
		return fmt.Errorf("打开树 %d: %w", root, err)
	}
	if err := tr.WalkNodes(func(n btree.RunNode) {
		if n.Ptr < bsLen(bs) {
			if !bs.test(n.Ptr) {
				bs.set(n.Ptr)
			}
			// 树节点是有镜像的：漏标镜像块会被当成垃圾回收掉，
			// 之后正本一坏就找不到替身了。
			if fs.metaMirror() && n.Ptr%2 == 0 && n.Ptr+1 < bsLen(bs) {
				bs.set(n.Ptr + 1)
			}
			if stats != nil {
				stats.Nodes++
			}
		}
	}); err != nil {
		return err
	}
	return tr.Scan(btree.MakeKey(btree.TExtent, 0, 0), nil, func(k btree.Key, v []byte) bool {
		if k.Type() != btree.TExtent {
			return true
		}
		e, err := decodeExtent(v)
		if err != nil {
			return false
		}
		for i := 0; i < int(e.Nrep) && i < 2; i++ {
			if e.Phys[i] != 0 && e.Phys[i] < bsLen(bs) {
				bs.set(e.Phys[i])
			}
		}
		if stats != nil {
			stats.Extents++
		}
		return true
	})
}

func bsLen(b *bitset) uint64 { return uint64(len(b.w))*64 - 1 }

type gcStats struct {
	Nodes   int
	Extents int
}

// markReachable 重建"已用块"位图（挂载时调用，等效一次完整 GC）。
func (fs *FS) markReachable() error {
	bs := newBitset(fs.dev.NumBlocks())
	for b := uint64(0); b < DataStart; b++ {
		bs.set(b)
	}
	roots := []uint64{fs.sup.RootPtr}
	// 快照记录本身在活动树里，先扫出来
	var snaps []*Snapshot
	lo := btree.MakeKey(btree.TSnap, 0, 0)
	hi := btree.MakeKey(btree.TSnap+1, 0, 0)
	if err := fs.tree.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		if s, err := decodeSnapshot(k.Ino(), v); err == nil {
			snaps = append(snaps, s)
		}
		return true
	}); err != nil {
		return err
	}
	for _, s := range snaps {
		roots = append(roots, s.Root)
	}
	for _, r := range roots {
		if err := fs.markTree(r, bs, nil); err != nil {
			return err
		}
	}
	// 去重索引指向的块如果是活块，本来就被 extent 标记；孤立的由 GC 剪枝
	fs.used = bs
	return nil
}

// GC 基于可达性回收垃圾块，并剪掉失效的去重索引。
func (fs *FS) GC() (freed uint64, err error) {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	before := fs.used.count()
	bs := newBitset(fs.dev.NumBlocks())
	for b := uint64(0); b < DataStart; b++ {
		bs.set(b)
	}
	roots, err := tx.roots()
	if err != nil {
		return 0, err
	}
	for _, r := range roots {
		if err := fs.markTree(r, bs, nil); err != nil {
			return 0, err
		}
	}
	// 活跃的定格读取器钉住的块不能回收：它们已经不在树里，但正在被下载。
	fs.markPinned(bs)
	fs.used = bs // 先切换，后续分配记到新位图
	// 剪枝：去重索引里指向死块的条目
	var deadKeys []btree.Key
	dlo := btree.MakeKey(btree.TDedup, 0, 0)
	dhi := btree.MakeKey(btree.TDedup+1, 0, 0)
	if err := fs.tree.Scan(dlo, &dhi, func(k btree.Key, v []byte) bool {
		if e, err := decodeExtent(v); err == nil {
			if !bs.test(e.Phys[0]) {
				deadKeys = append(deadKeys, k)
			}
		}
		return true
	}); err != nil {
		return 0, err
	}
	for _, k := range deadKeys {
		if _, err := fs.tree.Delete(k); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	fs.rebuildFree()
	after := fs.used.count()
	if before > after {
		freed = before - after
	}
	return freed, nil
}
