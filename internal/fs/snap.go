package fs

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"

	"mergexfs/internal/btree"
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
		return fmt.Errorf("快照 #%d 不存在（用 mxfs snap <镜像> list 看现有编号）", id)
	}
	if _, err := fs.tree.Delete(btreeSnapKey(id)); err != nil {
		return err
	}
	return tx.Commit()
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
			return fmt.Errorf("快照 #%d 不存在（这个卷还没有任何快照，用 mxfs snap <镜像> create 名称 建一个）", id)
		}
		return fmt.Errorf("快照 #%d 不存在；现有快照: %s", id, strings.Join(ids, "、"))
	}
	if err := fs.tree.SetRoot(target.Root); err != nil {
		return err
	}
	// 回滚后保留全部快照记录（可再次切回更早/更新的快照）
	maxID := fs.sup.SnapSeq
	for _, s := range snaps {
		if s.ID > maxID {
			maxID = s.ID
		}
		if err := fs.tree.Put(btreeSnapKey(s.ID), s.encode()); err != nil {
			return err
		}
	}
	fs.sup.SnapSeq = maxID
	return tx.Commit()
}
