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

	"mergedrive/internal/disk"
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
	path := []*Node{t.root}
	t.root.Dirty = true
	n := t.root
	for n.Level > 0 {
		idx := n.childIndex(k)
		c, err := t.load(n.Child[idx])
		if err != nil {
			return err
		}
		c.Dirty = true
		path = append(path, c)
		n = c
	}
	i := n.find(k)
	if i < len(n.Keys) && n.Keys[i].Equal(k) {
		n.Vals[i] = v
	} else {
		n.Keys = append(n.Keys, Key{})
		copy(n.Keys[i+1:], n.Keys[i:])
		n.Keys[i] = k
		n.Vals = append(n.Vals, nil)
		copy(n.Vals[i+1:], n.Vals[i:])
		n.Vals[i] = v
	}
	return t.rebalance(path)
}

// PutMany 批量写入。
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

// rebalance 自底向上处理溢出：把超限节点按顺序切成若干块（每块都装得下），
// 整体替换父节点里的原位置；父节点若因此超限就继续向上，必要时加一层新根。
//
// 之所以不是"二分一刀"：一条记录本身可能很大（例如带十几 KB 扩展属性的 inode
// 记录），大记录落在节点中间时两侧都不合尺寸，必须切成多于两块。
func (t *Tree) rebalance(path []*Node) error {
	for i := len(path) - 1; i >= 0; i-- {
		n := path[i]
		if i > 0 && len(n.Keys) > 0 {
			p := path[i-1]
			if idx := childIndex(p, n.Ptr); idx >= 0 && idx < len(p.Keys) && !p.Keys[idx].Equal(n.Keys[0]) {
				p.Keys[idx] = n.Keys[0]
				p.Dirty = true
			}
		}
		if n.size() <= disk.PayloadSize {
			continue
		}
		parts, err := t.splitNode(n)
		if err != nil {
			return err
		}
		if i == 0 {
			nr := &Node{Level: n.Level + 1, Dirty: true}
			nr.Ptr = t.newVirt(nr)
			nr.Keys = make([]Key, len(parts))
			nr.Child = make([]uint64, len(parts))
			for j, part := range parts {
				nr.Keys[j] = part.Keys[0]
				nr.Child[j] = part.Ptr
			}
			t.root = nr
			path = []*Node{nr}
			i = 1
			continue
		}
		p := path[i-1]
		idx := childIndex(p, n.Ptr)
		if idx < 0 {
			return fmt.Errorf("内部错误：父节点里找不到子块 %d", n.Ptr)
		}
		kids := make([]uint64, 0, len(p.Child)+len(parts)-1)
		keys := make([]Key, 0, len(p.Keys)+len(parts)-1)
		kids = append(kids, p.Child[:idx]...)
		keys = append(keys, p.Keys[:idx]...)
		for _, part := range parts {
			kids = append(kids, part.Ptr)
			keys = append(keys, part.Keys[0])
		}
		kids = append(kids, p.Child[idx+1:]...)
		keys = append(keys, p.Keys[idx+1:]...)
		p.Child, p.Keys = kids, keys
		p.Dirty = true
	}
	return nil
}

// splitNode 把超限节点按顺序切成若干块，第一块复用 n 本身（保留块号）。
func (t *Tree) splitNode(n *Node) ([]*Node, error) {
	keys := append([]Key(nil), n.Keys...)
	var vals [][]byte
	var kids []uint64
	if n.Level == 0 {
		vals = append([][]byte(nil), n.Vals...)
	} else {
		kids = append([]uint64(nil), n.Child...)
	}
	var parts []*Node
	for i := 0; i < len(keys); {
		part := n
		if len(parts) > 0 {
			part = &Node{Level: n.Level}
			part.Ptr = t.newVirt(part)
		}
		part.Keys, part.Vals, part.Child = nil, nil, nil
		size := NodeHdr
		for i < len(keys) {
			isz := internalSz
			if n.Level == 0 {
				isz = leafOvhd + len(vals[i])
			}
			if size+isz > disk.PayloadSize {
				if len(part.Keys) == 0 {
					return nil, fmt.Errorf("单条记录 %d 字节，超过节点容量 %d", isz, disk.PayloadSize)
				}
				break
			}
			part.Keys = append(part.Keys, keys[i])
			if n.Level == 0 {
				part.Vals = append(part.Vals, vals[i])
			} else {
				part.Child = append(part.Child, kids[i])
			}
			size += isz
			i++
		}
		part.Dirty = true
		parts = append(parts, part)
	}
	return parts, nil
}

// childIndex 返回子块在父节点 Child 里的下标，找不到返回 -1。
func childIndex(p *Node, ptr uint64) int {
	for i, c := range p.Child {
		if c == ptr {
			return i
		}
	}
	return -1
}

// Delete 删除键，返回是否命中。
func (t *Tree) Delete(k Key) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	path := []*Node{t.root}
	t.root.Dirty = true
	n := t.root
	for n.Level > 0 {
		idx := n.childIndex(k)
		c, err := t.load(n.Child[idx])
		if err != nil {
			return false, err
		}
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
	for j := len(path) - 1; j >= 1; j-- {
		c, p := path[j], path[j-1]
		idx := childIndex(p, c.Ptr)
		if idx < 0 {
			return true, nil
		}
		if len(c.Keys) == 0 {
			p.Child = append(p.Child[:idx], p.Child[idx+1:]...)
			p.Keys = append(p.Keys[:idx], p.Keys[idx+1:]...)
			t.drop(c)
		} else if idx < len(p.Keys) && !p.Keys[idx].Equal(c.Keys[0]) {
			p.Keys[idx] = c.Keys[0]
		}
		p.Dirty = true
	}
	for t.root.Level > 0 {
		if len(t.root.Child) == 1 {
			c, err := t.load(t.root.Child[0])
			if err != nil {
				return true, err
			}
			c.Dirty = true
			t.root = c
			continue
		}
		if len(t.root.Child) == 0 {
			leaf := &Node{Level: 0, Dirty: true}
			leaf.Ptr = t.newVirt(leaf)
			t.root = leaf
		}
		break
	}
	return true, nil
}

// drop 把节点从缓存里摘掉。
func (t *Tree) drop(n *Node) {
	if n.Ptr >= virtBase {
		delete(t.virtual, n.Ptr)
	} else if n.Ptr != 0 {
		delete(t.cache, n.Ptr)
	}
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
//
// 自底向上写、父节点最后写，保证父节点里的子块号一定是最新的；
// 只有真正变动的节点（自身脏或子节点换了块）才会落盘。
func (t *Tree) Commit(w Writer) (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var write func(n *Node) (uint64, bool, error)
	write = func(n *Node) (uint64, bool, error) {
		changed := n.Dirty
		if n.Level > 0 {
			for i := range n.Child {
				ch, err := t.load(n.Child[i])
				if err != nil {
					return 0, false, err
				}
				ptr, chMoved, err := write(ch)
				if err != nil {
					return 0, false, err
				}
				if chMoved {
					n.Child[i] = ptr
					changed = true
				}
			}
		}
		if !changed && n.Ptr != 0 && n.Ptr < virtBase {
			return n.Ptr, false, nil
		}
		data := encodeNode(n)
		ptr, err := w.AllocWrite(data)
		if err != nil {
			return 0, false, err
		}
		if n.Ptr >= virtBase {
			delete(t.virtual, n.Ptr)
		} else if n.Ptr != 0 {
			delete(t.cache, n.Ptr)
		}
		n.Ptr, n.Dirty = ptr, false
		t.cache[ptr] = n
		return ptr, true, nil
	}
	ptr, _, err := write(t.root)
	if err != nil {
		return 0, err
	}
	t.root.Ptr = ptr
	t.virtual = map[uint64]*Node{}
	return ptr, nil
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
