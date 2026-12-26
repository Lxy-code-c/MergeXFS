package fs

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"mergedrive/internal/btree"
	"mergedrive/internal/disk"
)

// FS 是一个已挂载（已打开）的 MergeDrive 实例。
type FS struct {
	dev    disk.BlockIO
	sealer *disk.Sealer
	vkey   []byte // 卷的数据密钥（加密卷才有）：换口令时只重包它
	sup    Super
	tree   *btree.Tree

	mu      sync.RWMutex // 事务锁：一把写锁，读写互斥
	allocMu sync.Mutex
	used    *bitset
	free    []uint64
	// 当前写事务分配出去的块。事务失败/放弃时统一退回空闲表，
	// 否则一次写爆盘的失败操作会永久占住这些块（直到下次 GC）。
	curAlloc []uint64

	// bad 是持久化坏块登记表：这些块在打开时就标记占用，分配器永不挑选。
	bad map[uint64]bool

	// pins 是活跃 SnapReader 钉住的物理块（块号 → 引用计数）。
	// GC 的 mark 阶段必须把它们当活块，否则"定格读取"会在下载中途被新数据覆盖。
	pinsMu sync.Mutex
	pins   map[uint64]int

	recoverNote string // 打开时做过根节点的代次回退（fsck 会打出来）

	ro       bool   // 以只读方式打开：所有写事务直接拒绝
	roReason string // 只读的原因（--ro 或卷带未知特性位）
	// journalReplayed 表示这次打开靠事务日志补齐了一次未完成的提交
	journalReplayed bool

	// reclaiming 防重入：自动回收自己也会开事务，不能无限套。
	reclaiming int32

	// 统计
	Reads, Writes, DedupHits, CompressedBytes, RawBytes uint64
	ReplicaHeals                                        uint64
}

func newTreeOn(r btree.Reader) *btree.Tree { return btree.New(r) }

// ---- 位图 ----

type bitset struct{ w []uint64 }

func newBitset(n uint64) *bitset { return &bitset{w: make([]uint64, (n+63)/64+1)} }

func (b *bitset) set(i uint64)   { b.w[i>>6] |= 1 << (i & 63) }
func (b *bitset) clear(i uint64) { b.w[i>>6] &^= 1 << (i & 63) }
func (b *bitset) test(i uint64) bool {
	if i>>6 >= uint64(len(b.w)) {
		return false
	}
	return b.w[i>>6]&(1<<(i&63)) != 0
}
func (b *bitset) count() uint64 {
	var n uint64
	for _, v := range b.w {
		for v != 0 {
			v &= v - 1
			n++
		}
	}
	return n
}

// ---- 设备适配（btree.Reader / btree.Writer）----

// metaMirror 表示这个卷的树节点成对存放（(2k,2k+1) 互为镜像）。
func (fs *FS) metaMirror() bool { return fs.sup.Flags&FlagMetaMirror != 0 }

func (fs *FS) ReadNode(ptr uint64) ([]byte, error) {
	buf := make([]byte, disk.PayloadSize)
	err := fs.dev.ReadBlock(ptr, buf)
	if err == nil {
		return buf, nil
	}
	// 正本坏了就用镜像顶上，并顺手把正本修回去（自愈）。
	// 注意必须走 ReadBlock/WriteBlock：加密卷的 nonce 是块号，直接搬原始字节会解不开。
	if !fs.metaMirror() || ptr%2 != 0 || ptr+1 >= fs.sup.TotalBlocks {
		return nil, err
	}
	alt := make([]byte, disk.PayloadSize)
	if aerr := fs.dev.ReadBlock(ptr+1, alt); aerr != nil {
		return nil, fmt.Errorf("树节点 %d 正本与镜像都读不出来（正本: %v；镜像 %d: %v）", ptr, err, ptr+1, aerr)
	}
	if werr := fs.dev.WriteBlock(ptr, alt); werr == nil {
		fs.ReplicaHeals++
	}
	return alt, nil
}

func (fs *FS) AllocWrite(payload []byte) (uint64, error) {
	var b uint64
	var err error
	buf := make([]byte, disk.PayloadSize)
	copy(buf, payload)
	if fs.metaMirror() {
		// 成对分配：正本 2k、镜像 2k+1。块号本身就把"镜像在哪"编码了，
		// 不需要额外的映射表（映射表自己也会坏，那就没救了）。
		if b, err = fs.allocPair(); err != nil {
			return 0, err
		}
		if err := fs.dev.WriteBlock(b+1, buf); err != nil {
			return 0, err
		}
		if err := fs.dev.WriteBlock(b, buf); err != nil {
			return 0, err
		}
		return b, nil
	}
	if b, err = fs.allocBlock(); err != nil {
		return 0, err
	}
	if err := fs.dev.WriteBlock(b, buf); err != nil {
		return 0, err
	}
	return b, nil
}

// allocPair 找一对相邻且偶数对齐的空闲块（2k, 2k+1），两块的占用一起记账。
func (fs *FS) allocPair() (uint64, error) {
	fs.allocMu.Lock()
	defer fs.allocMu.Unlock()
	total := fs.sup.TotalBlocks
	for i := 0; i < len(fs.free); i++ {
		b := fs.free[i]
		if b%2 != 0 || b+1 >= total || fs.used.test(b) || fs.used.test(b+1) {
			continue
		}
		// 伙伴可能在表里任意位置（空闲表是逆序建的，奇数位在前），
		// 不能只往后找，否则整张表都配不上对。
		j := -1
		for k := 0; k < len(fs.free); k++ {
			if k != i && fs.free[k] == b+1 {
				j = k
				break
			}
		}
		if j < 0 {
			continue
		}
		hi, lo := i, j
		if hi < lo {
			hi, lo = lo, hi
		}
		fs.free = append(fs.free[:hi], fs.free[hi+1:]...)
		fs.free = append(fs.free[:lo], fs.free[lo+1:]...)
		fs.used.set(b)
		fs.used.set(b + 1)
		fs.curAlloc = append(fs.curAlloc, b, b+1)
		return b, nil
	}
	return 0, ErrNoSpace
}

func (fs *FS) allocBlock() (uint64, error) {
	fs.allocMu.Lock()
	defer fs.allocMu.Unlock()
	// 用循环而不是递归：allocMu 不可重入，递归会在命中陈旧空闲项时直接死锁。
	for len(fs.free) > 0 {
		b := fs.free[len(fs.free)-1]
		fs.free = fs.free[:len(fs.free)-1]
		if fs.used.test(b) {
			continue // 陈旧项，跳过
		}
		fs.used.set(b)
		fs.curAlloc = append(fs.curAlloc, b)
		return b, nil
	}
	return 0, ErrNoSpace
}

// releaseAllocated 把当前事务分配过的块全部退回空闲表。
func (fs *FS) releaseAllocated() {
	fs.allocMu.Lock()
	defer fs.allocMu.Unlock()
	for _, b := range fs.curAlloc {
		fs.used.clear(b)
		fs.free = append(fs.free, b)
	}
	fs.curAlloc = fs.curAlloc[:0]
}

func (fs *FS) markUsed(b uint64) {
	fs.used.set(b)
}

// releaseBlock 立刻回收一个块（用于测试/GC 之外）。
func (fs *FS) releaseBlock(b uint64) {
	if b < DataStart {
		return
	}
	fs.used.clear(b)
	fs.free = append(fs.free, b)
}

// BadBlockList 返回已登记坏块号的升序副本。
func (fs *FS) BadBlockList() []uint64 {
	out := make([]uint64, 0, len(fs.bad))
	for b := range fs.bad {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// MarkBad 把块号登记进持久化坏块表并标记占用，分配器之后不再挑选；重复登记幂等。
// 单副本坏块内容救不回来，这里只保证不把坏块再分出去，不搬移 extent。
func (fs *FS) MarkBad(blocks ...uint64) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.markBadLocked(blocks...)
}

// markBadLocked 调用方必须已持有 fs.mu（写事务内复用，避免自死锁）。
func (fs *FS) markBadLocked(blocks ...uint64) error {
	if fs.ro {
		return ErrReadOnly
	}
	if fs.bad == nil {
		fs.bad = map[uint64]bool{}
	}
	changed := false
	for _, b := range blocks {
		if b < DataStart || b >= fs.sup.TotalBlocks || fs.bad[b] {
			continue
		}
		if len(fs.sup.BadBlocks) >= maxBadBlocks {
			return fmt.Errorf("坏块表已满（上限 %d 块）", maxBadBlocks)
		}
		fs.sup.BadBlocks = append(fs.sup.BadBlocks, b)
		fs.bad[b] = true
		fs.used.set(b)
		changed = true
	}
	if !changed {
		return nil
	}
	fs.sup.Gen++
	buf := fs.sup.encode()
	if fs.sup.Gen%2 == 0 {
		if err := fs.dev.WriteRaw(SuperB, buf); err != nil {
			return err
		}
		if err := fs.dev.Sync(); err != nil {
			return err
		}
		return fs.dev.WriteRaw(SuperA, buf)
	}
	if err := fs.dev.WriteRaw(SuperA, buf); err != nil {
		return err
	}
	if err := fs.dev.Sync(); err != nil {
		return err
	}
	return fs.dev.WriteRaw(SuperB, buf)
}

func (fs *FS) rebuildFree() {
	fs.allocMu.Lock()
	defer fs.allocMu.Unlock()
	fs.free = fs.free[:0]
	total := fs.dev.NumBlocks()
	for b := total; b > DataStart; b-- {
		i := b - 1
		if !fs.used.test(i) {
			fs.free = append(fs.free, i)
		}
	}
}

// ---- 打开 / 关闭 ----

// OpenOptions 是挂载参数。
type OpenOptions struct {
	Passphrase  string
	RecoverCode string
	ReadOnly   bool
	// RecoverRoot 允许在"当前根节点不可读"时回退到上一代次的树（fsck --repair 用）。
	// 只对单次显式请求生效：默认打开时的行为保持"坏就报错"，不偷偷用一个旧代次冒充当前卷。
	RecoverRoot bool
}

// Open 打开镜像并完成一致性检查前的准备（不做 fsck）。
func Open(dev disk.BlockIO, opt OpenOptions) (*FS, error) {
	fs := &FS{dev: dev}
	sup, err := fs.readSuper()
	if err != nil {
		return nil, err
	}
	if sup.TotalBlocks > dev.NumBlocks() {
		return nil, fmt.Errorf("%w: 超级块声明 %d 块，设备只有 %d 块（镜像被截断？）", ErrCorrupt, sup.TotalBlocks, dev.NumBlocks())
	}
	if sup.BlockSize != disk.BlockSize {
		return nil, fmt.Errorf("%w: 块大小 %d 不受支持", ErrCorrupt, sup.BlockSize)
	}
	if sup.Encrypted() {
		if opt.Passphrase == "" && opt.RecoverCode == "" {
			return nil, ErrEncrypted
		}
		var key []byte
		var err error
		if opt.Passphrase != "" {
			key, _, err = sup.keyFromPass(opt.Passphrase)
		}
		if err != nil || opt.Passphrase == "" {
			if opt.RecoverCode != "" {
				// 口令打不开（或没给口令）时再试恢复码；两路都失败才报口令错误。
				key, err = sup.keyFromRecovery(opt.RecoverCode)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w（也可能是镜像损坏）: 根节点无法解密", ErrBadPass)
		}
		sealer, err := disk.NewSealer(key)
		if err != nil {
			return nil, err
		}
		fs.sealer = sealer
		fs.vkey = key
	} else {
		sealer, _ := disk.NewSealer(nil)
		fs.sealer = sealer
	}
	dev.SetSealer(fs.sealer)
	fs.sup = *sup
	fs.ro = opt.ReadOnly
	// 认不出的特性位一律"只读打开"：格式文档的承诺是 flags 必须理解才可写，
	// 免得老版本对着新卷乱写（折叠卷 bit4 就是这类）。读仍然可用。
	if unknown := fs.sup.Flags &^ allKnownFlags; unknown != 0 {
		fs.ro = true
		fs.roReason = fmt.Sprintf("卷带有本版本不认识的特性位 %#x，只能只读打开（换新版 mdrive，或复制一份到旧格式再用）", unknown)
	}
	fs.used = newBitset(sup.TotalBlocks)
	// 事务日志：上次提交只写完了日志、没来得及写超级块（掉电/被杀），
	// 这里把日志里的超级块补上。块在写日志之前就已落盘，所以补齐是安全的。
	if j, jerr := fs.readJournal(); jerr == nil && j != nil && j.Gen == fs.sup.Gen+1 {
		fs.sup = *j
		fs.journalReplayed = true
		if !fs.ro {
			if werr := fs.writeSuper(); werr == nil {
				_ = fs.dev.Sync()
			}
		}
	}
	// 设备比超级块大：上次 grow 恰好死在"镜像文件已扩容、超级块还没写"的窗口里。
	// 不认下来的话，df 会拿设备大小当容量（比真正可用的多），而 grow 又会说
	// "目标不大于当前"，这个卷就永远扩不回去了。新块一定没被用过，认领是安全的。
	if dev.NumBlocks() > fs.sup.TotalBlocks {
		if fs.ro {
			fs.roReason = fmt.Sprintf("镜像文件 %d 块比超级块 %d 块大（上次扩容没写完），只读打开；写一次 fsck --repair 或重新 grow 可认领",
				dev.NumBlocks(), fs.sup.TotalBlocks)
		} else {
			fs.sup.TotalBlocks = dev.NumBlocks()
			fs.sup.Gen++
			if err := fs.writeSuper(); err == nil {
				_ = fs.dev.Sync()
			}
		}
	}
	fs.used = newBitset(fs.sup.TotalBlocks)
	fs.tree = newTreeOn(fs)
	tr, err := btree.Open(fs, fs.sup.RootPtr)
	if err != nil {
		// 加密卷解不开根节点，绝大多数情况是口令错，而不是数据坏。
		if sup.Encrypted() {
			return nil, fmt.Errorf("%w（也可能是镜像损坏）: 根节点无法解密", ErrBadPass)
		}
		if opt.RecoverRoot {
			if ntr, note, rerr := fs.fallbackRoot(&fs.sup); rerr == nil && ntr != nil {
				tr, err = ntr, nil
				fs.recoverNote = note
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%w: 根节点不可读: %v（树节点只有一份，可试 mdrive fsck <镜像> --repair 回退到上一个代次的树）", ErrCorrupt, err)
		}
	}
	fs.tree = tr
	fs.markUsed(SuperA)
	fs.markUsed(SuperB)
	fs.markUsed(Reserved)
	// 持久化坏块：打开即标记占用，分配器永不挑选。
	fs.bad = make(map[uint64]bool)
	for _, b := range fs.sup.BadBlocks {
		if b >= DataStart && b < fs.sup.TotalBlocks {
			fs.bad[b] = true
			fs.used.set(b)
		}
	}
	if err := fs.markReachable(); err != nil {
		return nil, err
	}
	fs.rebuildFree()
	return fs, nil
}

// ReadOnly 返回"是否只读打开"以及原因（可写时原因为空串）。
// 图形界面/CLI 需要如实告诉用户"为什么我改不动"，而不是一律显示可写。
func (fs *FS) ReadOnly() (bool, string) { return fs.ro, fs.roReason }

// RecoverNote 返回打开时的代次回退说明（没回退则为空串）。
func (fs *FS) RecoverNote() string { return fs.recoverNote }

// fallbackRoot 在根节点读不出来时，用另一个超级块槽里上一代次的根指针救场。
// 判定标准是"整棵树能扫完"——只看根节点能不能读不够，中间节点坏了同样会炸。
func (fs *FS) fallbackRoot(cur *Super) (*btree.Tree, string, error) {
	for _, s := range fs.readSuperSlots() {
		if s.Gen >= cur.Gen || s.RootPtr == cur.RootPtr {
			continue
		}
		fs.sup = *s
		tr, err := btree.Open(fs, s.RootPtr)
		if err != nil {
			continue
		}
		if err := tr.ScanAll(func(btree.Key, []byte) bool { return true }); err != nil {
			continue
		}
		adopted := *s
		// 代次取"坏掉的那一代 +1"：比两个槽都新，旧日志/旧槽一律作废。
		adopted.Gen = cur.Gen + 1
		fs.sup = adopted
		if err := fs.writeSuper(); err != nil {
			return nil, "", err
		}
		if err := fs.dev.Sync(); err != nil {
			return nil, "", err
		}
		note := fmt.Sprintf("当前根节点损坏，已回退到 gen %d 的树（丢掉最后一次写入）；请立刻复核并备份", s.Gen)
		return tr, note, nil
	}
	return nil, "", fmt.Errorf("两个超级槽里的树都不可用")
}

// SetSealer 由设备实现提供，用于切换密钥（打开加密卷时）。
func (fs *FS) Sealer() *disk.Sealer { return fs.sealer }

func (fs *FS) Close() error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.dev.Sync()
	return fs.dev.Close()
}

func (fs *FS) Super() Super      { return fs.sup }
func (fs *FS) Tree() *btree.Tree { return fs.tree }
func (fs *FS) Dev() disk.BlockIO { return fs.dev }

// ---- 事务 ----

// Txn 是一次写事务，持有排他锁。
type Txn struct {
	fs   *FS
	done bool
	ro   bool  // 读事务：共享锁、提交是空操作
	deny error // 非空表示本事务禁止写入（镜像以 --ro 打开）
}

// Begin 开始写事务。镜像以只读方式打开时，事务照常开始，
// 但任何写操作都会立刻返回 ErrReadOnly。
func (fs *FS) Begin() *Txn {
	fs.reclaimIfTight()
	fs.mu.Lock()
	fs.curAlloc = fs.curAlloc[:0]
	tx := &Txn{fs: fs}
	if fs.ro {
		reason := "镜像以 --ro 方式打开，不能写入"
		if fs.roReason != "" {
			reason = fs.roReason
		}
		tx.deny = fmt.Errorf("%w: %s", ErrReadOnly, reason)
	}
	return tx
}

// reclaimIfTight 在空闲块快见底时先回收垃圾块，再开事务。
//
// 为什么要它：写时复制每次提交都会留下上一代的树节点，这些块在"下次打开"或手动
// `mdrive gc` 之前都还挂在占用位图上。往里灌几千个小文件（每个文件要重写一遍
// 根→内节点→叶子的路径）时，卷会以"每个文件几 KiB 垃圾"的速度虚胖，
// 于是明明还剩 240 MiB 就先报"空间不足"——用户看到的是假话。
//
// 做法保守：只在剩余空闲 < 10% 时动手，回收走的是已有 GC 路径（标记当前根 + 快照 +
// 定格读取器钉住的块），不做任何新语义。代价是低频的一次全树扫描，回收后空闲立刻回升，
// 不会每个事务都触发。
func (fs *FS) reclaimIfTight() {
	if fs == nil || fs.ro || fs.dev == nil {
		return
	}
	if !atomic.CompareAndSwapInt32(&fs.reclaiming, 0, 1) {
		return
	}
	defer atomic.StoreInt32(&fs.reclaiming, 0)

	fs.allocMu.Lock()
	free, total := len(fs.free), fs.dev.NumBlocks()
	fs.allocMu.Unlock()
	if total == 0 || uint64(free)*10 >= total {
		return
	}
	// 回收失败（只读卷、树读不出来等）就照原样继续，交给上层报"空间不足"。
	_, _ = fs.GC()
}

// writable 是写操作的统一闸门。
func (tx *Txn) writable() error { return tx.deny }

// BeginRead 以读事务方式持锁执行。
func (fs *FS) BeginRead() *Txn {
	fs.mu.RLock()
	return &Txn{fs: fs, ro: true}
}

// Commit 原子提交：把脏节点写到新块、写超级块并落盘。
func (tx *Txn) Commit() error {
	fs := tx.fs
	if tx.done {
		return fmt.Errorf("事务已结束")
	}
	tx.done = true
	if tx.readOnly() {
		fs.mu.RUnlock()
		return nil
	}
	defer fs.mu.Unlock()
	if tx.deny != nil {
		_ = fs.tree.SetRoot(fs.sup.RootPtr)
		fs.releaseAllocated()
		return tx.deny
	}

	// 测试注入（data）：数据块与索引都写完了、但新根还没被任何地方引用。
	// 真实掉电在这一瞬间的后果是"改动整体消失、块被漏掉"，绝不能是"旧文件被写坏"。
	if os.Getenv("MDRIVE_TEST_CRASH") == "data" {
		os.Exit(96)
	}
	root, err := fs.tree.Commit(fs)
	if err != nil {
		// 提交失败（多半是空间不足）：把内存树退回已提交根，
		// 否则半截修改会留在内存里，下一次提交会把它们一起写下去。
		_ = fs.tree.SetRoot(fs.sup.RootPtr)
		fs.releaseAllocated()
		return err
	}
	if err := fs.dev.Sync(); err != nil { // 数据先落盘
		_ = fs.tree.SetRoot(fs.sup.RootPtr)
		fs.releaseAllocated()
		return err
	}
	// 测试注入（tree）：新树已落盘但日志/超级块都还没写。此时卷必须还是旧样子。
	if os.Getenv("MDRIVE_TEST_CRASH") == "tree" {
		os.Exit(95)
	}
	// 组装"下一代的超级块"，先写进事务日志并落盘。
	// 顺序保证：数据块已落盘 → 日志写明去向 → 再改真正的超级块。
	next := fs.sup
	next.Gen++
	next.RootPtr = root
	next.TotalBlocks = fs.dev.NumBlocks()
	if err := fs.writeJournal(&next); err != nil {
		_ = fs.tree.SetRoot(fs.sup.RootPtr)
		fs.releaseAllocated()
		return err
	}
	if err := fs.dev.Sync(); err != nil {
		_ = fs.tree.SetRoot(fs.sup.RootPtr)
		fs.releaseAllocated()
		return err
	}
	// 测试注入：MDRIVE_TEST_CRASH=journal 时在"日志写完、超级块未写"的一瞬间退出，
	// 用来复现真正的掉电窗口（否则靠 kill 撞这个微秒级窗口几乎撞不到）。
	if os.Getenv("MDRIVE_TEST_CRASH") == "journal" {
		os.Exit(97)
	}
	fs.curAlloc = fs.curAlloc[:0]
	fs.sup = next
	if err := fs.writeSuper(); err != nil {
		return err
	}
	return fs.dev.Sync()
}

func (tx *Txn) readOnly() bool { return tx.ro }

// Abort 放弃事务（内存树丢弃，盘上旧根仍有效）。
func (tx *Txn) Abort() {
	if tx.done {
		return
	}
	tx.done = true
	fs := tx.fs
	if tx.readOnly() {
		fs.mu.RUnlock()
		return
	}
	// 丢弃未提交的内存修改，回到盘上的已提交根，并退回本事务分配的块
	_ = fs.tree.SetRoot(fs.sup.RootPtr)
	fs.releaseAllocated()
	fs.mu.Unlock()
}

// ---- inode 基本读写（事务内）----

func btreeInodeKey(ino uint64) btree.Key     { return btree.MakeKey(btree.TInode, ino, 0) }
func btreeExtentKey(ino, c uint64) btree.Key { return btree.MakeKey(btree.TExtent, ino, c) }
func btreeDirentKey(dir, h uint64) btree.Key { return btree.MakeKey(btree.TDirent, dir, h) }
func btreeSymlinkKey(ino uint64) btree.Key   { return btree.MakeKey(btree.TSymlink, ino, 0) }
func btreeSnapKey(id uint64) btree.Key       { return btree.MakeKey(btree.TSnap, id, 0) }
func btreeDedupKey(h1, h2 uint64) btree.Key  { return btree.MakeKey(btree.TDedup, h1, h2) }

// prefixRange 返回某个键类型 + ino 前缀的上界。
func prefixEnd(t uint8, ino uint64) btree.Key { return btree.MakeKey(t, ino+1, 0) }

func (tx *Txn) getInode(ino uint64) (*Inode, error) {
	v, ok, err := tx.fs.tree.Get(btreeInodeKey(ino))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: inode %d", ErrNotFound, ino)
	}
	return decodeInode(ino, v)
}

func (tx *Txn) putInode(i *Inode) error {
	if err := tx.writable(); err != nil {
		return err
	}
	return tx.fs.tree.Put(btreeInodeKey(i.Ino), i.encode())
}

func (tx *Txn) newInode(mode uint32, uid, gid uint32) (*Inode, error) {
	if err := tx.writable(); err != nil {
		return nil, err
	}
	tx.fs.sup.NextIno++
	ino := tx.fs.sup.NextIno
	i := &Inode{
		Ino:   ino,
		Mode:  mode,
		UID:   uid,
		GID:   gid,
		Nlink: 1,
		Atime: now(),
		Mtime: now(),
		Ctime: now(),
	}
	if i.IsDir() {
		i.Nlink = 2
	}
	if err := tx.putInode(i); err != nil {
		return nil, err
	}
	return i, nil
}

// ---- 目录项 ----

// DirEntry 是目录项。
type DirEntry struct {
	Name string
	Ino  uint64
	Type uint8
}

func encodeDirents(es []DirEntry) []byte {
	var b bytes.Buffer
	var tmp [10]byte
	for _, e := range es {
		binary.BigEndian.PutUint16(tmp[0:2], uint16(len(e.Name)))
		b.Write(tmp[0:2])
		b.WriteString(e.Name)
		binary.BigEndian.PutUint64(tmp[0:8], e.Ino)
		b.Write(tmp[0:8])
		b.WriteByte(e.Type)
	}
	return b.Bytes()
}

func decodeDirents(buf []byte) ([]DirEntry, error) {
	var out []DirEntry
	off := 0
	for off+11 <= len(buf) {
		nl := int(binary.BigEndian.Uint16(buf[off : off+2]))
		off += 2
		if off+nl+9 > len(buf) {
			return nil, ErrCorrupt
		}
		name := string(buf[off : off+nl])
		off += nl
		ino := binary.BigEndian.Uint64(buf[off : off+8])
		off += 8
		t := buf[off]
		off++
		out = append(out, DirEntry{Name: name, Ino: ino, Type: t})
	}
	return out, nil
}

func (tx *Txn) getDirents(dir uint64) ([]DirEntry, error) {
	var out []DirEntry
	lo := btree.MakeKey(btree.TDirent, dir, 0)
	hi := prefixEnd(btree.TDirent, dir)
	err := tx.fs.tree.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		es, err := decodeDirents(v)
		if err != nil {
			return false
		}
		out = append(out, es...)
		return true
	})
	return out, err
}

func (tx *Txn) lookup(dir uint64, name string) (*Inode, error) {
	if name == "" || len(name) > MaxNameLen {
		return nil, ErrInvalid
	}
	k := tx.fs.direntKey(dir, name)
	v, ok, err := tx.fs.tree.Get(k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	es, err := decodeDirents(v)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if tx.fs.nameEq(e.Name, name) {
			return tx.getInode(e.Ino)
		}
	}
	return nil, ErrNotFound
}

// storedName 找出目录里与 name 在折叠口径下相同的那个"原始写法"。
func (tx *Txn) storedName(dir uint64, name string) (string, bool) {
	es, err := tx.getDirents(dir)
	if err != nil {
		return "", false
	}
	for _, e := range es {
		if tx.fs.nameEq(e.Name, name) {
			return e.Name, true
		}
	}
	return "", false
}

// validateName 校验目录项名：不允许空、超长、路径分隔符、NUL、"." 与 ".."。
// 这一层是防御性的——手工构造的镜像也可能塞进非法名字，导出时必须挡住。
func validateName(name string) error {
	if name == "" || len(name) > MaxNameLen {
		return ErrInvalid
	}
	if name == "." || name == ".." {
		return ErrInvalid
	}
	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == 0 {
			return ErrInvalid
		}
	}
	return nil
}

func (tx *Txn) addDirent(dir uint64, e DirEntry) error {
	if err := tx.writable(); err != nil {
		return err
	}
	if err := validateName(e.Name); err != nil {
		return err
	}
	k := tx.fs.direntKey(dir, e.Name)
	v, ok, err := tx.fs.tree.Get(k)
	if err != nil {
		return err
	}
	var es []DirEntry
	if ok {
		es, err = decodeDirents(v)
		if err != nil {
			return err
		}
		for _, old := range es {
			if tx.fs.nameEq(old.Name, e.Name) {
				if old.Name == e.Name {
					return ErrExists
				}
				// 不区分大小写的卷上，"README" 与 "readme" 是同一个文件，
				// 报"已存在"时把已有写法带上，用户才知道碰上的是谁。
				return fmt.Errorf("%w: 本卷不区分大小写，已有 %q", ErrExists, old.Name)
			}
		}
	}
	es = append(es, e)
	return tx.fs.tree.Put(k, encodeDirents(es))
}

func (tx *Txn) removeDirent(dir uint64, name string) error {
	if err := tx.writable(); err != nil {
		return err
	}
	k := tx.fs.direntKey(dir, name)
	v, ok, err := tx.fs.tree.Get(k)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	es, err := decodeDirents(v)
	if err != nil {
		return err
	}
	out := es[:0]
	found := false
	for _, e := range es {
		if tx.fs.nameEq(e.Name, name) {
			found = true
			continue
		}
		out = append(out, e)
	}
	if !found {
		return ErrNotFound
	}
	if len(out) == 0 {
		_, err = tx.fs.tree.Delete(k)
		return err
	}
	return tx.fs.tree.Put(k, encodeDirents(out))
}

// ---- 路径解析 ----

// splitPath 把路径拆成非空段。
func splitPath(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

// resolveParent 返回父目录 inode 与最后一段名字。
func (tx *Txn) resolveParent(path string) (*Inode, string, error) {
	segs := splitPath(path)
	if len(segs) == 0 {
		return nil, "", ErrInvalid
	}
	name := segs[len(segs)-1]
	if name == ".." || name == "." {
		return nil, "", ErrInvalid
	}
	parent := "/" + strings.Join(segs[:len(segs)-1], "/")
	pin, err := tx.resolve(parent)
	if err != nil {
		return nil, "", err
	}
	if !pin.IsDir() {
		return nil, "", ErrNotDir
	}
	return pin, name, nil
}

// Grow 在线扩容（镜像文件必须先扩容）。
func (fs *FS) Grow(nblk uint64) error {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if nblk > fs.dev.NumBlocks() {
		return fmt.Errorf("设备只有 %d 块，无法扩到 %d（请先扩容镜像文件）", fs.dev.NumBlocks(), nblk)
	}
	if nblk <= fs.sup.TotalBlocks {
		return fmt.Errorf("目标大小 %d 块不大于当前 %d 块（grow 只能变大）", nblk, fs.sup.TotalBlocks)
	}
	old := fs.sup.TotalBlocks
	fs.sup.TotalBlocks = nblk
	fs.used = growBitset(fs.used, nblk)
	for b := old; b < nblk; b++ {
		fs.used.clear(b)
	}
	fs.rebuildFree()
	fs.sup.Gen++
	// 测试注入（grow）：镜像文件已经变大、超级块还是旧的。
	// 掉电在这一刻必须表现为"卷还是原来大小、能正常读写"，而不是半个新尺寸。
	if os.Getenv("MDRIVE_TEST_CRASH") == "grow" {
		os.Exit(94)
	}
	if err := fs.writeSuper(); err != nil {
		return err
	}
	return fs.dev.Sync()
}

func growBitset(b *bitset, n uint64) *bitset {
	need := (n+63)/64 + 1
	if uint64(len(b.w)) >= need {
		return b
	}
	nb := &bitset{w: make([]uint64, need)}
	copy(nb.w, b.w)
	return nb
}

// ---- 对外只读接口 ----

// Stat 返回路径对应的 inode。
func (fs *FS) Stat(path string) (*Inode, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	return tx.resolve(path)
}

// List 列出目录项。
func (fs *FS) List(path string) ([]DirEntry, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.resolve(path)
	if err != nil {
		return nil, err
	}
	if !in.IsDir() {
		return nil, ErrNotDir
	}
	return tx.getDirents(in.Ino)
}

// Readlink 读取符号链接目标。
func (fs *FS) Readlink(path string) (string, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.resolve(path)
	if err != nil {
		return "", err
	}
	if in.Type() != TypeSymlink {
		return "", fmt.Errorf("%w: 不是符号链接", ErrInvalid)
	}
	v, ok, err := fs.tree.Get(btreeSymlinkKey(in.Ino))
	if err != nil || !ok {
		return "", ErrCorrupt
	}
	return string(v), nil
}

// Statfs 返回容量信息。
func (fs *FS) Statfs() (total, used, free uint64) {
	tx := fs.BeginRead()
	defer tx.Abort()
	total = fs.dev.NumBlocks()
	used = fs.used.count()
	return total, used, total - used
}

// Sync 把底层设备缓冲刷到磁盘。FUSE 的 flush/fsync 与显式落盘都走这里。
func (fs *FS) Sync() error {
	return fs.dev.Sync()
}

// InodeCount 返回卷里当前在用的 inode 数（文件 + 目录 + 软链）。
func (fs *FS) InodeCount() uint64 {
	tx := fs.BeginRead()
	defer tx.Abort()
	var n uint64
	_ = fs.tree.ScanAll(func(k btree.Key, _ []byte) bool {
		if k.Type() == 0x01 {
			n++
		}
		return true
	})
	return n
}

// Encrypted 表示这个卷是否加密。
func (fs *FS) Encrypted() bool { return fs.sup.Encrypted() }

// Replayed 表示这次打开是否靠事务日志补齐过一次未完成的提交。
func (fs *FS) Replayed() bool { return fs.journalReplayed }
