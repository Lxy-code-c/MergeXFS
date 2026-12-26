package fs

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"

	"mergedrive/internal/btree"
)

// Snapshot 是某一时刻的只读视图（O(1) 创建，共享数据块）。
type Snapshot struct {
	ID   uint64
	Name string
	Gen  uint64
	Root uint64
	Time int64
}

func (s *Snapshot) encode() []byte {
	b := make([]byte, 2+len(s.Name)+8+8+8)
	binary.BigEndian.PutUint16(b[0:2], uint16(len(s.Name)))
	copy(b[2:], s.Name)
	off := 2 + len(s.Name)
	binary.BigEndian.PutUint64(b[off:off+8], s.Gen)
	binary.BigEndian.PutUint64(b[off+8:off+16], s.Root)
	binary.BigEndian.PutUint64(b[off+16:off+24], uint64(s.Time))
	return b
}

func decodeSnapshot(id uint64, b []byte) (*Snapshot, error) {
	if len(b) < 10 {
		return nil, ErrCorrupt
	}
	nl := int(binary.BigEndian.Uint16(b[0:2]))
	if 2+nl+24 > len(b) {
		return nil, ErrCorrupt
	}
	s := &Snapshot{ID: id, Name: string(b[2 : 2+nl])}
	off := 2 + nl
	s.Gen = binary.BigEndian.Uint64(b[off : off+8])
	s.Root = binary.BigEndian.Uint64(b[off+8 : off+16])
	s.Time = int64(binary.BigEndian.Uint64(b[off+16 : off+24]))
	return s, nil
}

func (tx *Txn) snapshots() ([]*Snapshot, error) {
	var out []*Snapshot
	lo := btree.MakeKey(btree.TSnap, 0, 0)
	hi := btree.MakeKey(btree.TSnap+1, 0, 0)
	err := tx.fs.tree.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		s, err := decodeSnapshot(k.Ino(), v)
		if err != nil {
			return false
		}
		out = append(out, s)
		return true
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Snapshot 创建快照。
func (fs *FS) Snapshot(name string) (*Snapshot, error) {
	if name == "" {
		name = fmt.Sprintf("snap-%d", fs.sup.SnapSeq+1)
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	fs.sup.SnapSeq++
	s := &Snapshot{
		ID:   fs.sup.SnapSeq,
		Name: name,
		Gen:  fs.sup.Gen,
		Root: fs.sup.RootPtr,
		Time: now(),
	}
	if err := fs.tree.Put(btreeSnapKey(s.ID), s.encode()); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s, nil
}

// Snapshots 列出快照。
func (fs *FS) Snapshots() ([]*Snapshot, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	return tx.snapshots()
}

// collectExtentBlocks 把一棵树里所有 extent 引用的去重物理块收进 set。
func collectExtentBlocks(tr *btree.Tree, set map[uint64]bool) error {
	return tr.ScanAll(func(k btree.Key, v []byte) bool {
		if k.Type() != btree.TExtent {
			return true
		}
		e, err := decodeExtent(v)
		if err != nil {
			return true
		}
		for i := 0; i < int(e.Nrep) && i < 2; i++ {
			if e.Phys[i] != 0 {
				set[e.Phys[i]] = true
			}
		}
		return true
	})
}

// SnapshotUsage 统计快照占用：total 是快照树引用的去重数据块，
// unique 是其中当前树已不再引用、被这份快照单独保住的块（删掉快照后 GC 才能收回）。
func (fs *FS) SnapshotUsage(id uint64) (total, unique uint64, err error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	snaps, err := tx.snapshots()
	if err != nil {
		return 0, 0, err
	}
	var target *Snapshot
	for _, s := range snaps {
		if s.ID == id {
			target = s
			break
		}
	}
	if target == nil {
		return 0, 0, fmt.Errorf("快照 #%d 不存在（用 mdrive snap <镜像> list 看现有编号）", id)
	}
	snapTree, err := btree.Open(fs, target.Root)
	if err != nil {
		return 0, 0, err
	}
	snapSet := map[uint64]bool{}
	if err := collectExtentBlocks(snapTree, snapSet); err != nil {
		return 0, 0, err
	}
	curSet := map[uint64]bool{}
	if err := collectExtentBlocks(fs.tree, curSet); err != nil {
		return 0, 0, err
	}
	total = uint64(len(snapSet))
	for b := range snapSet {
		if !curSet[b] {
			unique++
		}
	}
	return total, unique, nil
}

// DeleteSnapshot 删除快照（空间在 GC 后回收）。
func (fs *FS) DeleteSnapshot(id uint64) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	if _, ok, err := fs.tree.Get(btreeSnapKey(id)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("快照 #%d 不存在（用 mdrive snap <镜像> list 看现有编号）", id)
	}
	if _, err := fs.tree.Delete(btreeSnapKey(id)); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteSnapshotKeep 只保留最新 keep 个快照，删除更早的；返回删掉的编号。
func (fs *FS) DeleteSnapshotKeep(keep int) ([]uint64, error) {
	if keep < 0 {
		return nil, ErrInvalid
	}
	snaps, err := fs.Snapshots()
	if err != nil {
		return nil, err
	}
	var removed []uint64
	if len(snaps) <= keep {
		return removed, nil
	}
	for _, s := range snaps[:len(snaps)-keep] {
		if err := fs.DeleteSnapshot(s.ID); err != nil {
			return removed, err
		}
		removed = append(removed, s.ID)
	}
	return removed, nil
}

// Rollback 回滚到指定快照。
func (fs *FS) Rollback(id uint64) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	snaps, err := tx.snapshots()
	if err != nil {
		return err
	}
	var target *Snapshot
	for _, s := range snaps {
		if s.ID == id {
			target = s
		}
	}
	if target == nil {
		var ids []string
		for _, s := range snaps {
			ids = append(ids, fmt.Sprintf("#%d %s", s.ID, s.Name))
		}
		if len(ids) == 0 {
			return fmt.Errorf("快照 #%d 不存在（这个卷还没有任何快照，用 mdrive snap <镜像> create 名称 建一个）", id)
		}
		return fmt.Errorf("快照 #%d 不存在；现有快照: %s", id, strings.Join(ids, "、"))
	}
	// 回滚前先把"当前的快照表"记下来：回滚只该还原文件，不该还原快照账本。
	keep := make(map[uint64]*Snapshot, len(snaps))
	for _, s := range snaps {
		keep[s.ID] = s
	}
	if err := fs.tree.SetRoot(target.Root); err != nil {
		return err
	}
	// 目标快照的树里带着"当时那一份快照表"。被删掉的快照会因此复活——
	// 活过来的记录指向已经回收的块，读出来是别的文件的内容，而 fsck 还是"健康"。
	// 所以：恢复后树里有、当前表里没有的快照记录一律删掉，再把当前表逐条写回。
	stale, err := snapshotIDs(fs.tree)
	if err != nil {
		return err
	}
	for _, id := range stale {
		if _, ok := keep[id]; ok {
			continue
		}
		if _, err := fs.tree.Delete(btreeSnapKey(id)); err != nil {
			return err
		}
	}
	for _, s := range snaps {
		if err := fs.tree.Put(btreeSnapKey(s.ID), s.encode()); err != nil {
			return err
		}
	}
	// SnapSeq 只增不减：删掉的编号不能回收再用，否则旧记录会指向新快照。
	for _, s := range snaps {
		if s.ID > fs.sup.SnapSeq {
			fs.sup.SnapSeq = s.ID
		}
	}
	return tx.Commit()
}

// snapshotIDs 列出树里现有的快照编号（升序）。
func snapshotIDs(t *btree.Tree) ([]uint64, error) {
	var ids []uint64
	lo := btree.MakeKey(btree.TSnap, 0, 0)
	hi := btree.MakeKey(btree.TSnap+1, 0, 0)
	err := t.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		ids = append(ids, k.Ino())
		return true
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}
