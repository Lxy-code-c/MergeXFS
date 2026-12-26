package fs

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"mergedrive/internal/btree"
)

// resolve 解析路径，支持 "." 与 ".."（用目录栈维护）。
// 路径中间的目录软链会被跟随；最后一段若是软链则原样返回，
// 让 stat/Readlink 能看到链接本身。
func (tx *Txn) resolve(p string) (*Inode, error) {
	stack := []uint64{1}
	cur := "/"
	hops := 0
	segs := splitPath(p)
	i := 0
	for i < len(segs) {
		seg := segs[i]
		if seg == ".." {
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			cur = path.Dir(strings.TrimSuffix(cur, "/"))
			i++
			continue
		}
		dir := stack[len(stack)-1]
		din, err := tx.getInode(dir)
		if err != nil {
			return nil, err
		}
		if !din.IsDir() {
			return nil, fmt.Errorf("%w: %s", ErrNotDir, p)
		}
		child, err := tx.lookup(dir, seg)
		if err != nil {
			return nil, err
		}
		// 仅跟随中间段的软链；最后一段保留链接本体。
		if child.IsSymlink() && i < len(segs)-1 {
			hops++
			if hops > maxSymlinkHops {
				return nil, ErrSymlinkCycle
			}
			v, ok, err := tx.fs.tree.Get(btreeSymlinkKey(child.Ino))
			if err != nil || !ok {
				return nil, ErrCorrupt
			}
			t := string(v)
			if !path.IsAbs(t) {
				t = path.Join(cur, t)
			}
			t = path.Clean(t)
			segs = append(splitPath(t), segs[i+1:]...)
			stack = []uint64{1}
			cur = "/"
			i = 0
			continue
		}
		stack = append(stack, child.Ino)
		cur = path.Clean(path.Join(cur, seg))
		i++
	}
	return tx.getInode(stack[len(stack)-1])
}

func (tx *Txn) createFile(path string, mode uint32, uid, gid uint32) (*Inode, error) {
	pin, name, err := tx.resolveParent(path)
	if err != nil {
		return nil, err
	}
	in, err := tx.newInode(mode, uid, gid)
	if err != nil {
		return nil, err
	}
	if err := tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: in.Ino, Type: in.Type()}); err != nil {
		return nil, err
	}
	pin.Mtime, pin.Ctime = now(), now()
	if err := tx.putInode(pin); err != nil {
		return nil, err
	}
	return in, nil
}

// ---- 对外目录操作 ----

// Mkdir 创建目录。
func (fs *FS) Mkdir(path string, mode uint32) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	if mode == 0 {
		mode = 0o755
	}
	pin, name, err := tx.resolveParent(path)
	if err != nil {
		return err
	}
	if _, err := tx.lookup(pin.Ino, name); err == nil {
		if fs.casefold() {
			if stored, ok := tx.storedName(pin.Ino, name); ok && stored != name {
				return fmt.Errorf("%w: 本卷不区分大小写，已有 %q", ErrExists, stored)
			}
		}
		return ErrExists
	}
	in, err := tx.newInode(0o040000|mode, 0, 0)
	if err != nil {
		return err
	}
	if err := tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: in.Ino, Type: TypeDir}); err != nil {
		return err
	}
	pin.Nlink++
	pin.Mtime, pin.Ctime = now(), now()
	if err := tx.putInode(pin); err != nil {
		return err
	}
	return tx.Commit()
}

// Create 创建（或截断）普通文件。
func (fs *FS) Create(path string, mode uint32) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	if mode == 0 {
		mode = 0o644
	}
	in, err := tx.resolve(path)
	if err == nil {
		if in.IsDir() {
			return ErrIsDir
		}
		// 以前这里直接 return Truncate(...)：事务没提交，defer 里 Abort 把截断丢掉了，
		// 于是 Create 一个已存在的文件静默什么都不做（O_CREAT|O_TRUNC 语义没实现）。
		if err := tx.Truncate(in, 0); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err != ErrNotFound {
		return err
	}
	if _, err := tx.createFile(path, 0o100000|mode, 0, 0); err != nil {
		return err
	}
	return tx.Commit()
}

// Remove 删除文件或空目录。
func (fs *FS) Remove(path string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	pin, name, err := tx.resolveParent(path)
	if err != nil {
		return err
	}
	in, err := tx.lookup(pin.Ino, name)
	if err != nil {
		return err
	}
	if in.IsDir() {
		ents, err := tx.getDirents(in.Ino)
		if err != nil {
			return err
		}
		if len(ents) > 0 {
			return ErrNotEmpty
		}
		pin.Nlink--
	}
	if err := tx.removeDirent(pin.Ino, name); err != nil {
		return err
	}
	if err := tx.deleteInode(in); err != nil {
		return err
	}
	pin.Mtime, pin.Ctime = now(), now()
	if err := tx.putInode(pin); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveAll 递归删除（目录连同内容）。不跟随符号链接，符号链接本身当文件删。
// 不像 ListTree 那样在 32 层截断：深层目录也要删干净，否则最后一步 Remove 会报"目录非空"，
// 用户看到的是"rm -r 删不掉"这种最难解释的现象。
func (fs *FS) RemoveAll(path string) error {
	var walk func(p string, depth int) error
	walk = func(p string, depth int) error {
		if depth > 512 {
			return fmt.Errorf("%w: 目录层级过深（>512），可能成环", ErrInvalid)
		}
		in, err := fs.Stat(p)
		if errors.Is(err, ErrNotFound) {
			return nil // 边删边被别人删掉：幂等
		}
		if err != nil {
			return err
		}
		if !in.IsDir() {
			if err := fs.Remove(p); err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			return nil
		}
		ents, err := fs.List(p)
		if err != nil {
			return err
		}
		for _, e := range ents {
			if err := walk(strings.TrimSuffix(p, "/")+"/"+e.Name, depth+1); err != nil {
				return err
			}
		}
		if err := fs.Remove(p); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		return nil
	}
	return walk(path, 0)
}

// deleteInode 删除 inode 及其数据/链接内容。
func (tx *Txn) deleteInode(in *Inode) error {
	if err := tx.writable(); err != nil {
		return err
	}
	// 目录的 nlink 天生是 2（"." 和父目录里的那一项），且不允许硬链接，
	// 所以目录被摘除目录项后必须直接删除 inode，不能按 nlink 判断——
	// 否则每 rm -r 掉一个带子目录的目录就会留下一个孤儿 inode。
	if in.Nlink > 1 && !in.IsDir() {
		in.Nlink--
		in.Ctime = now()
		return tx.putInode(in)
	}
	return tx.deleteInodeForce(in)
}

// deleteInodeForce 无条件删除 inode（含 extent 键、符号链接目标）。
// 供 fsck 清理孤儿 inode 使用：孤儿没有目录项，nlink 已经不可信。
func (tx *Txn) deleteInodeForce(in *Inode) error {
	fs := tx.fs
	lo := btree.MakeKey(btree.TExtent, in.Ino, 0)
	hi := prefixEnd(btree.TExtent, in.Ino)
	var keys []btree.Key
	if err := fs.tree.Scan(lo, &hi, func(k btree.Key, _ []byte) bool {
		keys = append(keys, k)
		return true
	}); err != nil {
		return err
	}
	for _, k := range keys {
		if _, err := fs.tree.Delete(k); err != nil {
			return err
		}
	}
	if _, err := fs.tree.Delete(btreeSymlinkKey(in.Ino)); err != nil {
		return err
	}
	if err := tx.deleteXattrsChunks(in); err != nil {
		return err
	}
	_, err := fs.tree.Delete(btreeInodeKey(in.Ino))
	return err
}

// cleanSlashPath 规范化卷内路径，供"是否移动进自己的子树"判断使用。
// resolve() 本身也是纯词法解析（".." 直接弹栈），所以两者语义一致。
func cleanSlashPath(p string) string {
	c := path.Clean("/" + strings.TrimPrefix(p, "/"))
	return c
}

// Rename 重命名/移动。
func (fs *FS) Rename(oldPath, newPath string) error {
	// 同一路径改名是纯空操作：直接返回，不开事务、不写日志/超级块，
	// 避免一次冗余 mv 也 bump 一代、留一条空事务日志。
	if cleanSlashPath(oldPath) == cleanSlashPath(newPath) {
		return nil
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	opin, oname, err := tx.resolveParent(oldPath)
	if err != nil {
		return err
	}
	in, err := tx.lookup(opin.Ino, oname)
	if err != nil {
		return err
	}
	npin, nname, err := tx.resolveParent(newPath)
	if err != nil {
		return err
	}
	if opin.Ino == npin.Ino && oname == nname {
		return tx.Commit()
	}
	// 目录不能移动到自己（或自己的后代）里面：否则整棵子树会从树上掉下来。
	if in.IsDir() {
		op, np := cleanSlashPath(oldPath), cleanSlashPath(newPath)
		if np == op || strings.HasPrefix(np, op+"/") {
			return fmt.Errorf("%w: 不能把目录移动到它自己的子目录里", ErrInvalid)
		}
	}
	// 目标已存在则覆盖（目录必须为空）
	if old, err := tx.lookup(npin.Ino, nname); err == nil {
		if old.IsDir() {
			return fmt.Errorf("%w: 目标是已存在的目录 %s（要放进去就写 /目录/名字）", ErrExists, newPath)
		}
		if err := tx.deleteInode(old); err != nil {
			return err
		}
		// 目标目录项必须一并删掉，否则 addDirent 会撞到同名旧项
		// （旧项指向已被回收的 inode，留着就是一条死链接）。
		if err := tx.removeDirent(npin.Ino, nname); err != nil {
			return err
		}
	} else if err != ErrNotFound {
		return err
	}
	if err := tx.removeDirent(opin.Ino, oname); err != nil {
		return err
	}
	if err := tx.addDirent(npin.Ino, DirEntry{Name: nname, Ino: in.Ino, Type: in.Type()}); err != nil {
		return err
	}
	// 目录移动需要维护父目录链接数
	if in.IsDir() && opin.Ino != npin.Ino {
		opin.Nlink--
		npin.Nlink++
	}
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return err
	}
	opin.Mtime, opin.Ctime = now(), now()
	if err := tx.putInode(opin); err != nil {
		return err
	}
	if npin.Ino != opin.Ino {
		npin.Mtime, npin.Ctime = now(), now()
		if err := tx.putInode(npin); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Link 创建硬链接。
func (fs *FS) Link(oldPath, newPath string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(oldPath)
	if err != nil {
		return err
	}
	if in.IsDir() {
		return fmt.Errorf("%w: 不允许目录硬链接", ErrInvalid)
	}
	pin, name, err := tx.resolveParent(newPath)
	if err != nil {
		return err
	}
	if _, err := tx.lookup(pin.Ino, name); err == nil {
		if fs.casefold() {
			if stored, ok := tx.storedName(pin.Ino, name); ok && stored != name {
				return fmt.Errorf("%w: 本卷不区分大小写，已有 %q", ErrExists, stored)
			}
		}
		return ErrExists
	}
	if err := tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: in.Ino, Type: in.Type()}); err != nil {
		return err
	}
	in.Nlink++
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return err
	}
	return tx.Commit()
}

// Symlink 创建符号链接。
func (fs *FS) Symlink(target, linkPath string) error {
	if target == "" {
		return fmt.Errorf("%w: 符号链接目标不能为空", ErrInvalid)
	}
	if len(target) > MaxSymlinkTarget {
		return fmt.Errorf("符号链接目标过长: %d 字节，上限 %d 字节", len(target), MaxSymlinkTarget)
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	pin, name, err := tx.resolveParent(linkPath)
	if err != nil {
		return err
	}
	if _, err := tx.lookup(pin.Ino, name); err == nil {
		if fs.casefold() {
			if stored, ok := tx.storedName(pin.Ino, name); ok && stored != name {
				return fmt.Errorf("%w: 本卷不区分大小写，已有 %q", ErrExists, stored)
			}
		}
		return ErrExists
	}
	in, err := tx.newInode(0o120000|0o777, 0, 0)
	if err != nil {
		return err
	}
	if err := fs.tree.Put(btreeSymlinkKey(in.Ino), []byte(target)); err != nil {
		return err
	}
	in.Size = uint64(len(target))
	if err := tx.putInode(in); err != nil {
		return err
	}
	if err := tx.addDirent(pin.Ino, DirEntry{Name: name, Ino: in.Ino, Type: TypeSymlink}); err != nil {
		return err
	}
	return tx.Commit()
}

// Chmod 修改权限。
func (fs *FS) Chmod(path string, mode uint32) error {
	return fs.updateInode(path, func(in *Inode) {
		in.Mode = (in.Mode & 0o170000) | (mode & 0o7777)
		in.Ctime = now()
	})
}

// Chown 修改属主。
func (fs *FS) Chown(path string, uid, gid uint32) error {
	return fs.updateInode(path, func(in *Inode) {
		in.UID, in.GID = uid, gid
		in.Ctime = now()
	})
}

// Utimens 更新时间戳（纳秒；传 0 表示不变）。
func (fs *FS) Utimens(path string, atime, mtime int64) error {
	return fs.updateInode(path, func(in *Inode) {
		if atime != 0 {
			in.Atime = atime
		}
		if mtime != 0 {
			in.Mtime = mtime
		}
		in.Ctime = now()
	})
}

func (fs *FS) updateInode(path string, fn func(*Inode)) error {
	return fs.updateInodeE(path, func(in *Inode) error {
		fn(in)
		return nil
	})
}

// updateInodeE 与 updateInode 相同，但允许修改函数返回错误，
// 这样参数校验不通过时整个事务直接回滚，不会写坏已有元数据。
func (fs *FS) updateInodeE(path string, fn func(*Inode) error) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(path)
	if err != nil {
		return err
	}
	if err := fn(in); err != nil {
		return err
	}
	if err := tx.putInode(in); err != nil {
		return err
	}
	return tx.Commit()
}

// SetXattr / GetXattr / ListXattr / RemoveXattr
func (fs *FS) SetXattr(path, name string, value []byte) error {
	if name == "" || len(name) > MaxNameLen {
		return fmt.Errorf("%w: 扩展属性名长度 1–%d 字节", ErrInvalid, MaxNameLen)
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(path)
	if err != nil {
		return err
	}
	if err := tx.setXattrCore(in, name, value); err != nil {
		return err
	}
	if err := tx.putInode(in); err != nil {
		return err
	}
	return tx.Commit()
}

func (fs *FS) GetXattr(path, name string) ([]byte, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.resolve(path)
	if err != nil {
		return nil, err
	}
	for _, x := range in.Xattrs {
		if x.Name == name {
			return tx.getXattrValue(x)
		}
	}
	return nil, ErrNotFound
}

func (fs *FS) RemoveXattr(path, name string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(path)
	if err != nil {
		return err
	}
	if err := tx.removeXattrCore(in, name); err != nil {
		return err
	}
	if err := tx.putInode(in); err != nil {
		return err
	}
	return tx.Commit()
}

// TruncatePath 按路径截断。
func (fs *FS) TruncatePath(path string, size int64) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.resolve(path)
	if err != nil {
		return err
	}
	if err := tx.Truncate(in, size); err != nil {
		return err
	}
	return tx.Commit()
}

// MkdirAll 递归创建目录。
func (fs *FS) MkdirAll(path string, mode uint32) error {
	segs := splitPath(path)
	cur := ""
	for _, s := range segs {
		cur += "/" + s
		if _, err := fs.Stat(cur); err == nil {
			continue
		}
		if err := fs.Mkdir(cur, mode); err != nil && err != ErrExists {
			return err
		}
	}
	return nil
}

// ListTree 递归列出（调试用）。
func (fs *FS) ListTree(path string) ([]string, error) {
	var out []string
	var walk func(p string, depth int) error
	walk = func(p string, depth int) error {
		ents, err := fs.List(p)
		if err != nil {
			return err
		}
		for _, e := range ents {
			full := strings.TrimSuffix(p, "/") + "/" + e.Name
			out = append(out, full)
			if e.Type == TypeDir && depth < 32 {
				if err := walk(full, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(path, 0); err != nil {
		return nil, err
	}
	return out, nil
}
