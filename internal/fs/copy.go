package fs

import (
	"fmt"
	"path"
	"strings"

	"mergedrive/internal/btree"
)

// joinPath 拼接卷内路径，避免出现 "//"。
func joinPath(dir, name string) string {
	return strings.TrimSuffix(dir, "/") + "/" + name
}

// Copy 复制文件、符号链接或目录。
//
// 数据不做逐字节搬运：直接复制 extent 描述符，让两个 inode 指向同一批
// 物理块。块是不可变的，所以这是安全的；GC 只要还有任一 extent 可达就
// 不会回收。效果接近 reflink——复制 1 GiB 文件和复制 1 字节一样快。
func (fs *FS) Copy(src, dst string, recursive bool) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(src)
	if err != nil {
		return err
	}
	if in.IsDir() && !recursive {
		return fmt.Errorf("%w: %s 是目录，需要 -r", ErrIsDir, src)
	}
	// 目录不能复制进自己的子树：递归复制边遍历边往目标写，会永不停手。
	if in.IsDir() {
		sp, dp := cleanSlashPath(src), cleanSlashPath(dst)
		if sp == "/" {
			return fmt.Errorf("%w: 复制根目录请用 export", ErrInvalid)
		}
		if dp == sp || strings.HasPrefix(dp, sp+"/") {
			return fmt.Errorf("%w: 不能把目录复制到它自己的子目录里", ErrInvalid)
		}
	}
	// 目标是目录时给出可操作的提示：cp 的语义是"复制成这个名字"，
	// 用户多半是想"放进这个目录"，直接报"已存在"会让人一头雾水。
	if din, err := tx.resolve(dst); err == nil && din.IsDir() {
		hint := strings.TrimSuffix(cleanSlashPath(dst), "/") + "/" + path.Base(cleanSlashPath(src))
		return fmt.Errorf("%w: %s 是目录；要放进去请写成 %s", ErrExists, dst, hint)
	}
	if err := tx.copyTo(in, dst, recursive); err != nil {
		return err
	}
	return tx.Commit()
}

// maxCopyDepth 兜底：正常卷的目录树高远小于此值，超了说明路径构造异常。
const maxCopyDepth = 256

func (tx *Txn) copyTo(src *Inode, dst string, recursive bool) error {
	return tx.copyToDepth(src, dst, recursive, 0)
}

func (tx *Txn) copyToDepth(src *Inode, dst string, recursive bool, depth int) error {
	if depth > maxCopyDepth {
		return fmt.Errorf("%w: 目录层级过深（>%d）", ErrInvalid, maxCopyDepth)
	}
	pin, name, err := tx.resolveParent(dst)
	if err != nil {
		return err
	}
	if _, err := tx.lookup(pin.Ino, name); err == nil {
		return fmt.Errorf("%w: %s", ErrExists, dst)
	} else if err != ErrNotFound {
		return err
	}

	switch {
	case src.IsDir():
		child, err := tx.newInode(src.Mode, src.UID, src.GID)
		if err != nil {
			return err
		}
		xs, err := tx.cloneXattrs(src.Xattrs)
		if err != nil {
			return err
		}
		child.Xattrs = xs
		if err := tx.putInode(child); err != nil {
			return err
		}
		if err := tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: child.Ino, Type: TypeDir}); err != nil {
			return err
		}
		pin.Nlink++
		pin.Mtime, pin.Ctime = now(), now()
		if err := tx.putInode(pin); err != nil {
			return err
		}
		ents, err := tx.getDirents(src.Ino)
		if err != nil {
			return err
		}
		for _, e := range ents {
			sub, err := tx.getInode(e.Ino)
			if err != nil {
				return err
			}
			if err := tx.copyToDepth(sub, joinPath(dst, e.Name), recursive, depth+1); err != nil {
				return err
			}
		}
		return nil

	case src.IsSymlink():
		v, ok, err := tx.fs.tree.Get(btreeSymlinkKey(src.Ino))
		if err != nil || !ok {
			return ErrCorrupt
		}
		child, err := tx.newInode(src.Mode, src.UID, src.GID)
		if err != nil {
			return err
		}
		if err := tx.fs.tree.Put(btreeSymlinkKey(child.Ino), v); err != nil {
			return err
		}
		child.Size = uint64(len(v))
		xs, err := tx.cloneXattrs(src.Xattrs)
		if err != nil {
			return err
		}
		child.Xattrs = xs
		if err := tx.putInode(child); err != nil {
			return err
		}
		return tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: child.Ino, Type: TypeSymlink})

	default:
		child, err := tx.newInode(src.Mode, src.UID, src.GID)
		if err != nil {
			return err
		}
		child.Size = src.Size
		xs, err := tx.cloneXattrs(src.Xattrs)
		if err != nil {
			return err
		}
		child.Xattrs = xs
		lo := btreeExtentKey(src.Ino, 0)
		hi := prefixEnd(btree.TExtent, src.Ino)
		type kv struct {
			k btree.Key
			v []byte
		}
		var items []kv
		if err := tx.fs.tree.Scan(lo, &hi, func(k btree.Key, v []byte) bool {
			items = append(items, kv{k, append([]byte(nil), v...)})
			return true
		}); err != nil {
			return err
		}
		for _, it := range items {
			if err := tx.fs.tree.Put(btreeExtentKey(child.Ino, it.k.Arg()), it.v); err != nil {
				return err
			}
		}
		if err := tx.putInode(child); err != nil {
			return err
		}
		return tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: child.Ino, Type: TypeFile})
	}
}
