//go:build fuse

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"

	mxfs "mergexfs/internal/fs"
)

func cmdMount(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("用法: mxfs mount <镜像> <挂载点>")
	}
	img, mnt := args[0], args[1]
	if st, err := os.Stat(mnt); err != nil || !st.IsDir() {
		return fmt.Errorf("挂载点 %s 不存在或不是目录", mnt)
	}
	pass := os.Getenv("MXFS_PASS")
	dev, err := openImage(img)
	if err != nil {
		return err
	}
	v, err := mxfs.Open(dev, mxfs.OpenOptions{Passphrase: pass})
	if err != nil {
		return err
	}
	root := &mxNode{vfs: v, ino: 1}
	opts := &gofs.Options{
		MountOptions: fuse.MountOptions{
			FsName:     img,
			Name:       "mergexfs",
			AllowOther: true,
		},
		NullPermissions: false,
	}
	server, err := gofs.Mount(mnt, root, opts)
	if err != nil {
		return fmt.Errorf("挂载失败（需要 FUSE 支持）: %w", err)
	}
	fmt.Printf("MergeXFS 已挂载: %s -> %s\n按 Ctrl-C 卸载。\n", img, mnt)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		server.Unmount()
	}()
	server.Wait()
	return v.Close()
}

// mxNode 把一个 MergeXFS inode 暴露给 FUSE。
type mxNode struct {
	gofs.Inode
	vfs *mxfs.FS
	ino uint64
}

var (
	_ gofs.NodeGetattrer     = (*mxNode)(nil)
	_ gofs.NodeSetattrer     = (*mxNode)(nil)
	_ gofs.NodeLookuper      = (*mxNode)(nil)
	_ gofs.NodeReaddirer     = (*mxNode)(nil)
	_ gofs.NodeOpener        = (*mxNode)(nil)
	_ gofs.NodeReader        = (*mxNode)(nil)
	_ gofs.NodeWriter        = (*mxNode)(nil)
	_ gofs.NodeCreater       = (*mxNode)(nil)
	_ gofs.NodeMkdirer       = (*mxNode)(nil)
	_ gofs.NodeUnlinker      = (*mxNode)(nil)
	_ gofs.NodeRmdirer       = (*mxNode)(nil)
	_ gofs.NodeRenamer       = (*mxNode)(nil)
	_ gofs.NodeSymlinker     = (*mxNode)(nil)
	_ gofs.NodeReadlinker    = (*mxNode)(nil)
	_ gofs.NodeLinker        = (*mxNode)(nil)
	_ gofs.NodeStatfser      = (*mxNode)(nil)
	_ gofs.NodeGetxattrer    = (*mxNode)(nil)
	_ gofs.NodeSetxattrer    = (*mxNode)(nil)
	_ gofs.NodeListxattrer   = (*mxNode)(nil)
	_ gofs.NodeRemovexattrer = (*mxNode)(nil)
)

// errno 把内部错误翻成 POSIX 错误码。用 errors.Is 而不是 ==：
// fs 的错误常常包着一层说明文字（"已存在: 本卷不区分大小写，已有 README"），
// 直接比较会一律落成 EIO，shell 里看到的就是莫名其妙的"输入/输出错误"。
func errno(err error) syscall.Errno {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, mxfs.ErrNotFound):
		return syscall.ENOENT
	case errors.Is(err, mxfs.ErrExists):
		return syscall.EEXIST
	case errors.Is(err, mxfs.ErrNotDir):
		return syscall.ENOTDIR
	case errors.Is(err, mxfs.ErrIsDir):
		return syscall.EISDIR
	case errors.Is(err, mxfs.ErrIsSymlink):
		return syscall.EINVAL
	case errors.Is(err, mxfs.ErrNotEmpty):
		return syscall.ENOTEMPTY
	case errors.Is(err, mxfs.ErrNoSpace):
		return syscall.ENOSPC
	case errors.Is(err, mxfs.ErrInvalid):
		return syscall.EINVAL
	case errors.Is(err, mxfs.ErrReadOnly):
		return syscall.EROFS
	case errors.Is(err, mxfs.ErrEncrypted), errors.Is(err, mxfs.ErrBadPass):
		return syscall.EACCES
	case errors.Is(err, mxfs.ErrCorrupt):
		return syscall.EIO
	default:
		return syscall.EIO
	}
}

func modeOf(in *mxfs.Inode) uint32 {
	switch in.Type() {
	case mxfs.TypeDir:
		return syscall.S_IFDIR
	case mxfs.TypeSymlink:
		return syscall.S_IFLNK
	default:
		return syscall.S_IFREG
	}
}

func fillAttr(in *mxfs.Inode, a *fuse.Attr) {
	a.Ino = in.Ino
	a.Size = in.Size
	a.Blocks = (in.Size + 511) / 512
	a.Atime = uint64(in.Atime / 1e9)
	a.Mtime = uint64(in.Mtime / 1e9)
	a.Ctime = uint64(in.Ctime / 1e9)
	a.Mode = in.Mode
	a.Nlink = in.Nlink
	a.Uid = in.UID
	a.Gid = in.GID
	a.Blksize = 4096
}

func (n *mxNode) child(ctx context.Context, in *mxfs.Inode) *gofs.Inode {
	ch := &mxNode{vfs: n.vfs, ino: in.Ino}
	return n.NewInode(ctx, ch, gofs.StableAttr{Mode: modeOf(in), Ino: in.Ino})
}

func (n *mxNode) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	in, err := n.vfs.StatIno(n.ino)
	if err != nil {
		return errno(err)
	}
	fillAttr(in, &out.Attr)
	return 0
}

func (n *mxNode) Setattr(ctx context.Context, f gofs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if sz, ok := in.GetSize(); ok {
		if e := n.vfs.TruncateIno(n.ino, int64(sz)); e != nil {
			return errno(e)
		}
	}
	if m, ok := in.GetMode(); ok {
		if e := n.vfs.ChmodIno(n.ino, m); e != nil {
			return errno(e)
		}
	}
	if uid, ok := in.GetUID(); ok {
		if e := n.vfs.ChownIno(n.ino, uid, ^uint32(0)); e != nil {
			return errno(e)
		}
	}
	if gid, ok := in.GetGID(); ok {
		if e := n.vfs.ChownIno(n.ino, ^uint32(0), gid); e != nil {
			return errno(e)
		}
	}
	if mt, ok := in.GetMTime(); ok {
		if e := n.vfs.UtimensIno(n.ino, 0, mt.UnixNano()); e != nil {
			return errno(e)
		}
	}
	if at, ok := in.GetATime(); ok {
		if e := n.vfs.UtimensIno(n.ino, at.UnixNano(), 0); e != nil {
			return errno(e)
		}
	}
	return n.Getattr(ctx, f, out)
}

func (n *mxNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	in, err := n.vfs.LookupIn(n.ino, name)
	if err != nil {
		return nil, errno(err)
	}
	fillAttr(in, &out.Attr)
	return n.child(ctx, in), 0
}

func (n *mxNode) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	ents, err := n.vfs.ListIno(n.ino)
	if err != nil {
		return nil, errno(err)
	}
	out := make([]fuse.DirEntry, 0, len(ents))
	for _, e := range ents {
		mode := uint32(syscall.S_IFREG)
		switch e.Type {
		case mxfs.TypeDir:
			mode = syscall.S_IFDIR
		case mxfs.TypeSymlink:
			mode = syscall.S_IFLNK
		}
		out = append(out, fuse.DirEntry{Name: e.Name, Mode: mode, Ino: e.Ino})
	}
	return gofs.NewListDirStream(out), 0
}

func (n *mxNode) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	return nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (n *mxNode) Read(ctx context.Context, f gofs.FileHandle, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	cnt, err := n.vfs.ReadAtIno(n.ino, off, dest)
	if err != nil && err != io.EOF {
		return nil, errno(err)
	}
	return fuse.ReadResultData(dest[:cnt]), 0
}

func (n *mxNode) Write(ctx context.Context, f gofs.FileHandle, data []byte, off int64) (uint32, syscall.Errno) {
	cnt, err := n.vfs.WriteAtIno(n.ino, off, data)
	if err != nil {
		return uint32(cnt), errno(err)
	}
	return uint32(cnt), 0
}

func (n *mxNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	in, err := n.vfs.CreateIn(n.ino, name, mode)
	if err != nil {
		return nil, nil, 0, errno(err)
	}
	fillAttr(in, &out.Attr)
	return n.child(ctx, in), nil, fuse.FOPEN_KEEP_CACHE, 0
}

func (n *mxNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	in, err := n.vfs.MkdirIn(n.ino, name, mode)
	if err != nil {
		return nil, errno(err)
	}
	fillAttr(in, &out.Attr)
	return n.child(ctx, in), 0
}

func (n *mxNode) Unlink(ctx context.Context, name string) syscall.Errno {
	return errno(n.vfs.UnlinkIn(n.ino, name))
}

func (n *mxNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	return errno(n.vfs.UnlinkIn(n.ino, name))
}

func (n *mxNode) Rename(ctx context.Context, name string, newParent gofs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	np, ok := newParent.(*mxNode)
	if !ok {
		return syscall.EXDEV
	}
	return errno(n.vfs.RenameIn(n.ino, name, np.ino, newName))
}

func (n *mxNode) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	in, err := n.vfs.SymlinkIn(n.ino, name, target)
	if err != nil {
		return nil, errno(err)
	}
	fillAttr(in, &out.Attr)
	return n.child(ctx, in), 0
}

func (n *mxNode) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	t, err := n.vfs.ReadlinkIno(n.ino)
	if err != nil {
		return nil, errno(err)
	}
	return []byte(t), 0
}

func (n *mxNode) Link(ctx context.Context, target gofs.InodeEmbedder, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	tn, ok := target.(*mxNode)
	if !ok {
		return nil, syscall.EXDEV
	}
	in, err := n.vfs.StatIno(tn.ino)
	if err != nil {
		return nil, errno(err)
	}
	if e := n.vfs.LinkIn(n.ino, name, in); e != nil {
		return nil, errno(e)
	}
	fillAttr(in, &out.Attr)
	return n.child(ctx, in), 0
}

func (n *mxNode) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	total, used, free := n.vfs.Statfs()
	out.Blocks = total
	out.Bfree = free
	out.Bavail = free
	out.Bsize = 4096
	out.Frsize = 4096
	out.Files = total
	out.Ffree = used
	out.NameLen = 255
	return 0
}

func (n *mxNode) Setxattr(ctx context.Context, attr string, data []byte, flags uint32) syscall.Errno {
	return errno(n.vfs.SetXattrIno(n.ino, attr, data))
}

func (n *mxNode) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	v, err := n.vfs.GetXattrIno(n.ino, attr)
	if err != nil {
		return 0, errno(err)
	}
	copy(dest, v)
	return uint32(len(v)), 0
}

func (n *mxNode) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	in, err := n.vfs.StatIno(n.ino)
	if err != nil {
		return 0, errno(err)
	}
	var buf []byte
	for _, x := range in.Xattrs {
		buf = append(buf, x.Name...)
		buf = append(buf, 0)
	}
	copy(dest, buf)
	return uint32(len(buf)), 0
}

func (n *mxNode) Removexattr(ctx context.Context, attr string) syscall.Errno {
	return errno(n.vfs.RemoveXattrIno(n.ino, attr))
}

var _ = time.Now
