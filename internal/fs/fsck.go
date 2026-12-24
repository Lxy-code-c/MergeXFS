package fs

import (
	"fmt"
	"sort"
	"strings"

	"mergexfs/internal/btree"
	"mergexfs/internal/disk"
)

// FsckReport 是体检结果。
type FsckReport struct {
	Gen         uint64
	Depth       int
	Keys        int
	Inodes      int
	Extents     int
	DataBlocks  int
	XattrChunks int
	Dirs        int
	Symlinks    int
	Snapshots   int
	Errors      []string
	Repaired    int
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
	// 注意：数据块是可以被多个 inode 共用的——cp 走写时复制、去重也共享同一块，
	// 写的时候一律分配新块，所以"共用"本身不是错误（早期版本这里误报过，见 v0.1.17）。
	var chunksByIno = map[uint64][]uint64{}

	type staleExtent struct {
		ino, chunk uint64
		size       uint64
	}
	var staleExtents []staleExtent

	chunkSeen := map[uint64]map[uint64]int{}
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
			chunksByIno[k.Ino()] = append(chunksByIno[k.Ino()], k.Arg())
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
		case 0x05: // 外置扩展属性分块
			rep.XattrChunks++
			if chunkSeen == nil {
				chunkSeen = map[uint64]map[uint64]int{}
			}
			m := chunkSeen[k.Ino()]
			if m == nil {
				m = map[uint64]int{}
				chunkSeen[k.Ino()] = m
			}
			m[k.Arg()] = len(v)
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

	// 名字本身必须能在任何系统上安全出现：空名、"."/".."/带路径分隔符的名字
	// 都是构造/损坏镜像的产物，导出时只能跳过，留着就是一颗定时炸弹。
	for _, d := range dirents {
		bad := d.e.Name == "" || d.e.Name == "." || d.e.Name == ".." ||
			strings.ContainsAny(d.e.Name, "/\x00") || len(d.e.Name) > MaxNameLen
		if !bad {
			continue
		}
		rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %s 里有非法名字 %q（空名 / . / .. / 带分隔符 / 超长）", d.dir, d.e.Name))
		if repair {
			if err := tx.removeDirent(parseU64(d.dir), d.e.Name); err == nil {
				rep.Repaired++
			}
		}
	}

	// 不区分大小写的卷上，同一目录里不允许两个名字折叠后相同——
	// 那正是 exFAT/APFS 卷在两套系统之间来回插之后"同一份文件长两个"的源头。
	if fs.casefold() {
		seen := map[string]map[string]string{}
		for _, d := range dirents {
			m := seen[d.dir]
			if m == nil {
				m = map[string]string{}
				seen[d.dir] = m
			}
			f := foldName(d.e.Name)
			if prev, ok := m[f]; ok && prev != d.e.Name {
				rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %s 里 %q 与 %q 折叠后同名（本卷不区分大小写，二者应只有一个）", d.dir, prev, d.e.Name))
				continue
			}
			m[f] = d.e.Name
		}
	}

	// extent 的块号必须在文件长度之内：超出 EOF 的块只会白占空间，
	// 而且会让"读文件"和"df"对不上（多见于中断的截短/追加）。
	for ino, chunks := range chunksByIno {
		in := inodeObjs[ino]
		if in == nil {
			continue
		}
		for _, chunk := range chunks {
			if chunk*ChunkSize >= in.Size {
				staleExtents = append(staleExtents, staleExtent{ino: ino, chunk: chunk, size: in.Size})
			}
		}
	}
	for _, st := range staleExtents {
		rep.Errors = append(rep.Errors, fmt.Sprintf("inode %d 的第 %d 块在文件末尾之外（文件 %d 字节），占着空间却读不到",
			st.ino, st.chunk, st.size))
		if repair {
			if _, err := tx.fs.tree.Delete(btreeExtentKey(st.ino, st.chunk)); err == nil {
				rep.Repaired++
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

	// 外置扩展属性：块必须齐全、长度必须对得上；找不到块的属性只能丢，但要说清楚
	blobRefs := map[uint64]bool{}
	var inodeOrder []uint64
	for ino := range inodeObjs {
		inodeOrder = append(inodeOrder, ino)
	}
	sort.Slice(inodeOrder, func(i, j int) bool { return inodeOrder[i] < inodeOrder[j] })
	for _, ino := range inodeOrder {
		in := inodeObjs[ino]
		if removed[ino] {
			continue
		}
		for _, x := range in.Xattrs {
			xid, size, ok := parseXattrMarker(x.Name, x.Value)
			if !ok {
				continue
			}
			blobRefs[xid] = true
			bad := ""
			if size > MaxXattrSize {
				bad = fmt.Sprintf("声明大小 %s 超过上限", fmtSize(int(size)))
			}
			for i := 0; bad == "" && i < xattrChunks(size); i++ {
				l, exists := chunkSeen[xid][uint64(i)]
				if !exists {
					bad = fmt.Sprintf("第 %d/%d 块丢失", i+1, xattrChunks(size))
					break
				}
				if want := xattrChunkLen(size, i); l != want {
					bad = fmt.Sprintf("第 %d 块长度 %d，应为 %d", i+1, l, want)
				}
			}
			if bad == "" {
				continue
			}
			rep.Errors = append(rep.Errors, fmt.Sprintf("inode %d 的扩展属性 %s 损坏：%s", ino, x.Name, bad))
			if repair {
				in.Xattrs = removeXattrByName(in.Xattrs, x.Name)
				if err := tx.putInode(in); err == nil {
					for i := 0; i < xattrChunks(size); i++ {
						tx.fs.tree.Delete(btreeXattrKey(xid, uint64(i)))
					}
					rep.Repaired++
				} else {
					rep.Errors = append(rep.Errors, fmt.Sprintf("修复 inode %d 属性 %s 失败：%v", ino, x.Name, err))
				}
			}
		}
	}

	// 反向：没有任何 inode 引用的分块就是垃圾（外置属性被覆盖/删除时理应一起删掉）
	var orphanXids []uint64
	for xid := range chunkSeen {
		if !blobRefs[xid] {
			orphanXids = append(orphanXids, xid)
		}
	}
	sort.Slice(orphanXids, func(i, j int) bool { return orphanXids[i] < orphanXids[j] })
	for _, xid := range orphanXids {
		rep.Errors = append(rep.Errors, fmt.Sprintf("孤儿扩展属性块组 xid=%d（无 inode 引用）", xid))
		if repair {
			for idx := range chunkSeen[xid] {
				if _, err := tx.fs.tree.Delete(btreeXattrKey(xid, idx)); err == nil {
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

func removeXattrByName(xs []Xattr, name string) []Xattr {
	out := xs[:0]
	for _, x := range xs {
		if x.Name != name {
			out = append(out, x)
		}
	}
	return out
}

func parseU64(s string) uint64 {
	var v uint64
	fmt.Sscan(s, &v)
	return v
}
