package fs

// 本文件提供基于 inode 号的接口，供 FUSE/其他宿主适配层调用。

import "fmt"

// ExtentInfo 是对外暴露的数据块描述（诊断用）。
type ExtentInfo struct {
	Phys      [2]uint64
	Nrep      uint8
	Comp      uint8
	RawLen    uint32
	StoredLen uint32
}

// ExtentAt 返回某文件的第 chunk 条的物理块信息。
func (tx *Txn) ExtentAt(ino, chunk uint64) (*ExtentInfo, bool, error) {
	e, ok, err := tx.getExtent(ino, chunk)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &ExtentInfo{Phys: e.Phys, Nrep: e.Nrep, Comp: e.Comp, RawLen: e.RawLen, StoredLen: e.StoredLen}, true, nil
}

// Inode 在事务内按 inode 号取元数据（批量写入时用）。
func (tx *Txn) Inode(ino uint64) (*Inode, error) { return tx.getInode(ino) }

// StatIno 按 inode 号取元数据。
func (fs *FS) StatIno(ino uint64) (*Inode, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	return tx.getInode(ino)
}

// ListIno 按 inode 号列目录。
func (fs *FS) ListIno(ino uint64) ([]DirEntry, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.getInode(ino)
	if err != nil {
		return nil, err
	}
	if !in.IsDir() {
		return nil, ErrNotDir
	}
	return tx.getDirents(ino)
}

// LookupIn 在目录中查名字。
func (fs *FS) LookupIn(dir uint64, name string) (*Inode, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	return tx.lookup(dir, name)
}

// CreateIn 在目录中创建普通文件（存在则返回已有）。
func (fs *FS) CreateIn(dir uint64, name string, mode uint32) (*Inode, error) {
	if mode == 0 {
		mode = 0o644
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	if in, err := tx.lookup(dir, name); err == nil {
		return in, tx.Commit()
	}
	in, err := tx.newInode(0o100000|mode&0o7777, 0, 0)
	if err != nil {
		return nil, err
	}
	if err := tx.addDirent(dir, DirEntry{Name: name, Ino: in.Ino, Type: TypeFile}); err != nil {
		return nil, err
	}
	if err := tx.touchDir(dir); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return in, nil
}

func (tx *Txn) touchDir(dir uint64) error {
	d, err := tx.getInode(dir)
	if err != nil {
		return err
	}
	d.Mtime, d.Ctime = now(), now()
	return tx.putInode(d)
}

// MkdirIn 在目录中创建子目录。
func (fs *FS) MkdirIn(dir uint64, name string, mode uint32) (*Inode, error) {
	if mode == 0 {
		mode = 0o755
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	if _, err := tx.lookup(dir, name); err == nil {
		return nil, ErrExists
	}
	in, err := tx.newInode(0o040000|mode&0o7777, 0, 0)
	if err != nil {
		return nil, err
	}
	if err := tx.addDirent(dir, DirEntry{Name: name, Ino: in.Ino, Type: TypeDir}); err != nil {
		return nil, err
	}
	d, err := tx.getInode(dir)
	if err != nil {
		return nil, err
	}
	d.Nlink++
	d.Mtime, d.Ctime = now(), now()
	if err := tx.putInode(d); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return in, nil
}

// UnlinkIn 删除目录项（FUSE 的 unlink/rmdir 已做过类型与空目录检查）。
func (fs *FS) UnlinkIn(dir uint64, name string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.lookup(dir, name)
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
		d, err := tx.getInode(dir)
		if err != nil {
			return err
		}
		d.Nlink--
		if err := tx.putInode(d); err != nil {
			return err
		}
	}
	if err := tx.removeDirent(dir, name); err != nil {
		return err
	}
	if err := tx.deleteInode(in); err != nil {
		return err
	}
	if err := tx.touchDir(dir); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameIn 在同一或不同目录之间改名。
func (fs *FS) RenameIn(dir uint64, name string, newDir uint64, newName string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.lookup(dir, name)
	if err != nil {
		return err
	}
	if old, err := tx.lookup(newDir, newName); err == nil {
		if old.IsDir() {
			ents, err := tx.getDirents(old.Ino)
			if err != nil {
				return err
			}
			if len(ents) > 0 {
				return ErrNotEmpty
			}
			d, err := tx.getInode(newDir)
			if err != nil {
				return err
			}
			d.Nlink--
			if err := tx.putInode(d); err != nil {
				return err
			}
		}
		if err := tx.deleteInode(old); err != nil {
			return err
		}
	}
	if err := tx.removeDirent(dir, name); err != nil {
		return err
	}
	if err := tx.addDirent(newDir, DirEntry{Name: newName, Ino: in.Ino, Type: in.Type()}); err != nil {
		return err
	}
	if in.IsDir() && dir != newDir {
		d, err := tx.getInode(dir)
		if err != nil {
			return err
		}
		d.Nlink--
		if err := tx.putInode(d); err != nil {
			return err
		}
		nd, err := tx.getInode(newDir)
		if err != nil {
			return err
		}
		nd.Nlink++
		if err := tx.putInode(nd); err != nil {
			return err
		}
	}
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return err
	}
	if err := tx.touchDir(dir); err != nil {
		return err
	}
	if newDir != dir {
		if err := tx.touchDir(newDir); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LinkIn 在目录中创建硬链接。
func (fs *FS) LinkIn(dir uint64, name string, target *Inode) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(target.Ino)
	if err != nil {
		return err
	}
	if err := tx.addDirent(dir, DirEntry{Name: name, Ino: in.Ino, Type: in.Type()}); err != nil {
		return err
	}
	in.Nlink++
	in.Ctime = now()
	if err := tx.putInode(in); err != nil {
		return err
	}
	if err := tx.touchDir(dir); err != nil {
		return err
	}
	return tx.Commit()
}

// SymlinkIn 在目录中创建符号链接。
func (fs *FS) SymlinkIn(dir uint64, name, target string) (*Inode, error) {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.newInode(0o120000|0o777, 0, 0)
	if err != nil {
		return nil, err
	}
	if err := fs.tree.Put(btreeSymlinkKey(in.Ino), []byte(target)); err != nil {
		return nil, err
	}
	in.Size = uint64(len(target))
	if err := tx.putInode(in); err != nil {
		return nil, err
	}
	if err := tx.addDirent(dir, DirEntry{Name: name, Ino: in.Ino, Type: TypeSymlink}); err != nil {
		return nil, err
	}
	if err := tx.touchDir(dir); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return in, nil
}

// ReadlinkIno 读符号链接目标。
func (fs *FS) ReadlinkIno(ino uint64) (string, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	v, ok, err := fs.tree.Get(btreeSymlinkKey(ino))
	if err != nil || !ok {
		return "", ErrNotFound
	}
	return string(v), nil
}

// ReadAtIno 读文件区间。
func (fs *FS) ReadAtIno(ino uint64, off int64, buf []byte) (int, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.getInode(ino)
	if err != nil {
		return 0, err
	}
	n, err := tx.ReadAt(in, off, buf)
	tx.Abort() // 先放读锁，atime 写事务才能拿到写锁，否则自死锁
	if n > 0 {
		fs.touchAtime(ino)
	}
	return n, err
}

// WriteAtIno 写文件区间。
func (fs *FS) WriteAtIno(ino uint64, off int64, data []byte) (int, error) {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
	if err != nil {
		return 0, err
	}
	n, err := tx.WriteAt(in, off, data)
	if err != nil {
		return n, err
	}
	return n, tx.Commit()
}

// TruncateIno 截断。
func (fs *FS) TruncateIno(ino uint64, size int64) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
	if err != nil {
		return err
	}
	if err := tx.Truncate(in, size); err != nil {
		return err
	}
	return tx.Commit()
}

// ChmodIno / ChownIno / UtimensIno
func (fs *FS) ChmodIno(ino uint64, mode uint32) error {
	return fs.updateInodeIno(ino, func(in *Inode) {
		in.Mode = (in.Mode & 0o170000) | (mode & 0o7777)
		in.Ctime = now()
	})
}

func (fs *FS) ChownIno(ino uint64, uid, gid uint32) error {
	return fs.updateInodeIno(ino, func(in *Inode) {
		in.UID, in.GID = uid, gid
		in.Ctime = now()
	})
}

func (fs *FS) UtimensIno(ino uint64, atime, mtime int64) error {
	return fs.updateInodeIno(ino, func(in *Inode) {
		if atime != 0 {
			in.Atime = atime
		}
		if mtime != 0 {
			in.Mtime = mtime
		}
		in.Ctime = now()
	})
}

func (fs *FS) updateInodeIno(ino uint64, fn func(*Inode)) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
	if err != nil {
		return err
	}
	fn(in)
	if err := tx.putInode(in); err != nil {
		return err
	}
	return tx.Commit()
}

// SetXattrIno / GetXattrIno / RemoveXattrIno
func (fs *FS) SetXattrIno(ino uint64, name string, value []byte) error {
	if name == "" || len(name) > MaxNameLen {
		return fmt.Errorf("%w: 扩展属性名长度 1–%d 字节", ErrInvalid, MaxNameLen)
	}
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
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

func (fs *FS) GetXattrIno(ino uint64, name string) ([]byte, error) {
	tx := fs.BeginRead()
	defer tx.Abort()
	in, err := tx.getInode(ino)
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

// RemoveXattrIno 删除扩展属性（外置块一并回收）。
func (fs *FS) RemoveXattrIno(ino uint64, name string) error {
	tx := fs.Begin()
	defer func() {
		if !tx.done {
			tx.Abort()
		}
	}()
	in, err := tx.getInode(ino)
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
