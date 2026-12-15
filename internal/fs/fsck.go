package fs

import (
	"fmt"
	"sort"

	"mergexfs/internal/btree"
	"mergexfs/internal/disk"
)

// FsckReport 是体检结果。
type FsckReport struct {
	Gen        uint64
	Depth      int
	Keys       int
	Inodes     int
	Extents    int
	DataBlocks int
	Dirs       int
	Symlinks   int
	Snapshots  int
	Errors     []string
	Repaired   int
}

func (r *FsckReport) OK() bool { return len(r.Errors) == 0 }

// Fsck 校验整卷：结构、校验和、目录项指向、副本自愈。
func (fs *FS) Fsck(repair bool) (*FsckReport, error) {
	var tx *Txn
	if repair {
		tx = fs.Begin()
	} else {
		tx = fs.BeginRead()
	}
	defer tx.Abort()

	rep := &FsckReport{Gen: fs.sup.Gen, Depth: fs.tree.Depth()}
	// 事务日志：有记录就必须能通过校验。坏日志不影响已有数据，但会让"掉电补齐"失效。
	if _, jerr := fs.readJournal(); jerr != nil {
		rep.Errors = append(rep.Errors, fmt.Sprintf("事务日志不可用（%v），掉电后无法靠日志补齐", jerr))
		if repair {
			if err := fs.dev.WriteRaw(Reserved, make([]byte, disk.BlockSize)); err == nil {
				rep.Repaired++
			}
		}
	}
	inodes := map[uint64]bool{}
	inodeObjs := map[uint64]*Inode{}
	refs := map[uint64]int{}
	extentIno := map[uint64]int{}
	type direntRec struct {
		dir string
		e   DirEntry
	}
	var dirents []direntRec

	var scanErr error
	err := fs.tree.ScanAll(func(k btree.Key, v []byte) bool {
		rep.Keys++
		switch k.Type() {
		case 0x01: // inode
			in, err := decodeInode(k.Ino(), v)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("inode %d 解码失败: %v", k.Ino(), err))
				return true
			}
			inodes[in.Ino] = true
			inodeObjs[in.Ino] = in
			rep.Inodes++
			if in.IsDir() {
				rep.Dirs++
			} else if in.Type() == TypeSymlink {
				rep.Symlinks++
			}
		case 0x02: // extent
			e, err := decodeExtent(v)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("extent ino=%d chunk=%d 解码失败", k.Ino(), k.Arg()))
				return true
			}
			rep.Extents++
			extentIno[k.Ino()]++
			for i := 0; i < int(e.Nrep) && i < 2; i++ {
				rep.DataBlocks++
				payload := make([]byte, 4048)
				if err := fs.dev.ReadBlock(e.Phys[i], payload); err != nil {
					if repair && e.Nrep == 2 && i == 0 {
						if _, herr := tx.readBlockWithHeal(e, 0); herr == nil {
							rep.Repaired++
							rep.Errors = append(rep.Errors, fmt.Sprintf("extent ino=%d chunk=%d 主副本损坏，已用副本修复", k.Ino(), k.Arg()))
							continue
						}
					}
					rep.Errors = append(rep.Errors, fmt.Sprintf("extent ino=%d chunk=%d 副本%d 读失败: %v", k.Ino(), k.Arg(), i, err))
				}
			}
		case 0x03: // dirent
			es, err := decodeDirents(v)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %d 的目录块解码失败", k.Ino()))
				return true
			}
			for _, e := range es {
				dirents = append(dirents, direntRec{dir: fmt.Sprint(k.Ino()), e: e})
				refs[e.Ino]++
			}
		case 0x06:
			rep.Snapshots++
		}
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("遍历元数据失败: %w", err)
	}
	if scanErr != nil {
		return nil, scanErr
	}

	// 目录项必须指向存在的 inode
	for _, d := range dirents {
		if !inodes[d.e.Ino] {
			rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %s 中的 %q 指向不存在的 inode %d", d.dir, d.e.Name, d.e.Ino))
			if repair {
				if err := tx.removeDirent(parseU64(d.dir), d.e.Name); err == nil {
					rep.Repaired++
				}
			}
		}
	}

	// 反向检查：除根之外，没有被任何目录项引用的 inode 就是孤儿（占着 inode 号和数据块）
	orphans := make([]uint64, 0)
	for ino := range inodes {
		if ino == 1 || refs[ino] > 0 {
			continue
		}
		orphans = append(orphans, ino)
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i] < orphans[j] })
	removed := map[uint64]bool{}
	for _, ino := range orphans {
		in := inodeObjs[ino]
		kind := "文件"
		if in != nil && in.IsDir() {
			kind = "目录"
		}
		rep.Errors = append(rep.Errors, fmt.Sprintf("孤儿%s inode %d（无目录项引用）", kind, ino))
		if repair && in != nil {
			if err := tx.deleteInodeForce(in); err == nil {
				rep.Repaired++
				removed[ino] = true
			}
		}
	}

	// 链接数对不上：普通文件的 nlink 必须等于目录项引用次数
	for ino, in := range inodeObjs {
		if ino == 1 || in.IsDir() || removed[ino] || refs[ino] == 0 {
			continue
		}
		if want := uint32(refs[ino]); want != in.Nlink {
			rep.Errors = append(rep.Errors, fmt.Sprintf("inode %d 链接数 %d，实际被引用 %d 次", ino, in.Nlink, want))
			if repair {
				in.Nlink = want
				if err := tx.putInode(in); err == nil {
					rep.Repaired++
				}
			}
		}
	}

	if repair && rep.Repaired > 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	sort.Strings(rep.Errors)
	return rep, nil
}

func parseU64(s string) uint64 {
	var v uint64
	fmt.Sscan(s, &v)
	return v
}
