// Package btree 实现写时复制（CoW）B+ 树，是整个文件系统的唯一元数据载体。
//
// 设计要点：
//   - 键固定 17 字节（type u8 | ino u64 | arg u64，大端），节点解析无需可变长键；
//   - 节点落盘为 4048 字节 payload，含 8 字节头（level + 项数）；
//   - 写入只改内存节点，提交时自底向上把脏节点写到**新**块，最后原子切换根指针；
//   - 未落盘的新节点使用"虚拟块号"（>= 1<<63）临时寻址，提交时换成真实块号；
//   - 一次提交 = 一次原子事务，崩溃后旧根仍完整可用，无需日志重放。
package btree

import (
	"encoding/binary"
	"fmt"
	"sort"
	"sync"

	"mergexfs/internal/disk"
)

const (
	KeySize    = 17
	NodeHdr    = 8
	internalSz = KeySize + 8
	leafOvhd   = KeySize + 2
	virtBase   = uint64(1) << 63
)

// 键类型
const (
	TInode   uint8 = 0x01 // (ino, 0)        -> inode 记录
	TExtent  uint8 = 0x02 // (ino, chunk)    -> 数据块描述符
	TDirent  uint8 = 0x03 // (dir, hash)     -> 目录项列表
	TXattr   uint8 = 0x05 // 预留（xattr 内联进 inode）
	TSnap    uint8 = 0x06 // (snapid, 0)     -> 快照记录
	TDedup   uint8 = 0x09 // (hashHi, hashLo)-> 去重索引
	TSymlink uint8 = 0x0A // (ino, 0)        -> 符号链接目标
)

// Key 是固定长度有序键。
type Key [KeySize]byte

func MakeKey(t uint8, ino, arg uint64) Key {
	var k Key
	k[0] = t
	binary.BigEndian.PutUint64(k[1:9], ino)
	binary.BigEndian.PutUint64(k[9:17], arg)
	return k
}

func (k Key) Type() uint8 { return k[0] }
func (k Key) Ino() uint64 { return binary.BigEndian.Uint64(k[1:9]) }
func (k Key) Arg() uint64 { return binary.BigEndian.Uint64(k[9:17]) }

func (k Key) Less(o Key) bool {
	for i := 0; i < KeySize; i++ {
		if k[i] != o[i] {
			return k[i] < o[i]
		}
	}
	return false
}
func (k Key) Equal(o Key) bool { return k == o }
func (k Key) String() string {
	return fmt.Sprintf("{t=%#x ino=%d arg=%d}", k[0], k.Ino(), k.Arg())
}

// Node 是内存节点。
type Node struct {
	Level uint8
	Keys  []Key
	Vals  [][]byte // Level==0
	Child []uint64 // Level>0（可能是虚拟块号）
	Ptr   uint64
	Dirty bool

	parent *Node
	pidx   int
}

// Writer 由文件系统在提交阶段提供。
type Writer interface {
	AllocWrite(payload []byte) (uint64, error)
}

// Reader 读取指定块 payload。
type Reader interface {
	ReadNode(ptr uint64) ([]byte, error)
}

// Tree 是 CoW B+ 树。
type Tree struct {
	mu      sync.RWMutex
	root    *Node
	cache   map[uint64]*Node
	virtual map[uint64]*Node
	nextV   uint64
	r       Reader
}

func New(r Reader) *Tree {
	t := &Tree{
		cache:   map[uint64]*Node{},
		virtual: map[uint64]*Node{},
		nextV:   virtBase,
		r:       r,
	}
	t.root = &Node{Level: 0, Dirty: true}
	t.root.Ptr = t.newVirt(t.root)
	return t
}

func Open(r Reader, rootPtr uint64) (*Tree, error) {
	t := &Tree{cache: map[uint64]*Node{}, virtual: map[uint64]*Node{}, nextV: virtBase, r: r}
	n, err := t.load(rootPtr)
	if err != nil {
		return nil, err
	}
	n.parent, n.pidx = nil, 0
	t.root = n
	return t, nil
}

func (t *Tree) newVirt(n *Node) uint64 {
	id := t.nextV
	t.nextV++
	t.virtual[id] = n
	return id
}

func (t *Tree) RootPtr() uint64 { return t.root.Ptr }

func (t *Tree) load(ptr uint64) (*Node, error) {
	if ptr >= virtBase {
		if n, ok := t.virtual[ptr]; ok {
			return n, nil
		}
		return nil, fmt.Errorf("虚拟块 %d 不存在", ptr)
	}
	if n, ok := t.cache[ptr]; ok {
		return n, nil
	}
	buf, err := t.r.ReadNode(ptr)
	if err != nil {
		return nil, err
	}
	n, err := decodeNode(buf, ptr)
	if err != nil {
		return nil, err
	}
	t.cache[ptr] = n
	return n, nil
}

func decodeNode(buf []byte, ptr uint64) (*Node, error) {
	if len(buf) < NodeHdr {
		return nil, fmt.Errorf("节点 %d 过短", ptr)
	}
	n := &Node{Level: buf[0], Ptr: ptr}
	if n.Level > 8 {
		return nil, fmt.Errorf("节点 %d 层级异常: %d", ptr, n.Level)
	}
	nr := int(binary.BigEndian.Uint16(buf[2:4]))
	off := NodeHdr
	n.Keys = make([]Key, 0, nr)
	if n.Level == 0 {
		n.Vals = make([][]byte, 0, nr)
	} else {
		n.Child = make([]uint64, 0, nr)
	}
	for i := 0; i < nr; i++ {
		if off+KeySize > len(buf) {
			return nil, fmt.Errorf("节点 %d 键越界", ptr)
		}
		var k Key
		copy(k[:], buf[off:off+KeySize])
		off += KeySize
		n.Keys = append(n.Keys, k)
		if n.Level == 0 {
			if off+2 > len(buf) {
				return nil, fmt.Errorf("节点 %d 值长越界", ptr)
			}
			vl := int(binary.BigEndian.Uint16(buf[off : off+2]))
			off += 2
			if off+vl > len(buf) {
				return nil, fmt.Errorf("节点 %d 值越界", ptr)
			}
			v := make([]byte, vl)
			copy(v, buf[off:off+vl])
			off += vl
			n.Vals = append(n.Vals, v)
		} else {
			if off+8 > len(buf) {
				return nil, fmt.Errorf("节点 %d 子指针越界", ptr)
			}
			n.Child = append(n.Child, binary.BigEndian.Uint64(buf[off:off+8]))
			off += 8
		}
	}
	if n.Level > 0 && len(n.Child) != len(n.Keys) {
		return nil, fmt.Errorf("节点 %d 键/子指针数量不一致", ptr)
	}
	return n, nil
}

func encodeNode(n *Node) []byte {
	if n.size() > disk.PayloadSize {
		panic(fmt.Sprintf("节点超限: level=%d keys=%d vals=%d child=%d size=%d", n.Level, len(n.Keys), len(n.Vals), len(n.Child), n.size()))
	}
	buf := make([]byte, disk.PayloadSize)
	buf[0] = n.Level
	binary.BigEndian.PutUint16(buf[2:4], uint16(len(n.Keys)))
	off := NodeHdr
	for i := range n.Keys {
		copy(buf[off:off+KeySize], n.Keys[i][:])
		off += KeySize
		if n.Level == 0 {
			v := n.Vals[i]
			binary.BigEndian.PutUint16(buf[off:off+2], uint16(len(v)))
			off += 2
			copy(buf[off:], v)
			off += len(v)
		} else {
			binary.BigEndian.PutUint64(buf[off:off+8], n.Child[i])
			off += 8
		}
	}
	return buf[:off]
}

func (n *Node) size() int {
	if n.Level == 0 {
		s := NodeHdr
		for _, v := range n.Vals {
			s += leafOvhd + len(v)
		}
		return s
	}
	return NodeHdr + internalSz*len(n.Child)
}

func (n *Node) find(k Key) int {
	return sort.Search(len(n.Keys), func(i int) bool { return !n.Keys[i].Less(k) })
}

func (n *Node) childIndex(k Key) int {
	i := n.find(k)
	if i < len(n.Keys) && n.Keys[i].Equal(k) {
		return i
	}
	if i == 0 {
		return 0
	}
	return i - 1
}

// Get 读取键值（返回内部切片，调用方不应修改）。
func (t *Tree) Get(k Key) ([]byte, bool, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.getLocked(k)
}

func (t *Tree) getLocked(k Key) ([]byte, bool, error) {
	n := t.root
	for n.Level > 0 {
		c, err := t.load(n.Child[n.childIndex(k)])
		if err != nil {
			return nil, false, err
		}
		n = c
	}
	i := n.find(k)
	if i < len(n.Keys) && n.Keys[i].Equal(k) {
		return n.Vals[i], true, nil
	}
	return nil, false, nil
}

// Put 写入键值（同键覆盖）。
func (t *Tree) Put(k Key, v []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.putLocked(k, append([]byte(nil), v...))
}

func (t *Tree) putLocked(k Key, v []byte) error {
	path := make([]*Node, 0, 4)
	n := t.root
	n.Dirty = true
	path = append(path, n)
	for n.Level > 0 {
		idx := n.childIndex(k)
		c, err := t.load(n.Child[idx])
		if err != nil {
			return err
		}
		c.parent, c.pidx = n, idx
		c.Dirty = true
		path = append(path, c)
		n = c
	}
	i := n.find(k)
	if i < len(n.Keys) && n.Keys[i].Equal(k) {
		n.Vals[i] = v
		if err := t.rebalance(path); err != nil {
			return err
		}
		t.refreshSeparators(path)
		return nil
	}
	n.Keys = append(n.Keys, Key{})
	copy(n.Keys[i+1:], n.Keys[i:])
	n.Keys[i] = k
	n.Vals = append(n.Vals, nil)
	copy(n.Vals[i+1:], n.Vals[i:])
	n.Vals[i] = v
	if err := t.rebalance(path); err != nil {
		return err
	}
	t.refreshSeparators(path)
	return nil
}

// refreshSeparators 自底向上把子节点的首键回填到父节点的分隔键。
// 插入更小的键、分裂、合并之后都必须调用，否则查找会走到错误子树。
func (t *Tree) refreshSeparators(path []*Node) {
	for i := len(path) - 1; i >= 1; i-- {
		c, p := path[i], path[i-1]
		if c.parent != nil {
			p = c.parent
		}
		idx := c.pidx
		if idx < 0 || idx >= len(p.Keys) || len(c.Keys) == 0 {
			continue
		}
		if !p.Keys[idx].Equal(c.Keys[0]) {
			p.Keys[idx] = c.Keys[0]
			p.Dirty = true
		}
	}
}

// PutMany 批量写入（一次路径标记，减少开销）。
func (t *Tree) PutMany(kvs []struct {
	K Key
	V []byte
}) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, kv := range kvs {
		if err := t.putLocked(kv.K, append([]byte(nil), kv.V...)); err != nil {
			return err
		}
	}
	return nil
}

// rebalance 自底向上处理分裂。
func (t *Tree) rebalance(path []*Node) error {
	for i := len(path) - 1; i >= 0; i-- {
		n := path[i]
		if n.size() <= disk.PayloadSize {
			return nil
		}
		if n == t.root {
			nr := &Node{Level: n.Level + 1, Dirty: true}
			nr.Ptr = t.newVirt(nr)
			n.parent, n.pidx = nr, 0
			right := t.split(n)
			if right == nil {
				return fmt.Errorf("键值过大，单条记录超过节点容量")
			}
			right.parent, right.pidx = nr, 1
			nr.Keys = []Key{n.Keys[0], right.Keys[0]}
			nr.Child = []uint64{n.Ptr, right.Ptr}
			t.root = nr
			return nil
		}
		p := n.parent
		if p == nil {
			return fmt.Errorf("内部错误：节点缺少父指针")
		}
		right := t.split(n)
		if right == nil {
			return fmt.Errorf("键值过大，单条记录超过节点容量")
		}
		idx := n.pidx + 1
		p.Keys = append(p.Keys, Key{})
		copy(p.Keys[idx+1:], p.Keys[idx:])
		p.Keys[idx] = right.Keys[0]
		p.Child = append(p.Child, 0)
		copy(p.Child[idx+1:], p.Child[idx:])
		p.Child[idx] = right.Ptr
		right.parent, right.pidx = p, idx
		p.Dirty = true
		for j := idx + 1; j < len(p.Child); j++ {
			if ch, ok := t.lookup(p.Child[j]); ok {
				ch.pidx = j
			}
		}
	}
	return nil
}

func (t *Tree) lookup(ptr uint64) (*Node, bool) {
	if ptr >= virtBase {
		n, ok := t.virtual[ptr]
		return n, ok
	}
	n, ok := t.cache[ptr]
	return n, ok
}

func itemSize(n *Node, i int) int {
	if n.Level == 0 {
		return leafOvhd + len(n.Vals[i])
	}
	return internalSz
}

// splitPoint 按字节大小选择最优分裂点，保证两侧都放得下。
func splitPoint(n *Node) (int, bool) {
	cnt := len(n.Keys)
	prefix := make([]int, cnt+1)
	prefix[0] = NodeHdr
	for i := 0; i < cnt; i++ {
		prefix[i+1] = prefix[i] + itemSize(n, i)
	}
	total := prefix[cnt]
	best, bestDiff := 0, 1<<30
	for k := 1; k < cnt; k++ {
		l := prefix[k]
		r := NodeHdr + (total - prefix[k])
		if l > disk.PayloadSize || r > disk.PayloadSize {
			continue
		}
		d := l - r
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			bestDiff, best = d, k
		}
	}
	return best, best > 0
}

// split 把 n 的后半部分拆成新节点（新节点用虚拟块号）。失败返回 nil 表示单项过大。
func (t *Tree) split(n *Node) *Node {
	half, ok := splitPoint(n)
	if !ok {
		return nil
	}
	right := &Node{Level: n.Level, Dirty: true}
	right.Ptr = t.newVirt(right)
	right.Keys = append(right.Keys, n.Keys[half:]...)
	if n.Level == 0 {
		right.Vals = append(right.Vals, n.Vals[half:]...)
		n.Keys = n.Keys[:half]
		n.Vals = n.Vals[:half]
	} else {
		right.Child = append(right.Child, n.Child[half:]...)
		n.Keys = n.Keys[:half]
		n.Child = n.Child[:half]
		for j, c := range right.Child {
			if ch, ok := t.lookup(c); ok {
				ch.parent, ch.pidx = right, j
			}
		}
	}
	return right
}

// Delete 删除键，返回是否命中。
func (t *Tree) Delete(k Key) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	path := make([]*Node, 0, 4)
	n := t.root
	n.Dirty = true
	path = append(path, n)
	for n.Level > 0 {
		idx := n.childIndex(k)
		c, err := t.load(n.Child[idx])
		if err != nil {
			return false, err
		}
		c.parent, c.pidx = n, idx
		c.Dirty = true
		path = append(path, c)
		n = c
	}
	i := n.find(k)
	if i >= len(n.Keys) || !n.Keys[i].Equal(k) {
		return false, nil
	}
	n.Keys = append(n.Keys[:i], n.Keys[i+1:]...)
	n.Vals = append(n.Vals[:i], n.Vals[i+1:]...)
	t.fixup(path)
	return true, nil
}

var debugFixup func(msg string)

func (t *Tree) fixup(path []*Node) {
	for i := len(path) - 1; i >= 0; i-- {
		n := path[i]
		if n == t.root {
			for n.Level > 0 && len(n.Child) == 1 {
				c, err := t.load(n.Child[0])
				if err != nil {
					return
				}
				c.parent, c.pidx, c.Dirty = nil, 0, true
				t.root = c
				n = c
			}
			if n.Level > 0 && len(n.Child) == 0 {
				leaf := &Node{Level: 0, Dirty: true}
				leaf.Ptr = t.newVirt(leaf)
				t.root = leaf
			}
			continue
		}
		p := n.parent
		if p == nil {
			continue
		}
		if len(n.Keys) == 0 {
			p.Keys = append(p.Keys[:n.pidx], p.Keys[n.pidx+1:]...)
			p.Child = append(p.Child[:n.pidx], p.Child[n.pidx+1:]...)
			t.drop(n)
			t.fixParents(p)
			p.Dirty = true
			continue
		}
		if surv, idx, ok := t.tryMerge(n, p); ok {
			if idx < len(p.Keys) && len(surv.Keys) > 0 && !p.Keys[idx].Equal(surv.Keys[0]) {
				p.Keys[idx] = surv.Keys[0]
				p.Dirty = true
			}
			continue
		}
		if n.pidx < len(p.Keys) && !p.Keys[n.pidx].Equal(n.Keys[0]) {
			p.Keys[n.pidx] = n.Keys[0]
			p.Dirty = true
		}
	}
}

func (t *Tree) fixParents(p *Node) {
	if p.Level == 0 {
		return
	}
	for i, c := range p.Child {
		if ch, ok := t.lookup(c); ok {
			ch.parent, ch.pidx = p, i
		}
	}
}

func (t *Tree) drop(n *Node) {
	if n.Ptr >= virtBase {
		delete(t.virtual, n.Ptr)
	} else if n.Ptr != 0 {
		delete(t.cache, n.Ptr)
	}
	n.parent = nil
}

func (t *Tree) tryMerge(n, p *Node) (*Node, int, bool) {
	for _, ci := range []int{n.pidx + 1, n.pidx - 1} {
		if ci < 0 || ci >= len(p.Child) {
			continue
		}
		sib, ok := t.lookup(p.Child[ci])
		if !ok {
			var err error
			sib, err = t.load(p.Child[ci])
			if err != nil {
				continue
			}
		}
		sib.parent, sib.pidx = p, ci
		left, right, rmIdx, keepIdx := n, sib, ci, n.pidx
		if ci < n.pidx {
			left, right, rmIdx, keepIdx = sib, n, n.pidx, ci
		}
		if left.size()+right.size()-NodeHdr > disk.PayloadSize {
			continue
		}
		left.Keys = append(left.Keys, right.Keys...)
		if left.Level == 0 {
			left.Vals = append(left.Vals, right.Vals...)
		} else {
			left.Child = append(left.Child, right.Child...)
		}
		left.Dirty = true
		p.Keys = append(p.Keys[:rmIdx], p.Keys[rmIdx+1:]...)
		p.Child = append(p.Child[:rmIdx], p.Child[rmIdx+1:]...)
		p.Dirty = true
		t.drop(right)
		t.fixParents(p)
		return left, keepIdx, true
	}
	return nil, 0, false
}

// Scan 遍历 [lo, hi)；hi 为 nil 表示无上界。
func (t *Tree) Scan(lo Key, hi *Key, fn func(k Key, v []byte) bool) error {
	t.mu.RLock()
	defer t.mu.RUnlock()
	_, err := t.scanNode(t.root, lo, hi, fn)
	return err
}

// ScanAll 全量遍历。
func (t *Tree) ScanAll(fn func(k Key, v []byte) bool) error {
	return t.Scan(Key{}, nil, fn)
}

func (t *Tree) scanNode(n *Node, lo Key, hi *Key, fn func(k Key, v []byte) bool) (bool, error) {
	if n.Level == 0 {
		for i := n.find(lo); i < len(n.Keys); i++ {
			if hi != nil && !n.Keys[i].Less(*hi) {
				return false, nil
			}
			if !fn(n.Keys[i], n.Vals[i]) {
				return false, nil
			}
		}
		return true, nil
	}
	for i := n.childIndex(lo); i < len(n.Child); i++ {
		if hi != nil && i < len(n.Keys) && !n.Keys[i].Less(*hi) {
			return true, nil
		}
		c, err := t.load(n.Child[i])
		if err != nil {
			return false, err
		}
		cont, err := t.scanNode(c, lo, hi, fn)
		if err != nil || !cont {
			return cont, err
		}
	}
	return true, nil
}

// Commit 把脏节点自底向上写到新块，返回新根指针。
func (t *Tree) Commit(w Writer) (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	dirty := map[*Node]bool{}
	add := func(n *Node) {
		if !dirty[n] {
			dirty[n] = true
		}
		n.Dirty = true
	}
	for _, n := range t.cache {
		if n.Dirty {
			add(n)
		}
	}
	for _, n := range t.virtual {
		if n.Dirty {
			add(n)
		}
	}
	if t.root.Dirty {
		add(t.root)
	}
	for n := range dirty {
		for a := n.parent; a != nil; a = a.parent {
			add(a)
		}
	}
	list := make([]*Node, 0, len(dirty))
	for n := range dirty {
		list = append(list, n)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Level < list[j].Level })

	for _, n := range list {
		data := encodeNode(n)
		ptr, err := w.AllocWrite(data)
		if err != nil {
			return 0, err
		}
		old := n.Ptr
		n.Ptr = ptr
		n.Dirty = false
		if old >= virtBase {
			delete(t.virtual, old)
		} else if old != 0 {
			delete(t.cache, old)
		}
		t.cache[ptr] = n
		if p := n.parent; p != nil && n.pidx < len(p.Child) {
			p.Child[n.pidx] = ptr
		}
	}
	return t.root.Ptr, nil
}

// SetRoot 切换根（快照回滚），清空缓存。
func (t *Tree) SetRoot(ptr uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	buf, err := t.r.ReadNode(ptr)
	if err != nil {
		return err
	}
	n, err := decodeNode(buf, ptr)
	if err != nil {
		return err
	}
	n.parent, n.pidx = nil, 0
	t.root = n
	t.cache = map[uint64]*Node{ptr: n}
	t.virtual = map[uint64]*Node{}
	t.nextV = virtBase
	return nil
}

// RunNode 表示遍历到的节点。
type RunNode struct {
	Ptr   uint64
	Level uint8
	Keys  int
}

// WalkNodes 遍历所有节点块（去重，检测环路）。
func (t *Tree) WalkNodes(fn func(n RunNode)) error {
	t.mu.RLock()
	defer t.mu.RUnlock()
	seen := map[uint64]bool{}
	var walk func(n *Node) error
	walk = func(n *Node) error {
		if n.Ptr != 0 && n.Ptr < virtBase {
			if seen[n.Ptr] {
				return fmt.Errorf("树中出现环路：块 %d", n.Ptr)
			}
			seen[n.Ptr] = true
			fn(RunNode{Ptr: n.Ptr, Level: n.Level, Keys: len(n.Keys)})
		}
		if n.Level > 0 {
			for _, c := range n.Child {
				ch, err := t.load(c)
				if err != nil {
					return err
				}
				if err := walk(ch); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(t.root)
}

// Keys 返回有序的键集合（仅调试/小规模用）。
func (t *Tree) Keys() ([]Key, error) {
	var out []Key
	err := t.ScanAll(func(k Key, v []byte) bool {
		out = append(out, k)
		return true
	})
	return out, err
}

// Depth 返回树高。
func (t *Tree) Depth() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return int(t.root.Level) + 1
}
