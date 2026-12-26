package fs

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"mergedrive/internal/btree"
	"mergedrive/internal/disk"
)

// FsckReport 是体检结果。
// physRef 是"某个物理块被哪个 inode 的哪一段引用"。
type physRef struct{ ino, chunk uint64 }

// badBlk 是一条读不出来的数据块记录。
type badBlk struct {
	ino, chunk uint64
	e          extent
	replica    int
	err        string
	msg        string // 写进 Errors 的那句话；修好之后要从 Errors 里摘掉
}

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
	// MetaMirrors 是这个卷的树节点镜像组数（每组 = 正本 + 镜像两块），
	// MirrorFixed 是这次体检现场补写好的组数。
	MetaMirrors int
	MirrorFixed int
	Errors      []string
	// Notes 记录"修好了但有代价"的事项：块级损坏只能整段丢弃，
	// 要把丢了哪一段说清楚，不能只报一句"已修复"。
	Notes    []string
	Repaired int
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
	//
	// 分两种口径：CRC 不过 = "写到一半掉电"的常态，已有数据是安全的，只算保护降级（Notes）；
	// 结构解不出来 = 真损坏，照样报错。
	if _, jerr := fs.readJournal(); jerr != nil {
		msg := fmt.Sprintf("事务日志损坏（%v），掉电后无法靠日志补齐；已有数据不受影响", jerr)
		if strings.Contains(jerr.Error(), "校验失败") {
			rep.Notes = append(rep.Notes, msg)
		} else {
			rep.Errors = append(rep.Errors, msg)
		}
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
		dir  string
		hash uint64 // 目录项的键里写的哈希，正常应等于 hashName(名字)
		e    DirEntry
	}
	var dirents []direntRec
	// 键里的哈希与名字对不上的目录项：文件就在盘上，但按名字永远查不到
	// （ls 看不见、打开报不存在，inode 又被当成"被引用"而不会被清）。
	type badHashRec struct {
		dir  uint64
		hash uint64
		e    DirEntry
	}
	var badHashes []badHashRec
	// 注意：数据块是可以被多个 inode 共用的——cp 走写时复制、去重也共享同一块，
	// 写的时候一律分配新块，所以"共用"本身不是错误（早期版本这里误报过，见 v0.1.17）。
	var chunksByIno = map[uint64][]uint64{}
	// 物理块 -> 引用它的 (inode, chunk)，用于"块坏了之后把所有指向它的映射一起清掉"
	physOwners := map[uint64][]physRef{}
	// 读不出来的块：单副本坏了 CDC/CRC 就是不可恢复，要么用副本覆盖，要么丢弃映射
	var badBlks []badBlk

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
				physOwners[e.Phys[i]] = append(physOwners[e.Phys[i]], physRef{ino: k.Ino(), chunk: k.Arg()})
			}
			for i := 0; i < int(e.Nrep) && i < 2; i++ {
				rep.DataBlocks++
				payload := make([]byte, 4048)
				if err := fs.dev.ReadBlock(e.Phys[i], payload); err != nil {
					msg := fmt.Sprintf("extent ino=%d chunk=%d 副本%d 读失败: %v", k.Ino(), k.Arg(), i, err)
					badBlks = append(badBlks, badBlk{ino: k.Ino(), chunk: k.Arg(), e: *e, replica: i, err: err.Error(), msg: msg})
					healed := false
					if repair && e.Nrep == 2 && i == 0 {
						if _, herr := tx.readBlockWithHeal(e, 0); herr == nil {
							rep.Repaired++
							rep.Notes = append(rep.Notes, fmt.Sprintf("extent ino=%d chunk=%d 主副本损坏，已用副本修复（数据无丢失）", k.Ino(), k.Arg()))
							healed = true
						}
					}
					if repair && !healed {
						// 救不回来的坏块登记进持久化坏块表，后续分配不再挑它。
						if merr := fs.markBadLocked(e.Phys[i]); merr == nil {
							rep.Notes = append(rep.Notes, fmt.Sprintf("块 %d 已登记为坏块，后续不再分配", e.Phys[i]))
						}
					}
					rep.Errors = append(rep.Errors, msg)
				}
			}
		case 0x03: // dirent
			es, err := decodeDirents(v)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %d 的目录块解码失败", k.Ino()))
				return true
			}
			for _, e := range es {
				dirents = append(dirents, direntRec{dir: fmt.Sprint(k.Ino()), hash: k.Arg(), e: e})
				refs[e.Ino]++
				if want := fs.nameKey(e.Name); want != k.Arg() {
					badHashes = append(badHashes, badHashRec{dir: k.Ino(), hash: k.Arg(), e: e})
				}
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

	// 目录项哈希错位：把这些项从旧键里摘出来，按名字重新挂到正确的键上。
	// 同一条键里可能还有正常的项（哈希碰撞），所以整条键删掉后逐个重挂。
	if len(badHashes) > 0 {
		fixedHash := map[[2]uint64]bool{}
		byKey := map[[2]uint64][]DirEntry{}
		for _, b := range badHashes {
			k2 := [2]uint64{b.dir, b.hash}
			if _, ok := byKey[k2]; !ok {
				if v, ok2, gerr := fs.tree.Get(btreeDirentKey(b.dir, b.hash)); ok2 && gerr == nil {
					if es, derr := decodeDirents(v); derr == nil {
						byKey[k2] = es
					}
				}
			}
		}
		for _, b := range badHashes {
			rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %d 里的 %q 键哈希与名字不符（按名字查不到这个文件）", b.dir, b.e.Name))
		}
		if repair {
			for k2, es := range byKey {
				if _, err := tx.fs.tree.Delete(btreeDirentKey(k2[0], k2[1])); err != nil {
					continue
				}
				okAll := true
				for _, e := range es {
					if err := tx.addDirent(k2[0], e); err != nil {
						okAll = false
					}
				}
				if okAll {
					rep.Repaired += len(es)
					rep.Notes = append(rep.Notes, fmt.Sprintf("目录 %d 的目录项已按名字重挂到正确的键上（%d 项）", k2[0], len(es)))
					fixedHash[[2]uint64{k2[0], k2[1]}] = true
				} else {
					rep.Errors = append(rep.Errors, fmt.Sprintf("目录 %d 的目录项重挂失败，可能有重名冲突", k2[0]))
				}
			}
			// 修好的不能再挂在 Errors 里（同样的道理：退出码必须能反映真实状态）
			if len(fixedHash) > 0 {
				kept := rep.Errors[:0]
				for _, e := range rep.Errors {
					drop := false
					for _, b := range badHashes {
						if fixedHash[[2]uint64{b.dir, b.hash}] &&
							strings.Contains(e, fmt.Sprintf("目录 %d 里的 %q", b.dir, b.e.Name)) {
							drop = true
							break
						}
					}
					if !drop {
						kept = append(kept, e)
					}
				}
				rep.Errors = kept
			}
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

	// 数据块损坏的修复：旧版本只报不修，坏块让整个文件永远读不出来。
	// 现在的口径：
	//   1) 有第二副本 → 用副本覆盖坏块（无数据丢失）；
	//   2) 没有副本 → 把指向这个物理块的所有 extent 映射删掉，
	//      这些区间变成空洞（读作零），文件其余部分照常可读。
	//      加密卷的块绑了块号 nonce，拷来拷去解不开，只能走第 2 条。
	if repair && len(badBlks) > 0 {
		handled := map[[2]uint64]bool{} // 同一条 extent 的两个副本都坏时只处理一次
		fixedMsgs := map[string]bool{}
		for _, b := range badBlks {
			key := [2]uint64{b.ino, b.chunk}
			if handled[key] {
				continue
			}
			handled[key] = true
			// 第 1 条路：双副本里还有一份能读，就用它覆盖坏块，数据零丢失
			if b.e.Nrep == 2 {
				if _, herr := tx.readBlockWithHeal(&b.e, 0); herr == nil {
					rep.Repaired++
					rep.Notes = append(rep.Notes, fmt.Sprintf("extent ino=%d chunk=%d 有一份副本损坏，已用另一份覆盖修复（数据无丢失）", b.ino, b.chunk))
					for _, bb := range badBlks {
						if bb.ino == b.ino && bb.chunk == b.chunk {
							fixedMsgs[bb.msg] = true
						}
					}
					continue
				}
			}
			// 第 2 条路：副本也没救（或本来单副本），把这条 extent 摘掉，
			// 该 chunk 变成空洞读作零，文件其余部分不受影响。
			// 去重/cp 共享同一物理块时会牵连别的文件，所以按"物理块 -> 引用"全摘。
			var physList []uint64
			for i := 0; i < int(b.e.Nrep) && i < 2; i++ {
				physList = append(physList, b.e.Phys[i])
			}
			dropped, affected := 0, ""
			seenRef := map[[2]uint64]bool{}
			for _, phys := range physList {
				for _, r := range physOwners[phys] {
					rk := [2]uint64{r.ino, r.chunk}
					if seenRef[rk] {
						continue
					}
					seenRef[rk] = true
					if _, err := tx.fs.tree.Delete(btreeExtentKey(r.ino, r.chunk)); err == nil {
						dropped++
						if affected == "" {
							affected = describeRefs([]physRef{r}, 1)
						}
					}
				}
			}
			if dropped == 0 {
				rep.Errors = append(rep.Errors, fmt.Sprintf("extent ino=%d chunk=%d 损坏且无法从元数据里摘除，未能修复（%s）", b.ino, b.chunk, b.err))
				continue
			}
			rep.Repaired++
			rep.Notes = append(rep.Notes, fmt.Sprintf("extent ino=%d chunk=%d 的 %d 份副本都无法恢复，已摘除 %d 处块映射（%s）；这些 %d 字节区间现在读作零，文件其余内容不受影响",
				b.ino, b.chunk, len(physList), dropped, affected, ChunkSize))
			for _, bb := range badBlks {
				if bb.ino == b.ino && bb.chunk == b.chunk {
					fixedMsgs[bb.msg] = true
				}
			}
		}
		// 修好的项不能继续挂在 Errors 里：否则 fsck 一边说"已修复"一边退非 0，
		// 脚本里根本分不清是"修完了"还是"还有救不回来的"。
		if len(fixedMsgs) > 0 {
			kept := rep.Errors[:0]
			for _, e := range rep.Errors {
				if !fixedMsgs[e] {
					kept = append(kept, e)
				}
			}
			rep.Errors = kept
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

	// 树节点镜像：正本/镜像必须都在、且内容一致。
	// 这一项必须在别的检查之后做：前面的读会走自愈路径，把"镜像坏了"悄悄修好却没人记账。
	fs.checkMirrors(rep, repair)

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

// describeRefs 把引用清单压成一行可读文本（最多 head 条，其余写"等 N 处"）。
func describeRefs(refs []physRef, head int) string {
	var b strings.Builder
	for i, r := range refs {
		if i >= head {
			fmt.Fprintf(&b, " 等 %d 处", len(refs))
			break
		}
		if i > 0 {
			b.WriteString("、")
		}
		fmt.Fprintf(&b, "ino=%d chunk=%d", r.ino, r.chunk)
	}
	return b.String()
}

// checkMirrors 逐组核对树节点镜像（只在启用树节点镜像的卷上有意义）。
func (fs *FS) checkMirrors(rep *FsckReport, repair bool) {
	if !fs.metaMirror() {
		return
	}
	roots := []uint64{fs.sup.RootPtr}
	lo := btree.MakeKey(btree.TSnap, 0, 0)
	hi := btree.MakeKey(btree.TSnap+1, 0, 0)
	var snapRoots []uint64
	if err := fs.tree.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		if s, err := decodeSnapshot(k.Ino(), v); err == nil {
			snapRoots = append(snapRoots, s.Root)
		}
		return true
	}); err == nil {
		roots = append(roots, snapRoots...)
	}
	seen := map[uint64]bool{}
	var bad, fixedMsgs []string
	for _, r := range roots {
		if r == 0 {
			continue
		}
		tr, err := btree.Open(fs, r)
		if err != nil {
			continue // 打不开的树已经在别处报过
		}
		tr.WalkNodes(func(n btree.RunNode) {
			ptr := n.Ptr
			if ptr%2 != 0 || ptr+1 >= fs.sup.TotalBlocks || seen[ptr] {
				return
			}
			seen[ptr] = true
			rep.MetaMirrors++
			a := make([]byte, disk.PayloadSize)
			bb := make([]byte, disk.PayloadSize)
			e1 := fs.dev.ReadBlock(ptr, a)
			e2 := fs.dev.ReadBlock(ptr+1, bb)
			switch {
			case e1 == nil && e2 == nil && bytes.Equal(a, bb):
				return
			case e1 == nil && e2 != nil:
				msg := fmt.Sprintf("树节点 %d 的镜像 %d 读不出来（%v），正本完好", ptr, ptr+1, e2)
				if repair {
					if err := fs.dev.WriteBlock(ptr+1, a); err == nil {
						rep.MirrorFixed++
						fixedMsgs = append(fixedMsgs, msg)
						return
					}
				}
				bad = append(bad, msg)
			case e1 != nil && e2 == nil:
				msg := fmt.Sprintf("树节点 %d 正本读不出来（%v），已用镜像 %d 补回", ptr, e1, ptr+1)
				if repair {
					if err := fs.dev.WriteBlock(ptr, bb); err == nil {
						rep.MirrorFixed++
						fixedMsgs = append(fixedMsgs, msg)
						return
					}
				}
				bad = append(bad, msg)
			case e1 == nil && e2 == nil:
				// 两边都能读但内容不同：以正本为准重写镜像，并如实记一笔。
				msg := fmt.Sprintf("树节点 %d 正本与镜像 %d 内容不一致", ptr, ptr+1)
				if repair {
					if err := fs.dev.WriteBlock(ptr+1, a); err == nil {
						rep.MirrorFixed++
						fixedMsgs = append(fixedMsgs, msg)
						return
					}
				}
				bad = append(bad, msg)
			default:
				bad = append(bad, fmt.Sprintf("树节点 %d 正本与镜像 %d 都读不出来", ptr, ptr+1))
			}
		})
	}
	for _, m := range bad {
		rep.Errors = append(rep.Errors, m)
	}
	if repair && rep.MirrorFixed > 0 {
		rep.Repaired += rep.MirrorFixed
		if err := fs.dev.Sync(); err == nil {
			rep.Notes = append(rep.Notes, fmt.Sprintf("补写/校正了 %d 组树节点镜像", rep.MirrorFixed))
		}
	}
	_ = fixedMsgs
}
