package fs

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"mergedrive/internal/btree"
)

// 卷内遍历的上限。查目录是给"我忘了文件放哪了"用的，不是给全盘 dump 用的：
// 撞到上限就停并告知，而不是把几百万条路径全塞进内存把机器拖死。
const (
	FindMaxHits    = 5000
	FindMaxDirs    = 200000
	FindMaxDepth   = 64
	FindPatternMax = 128
)

// FindHit 是一条查找结果。
type FindHit struct {
	Path  string `json:"path"`
	Ino   uint64 `json:"ino"`
	Size  uint64 `json:"size"`
	Dir   bool   `json:"dir"`
	Mtime int64  `json:"mtime"`
}

// FindOpts 控制 Find 的匹配口径。
type FindOpts struct {
	Pattern    string // 名字匹配；不带 * 或 ? 就按"包含"处理
	IgnoreCase bool
	FilesOnly  bool
	DirsOnly   bool
	Max        int
}

// walkTree 从某个树的根 inode 出发做广度优先遍历。
// fn 返回 false 表示"停下"（命中上限等）。
func walkTree(t *btree.Tree, rootIno uint64, maxDirs, maxDepth int,
	fn func(p string, in *Inode) bool) error {
	type item struct {
		ino   uint64
		path  string
		depth int
	}
	queue := []item{{ino: rootIno, path: "/"}}
	dirs := 0
	for len(queue) > 0 {
		it := queue[0]
		queue = queue[1:]
		in, err := getInodeAt(t, it.ino)
		if err != nil {
			// 单条坏记录不该让整次查找失败（镜像可能是手工造出来的）
			continue
		}
		if !fn(it.path, in) {
			return nil
		}
		if !in.IsDir() || it.depth >= maxDepth {
			continue
		}
		dirs++
		if dirs > maxDirs {
			return errTooManyDirs
		}
		ents, err := direntsAt(t, it.ino)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if e.Name == "" || strings.Contains(e.Name, "/") {
				continue
			}
			child := it.path
			if !strings.HasSuffix(child, "/") {
				child += "/"
			}
			queue = append(queue, item{ino: e.Ino, path: child + e.Name, depth: it.depth + 1})
		}
	}
	return nil
}

var errTooManyDirs = errors.New("目录数量超过上限，请缩小范围")

func getInodeAt(t *btree.Tree, ino uint64) (*Inode, error) {
	v, ok, err := t.Get(btreeInodeKey(ino))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrNotFound
	}
	return decodeInode(ino, v)
}

func direntsAt(t *btree.Tree, dir uint64) ([]DirEntry, error) {
	var out []DirEntry
	lo := btree.MakeKey(btree.TDirent, dir, 0)
	hi := prefixEnd(btree.TDirent, dir)
	err := t.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
		es, err := decodeDirents(v)
		if err != nil {
			return false
		}
		out = append(out, es...)
		return true
	})
	return out, err
}

// matchName 支持 * 与 ? 的通配；没有通配符就按"包含"处理（比通配更符合直觉）。
func matchName(pattern, name string, ignoreCase bool) bool {
	if ignoreCase {
		pattern = strings.ToLower(pattern)
		name = strings.ToLower(name)
	}
	if !strings.ContainsAny(pattern, "*?") {
		return strings.Contains(name, pattern)
	}
	ok, err := path.Match(pattern, name)
	return err == nil && ok
}

// Find 在卷内按名字查找。
func (fs *FS) Find(opt FindOpts) ([]FindHit, error) {
	if opt.Pattern == "" {
		return nil, fmt.Errorf("%w: 请给出要找的名字（或 * 通配）", ErrInvalid)
	}
	if len(opt.Pattern) > FindPatternMax {
		return nil, fmt.Errorf("%w: 关键词太长（上限 %d 字节）", ErrInvalid, FindPatternMax)
	}
	if opt.Max <= 0 || opt.Max > FindMaxHits {
		opt.Max = FindMaxHits
	}
	tx := fs.BeginRead()
	defer tx.Abort()
	var hits []FindHit
	var stopErr error
	err := walkTree(fs.tree, 1, FindMaxDirs, FindMaxDepth, func(p string, in *Inode) bool {
		if p == "/" {
			return true
		}
		if in.IsDir() && opt.FilesOnly {
			return true
		}
		if !in.IsDir() && opt.DirsOnly {
			return true
		}
		if !matchName(opt.Pattern, path.Base(p), opt.IgnoreCase) {
			return true
		}
		hits = append(hits, FindHit{Path: p, Ino: in.Ino, Size: in.Size, Dir: in.IsDir(), Mtime: in.Mtime})
		if len(hits) >= opt.Max {
			stopErr = fmt.Errorf("命中已到上限 %d 条，结果可能不全", opt.Max)
			return false
		}
		return true
	})
	if err != nil {
		return hits, err
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Path < hits[j].Path })
	return hits, stopErr
}

// DiffKind 是快照差异的类型。
type DiffKind byte

const (
	DiffAdded    DiffKind = '+'
	DiffRemoved  DiffKind = '-'
	DiffModified DiffKind = '~'
)

// DiffEntry 是一条差异。
type DiffEntry struct {
	Path    string   `json:"path"`
	Kind    DiffKind `json:"kind"`
	OldSize uint64   `json:"oldSize"`
	NewSize uint64   `json:"newSize"`
	OldMode uint32   `json:"oldMode"`
	NewMode uint32   `json:"newMode"`
}

func (d DiffEntry) KindString() string {
	switch d.Kind {
	case DiffAdded:
		return "新增"
	case DiffRemoved:
		return "删除"
	default:
		return "修改"
	}
}

const DiffMaxEntries = 200000

// DiffSnapshot 比较某个快照与当前卷内容。
//
// 快照的根指针指向当年那棵树的根块，所以这里另开一棵只读树去读它，
// 不动 fs.tree（否则并发读会看到根被临时换掉）。
func (fs *FS) DiffSnapshot(id uint64) ([]DiffEntry, error) {
	snaps, err := fs.Snapshots()
	if err != nil {
		return nil, err
	}
	var target *Snapshot
	for _, s := range snaps {
		if s.ID == id {
			target = s
		}
	}
	if target == nil {
		return nil, fmt.Errorf("快照 #%d 不存在", id)
	}
	oldTree, err := btree.Open(fs, target.Root)
	if err != nil {
		return nil, fmt.Errorf("快照 #%d 的树打不开: %w", id, err)
	}
	collect := func(t *btree.Tree) (map[string]*Inode, error) {
		m := make(map[string]*Inode, 1024)
		n := 0
		err := walkTree(t, 1, FindMaxDirs, FindMaxDepth, func(p string, in *Inode) bool {
			if p == "/" {
				return true
			}
			n++
			if n > DiffMaxEntries {
				return false
			}
			m[p] = in
			return true
		})
		return m, err
	}
	oldM, err := collect(oldTree)
	if err != nil {
		return nil, err
	}
	newM, err := collect(fs.tree)
	if err != nil {
		return nil, err
	}
	var out []DiffEntry
	for p, o := range oldM {
		n, ok := newM[p]
		if !ok {
			out = append(out, DiffEntry{Path: p, Kind: DiffRemoved, OldSize: o.Size, OldMode: o.Mode})
			continue
		}
		// 目录的 mtime 只要往里加个文件就变，报出来等于把"子项变化"重复说一遍。
		// 目录只在权限变了或文件/目录性质对调时才算差异。
		if o.IsDir() || n.IsDir() {
			if o.IsDir() != n.IsDir() || o.Mode != n.Mode {
				out = append(out, DiffEntry{Path: p, Kind: DiffModified,
					OldSize: o.Size, NewSize: n.Size, OldMode: o.Mode, NewMode: n.Mode})
			}
			continue
		}
		if o.Size != n.Size || o.Mtime != n.Mtime || o.Mode != n.Mode {
			out = append(out, DiffEntry{Path: p, Kind: DiffModified,
				OldSize: o.Size, NewSize: n.Size, OldMode: o.Mode, NewMode: n.Mode})
		}
	}
	for p, n := range newM {
		if _, ok := oldM[p]; !ok {
			out = append(out, DiffEntry{Path: p, Kind: DiffAdded, NewSize: n.Size, NewMode: n.Mode})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// UsageResult 是一个目录/文件的占用统计。
type UsageResult struct {
	Bytes uint64 // 文件总字节（目录本身不占数据块）
	Files uint64
	Dirs  uint64
	Links uint64
}

// Usage 递归统计路径下的占用。给文件就只统计它自己；给目录就汇总整棵子树。
func (fs *FS) Usage(path string) (*UsageResult, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.resolve(path)
	if err != nil {
		return nil, err
	}
	res := &UsageResult{}
	sum := func(in *Inode) {
		switch in.Type() {
		case TypeDir:
			res.Dirs++
		case TypeSymlink:
			res.Links++
		default:
			res.Files++
			res.Bytes += in.Size
		}
	}
	if !in.IsDir() {
		sum(in)
		return res, nil
	}
	// walkTree 会先把根目录本身喂给回调，再往下递归，根目录只计一次。
	err = walkTree(tx.fs.tree, in.Ino, FindMaxDirs, FindMaxDepth, func(p string, child *Inode) bool {
		sum(child)
		return true
	})
	return res, err
}
