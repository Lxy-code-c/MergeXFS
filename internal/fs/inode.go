package fs

import (
	"encoding/binary"
	"fmt"
	"time"
)

// 文件类型
const (
	TypeFile    uint8 = 1
	TypeDir     uint8 = 2
	TypeSymlink uint8 = 3
)

// Xattr 是扩展属性。
type Xattr struct {
	Name  string
	Value []byte
}

// Inode 是元数据记录。
type Inode struct {
	Ino    uint64
	Mode   uint32 // Unix 权限位
	UID    uint32
	GID    uint32
	Nlink  uint32
	Size   uint64
	Atime  int64 // UnixNano
	Mtime  int64
	Ctime  int64
	Flags  uint32
	Rdev   uint32
	Xattrs []Xattr
}

const inodeFixed = 72

// 单条 B+ 树叶子记录的上限 = 负载 4048 - 节点头 8 - 叶子项开销 19。
// inode 记录（含所有内联扩展属性）必须整条塞进一个叶子项，超过就会被树拒绝。
const maxRecordValue = 4048 - 8 - 19

// MaxSymlinkTarget 是符号链接目标的最大字节数。
// 比 Linux PATH_MAX(4096) 略小，因为目标串同样要装进一条树记录。
const MaxSymlinkTarget = 4000

// shellFmtSize 只给错误文案用，避免把人类可读格式塞进核心逻辑。
func fmtSize(n int) string {
	if n < 1024 {
		return fmt.Sprintf("%d 字节", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
}

func (i *Inode) Type() uint8 {
	switch i.Mode & 0o170000 {
	case 0o040000:
		return TypeDir
	case 0o120000:
		return TypeSymlink
	default:
		return TypeFile
	}
}

func (i *Inode) IsDir() bool     { return i.Type() == TypeDir }
func (i *Inode) IsSymlink() bool { return i.Type() == TypeSymlink }

func (i *Inode) encode() []byte {
	xn := 0
	for _, x := range i.Xattrs {
		xn += 2 + len(x.Name) + 4 + len(x.Value)
	}
	buf := make([]byte, inodeFixed+xn)
	binary.BigEndian.PutUint32(buf[0:4], i.Mode)
	binary.BigEndian.PutUint32(buf[4:8], i.UID)
	binary.BigEndian.PutUint32(buf[8:12], i.GID)
	binary.BigEndian.PutUint32(buf[12:16], i.Nlink)
	binary.BigEndian.PutUint64(buf[16:24], i.Size)
	binary.BigEndian.PutUint64(buf[24:32], uint64(i.Atime))
	binary.BigEndian.PutUint64(buf[32:40], uint64(i.Mtime))
	binary.BigEndian.PutUint64(buf[40:48], uint64(i.Ctime))
	binary.BigEndian.PutUint32(buf[48:52], i.Flags)
	binary.BigEndian.PutUint32(buf[52:56], i.Rdev)
	binary.BigEndian.PutUint32(buf[56:60], uint32(xn))
	binary.BigEndian.PutUint64(buf[64:72], i.Ino)
	off := inodeFixed
	for _, x := range i.Xattrs {
		binary.BigEndian.PutUint16(buf[off:off+2], uint16(len(x.Name)))
		off += 2
		copy(buf[off:], x.Name)
		off += len(x.Name)
		binary.BigEndian.PutUint32(buf[off:off+4], uint32(len(x.Value)))
		off += 4
		copy(buf[off:], x.Value)
		off += len(x.Value)
	}
	return buf
}

func decodeInode(ino uint64, buf []byte) (*Inode, error) {
	if len(buf) < inodeFixed {
		return nil, fmt.Errorf("%w: inode %d 记录过短", ErrCorrupt, ino)
	}
	i := &Inode{Ino: ino}
	i.Mode = binary.BigEndian.Uint32(buf[0:4])
	i.UID = binary.BigEndian.Uint32(buf[4:8])
	i.GID = binary.BigEndian.Uint32(buf[8:12])
	i.Nlink = binary.BigEndian.Uint32(buf[12:16])
	i.Size = binary.BigEndian.Uint64(buf[16:24])
	i.Atime = int64(binary.BigEndian.Uint64(buf[24:32]))
	i.Mtime = int64(binary.BigEndian.Uint64(buf[32:40]))
	i.Ctime = int64(binary.BigEndian.Uint64(buf[40:48]))
	i.Flags = binary.BigEndian.Uint32(buf[48:52])
	i.Rdev = binary.BigEndian.Uint32(buf[52:56])
	xn := int(binary.BigEndian.Uint32(buf[56:60]))
	if inodeFixed+xn > len(buf) {
		return nil, fmt.Errorf("%w: inode %d 扩展属性越界", ErrCorrupt, ino)
	}
	off := inodeFixed
	end := inodeFixed + xn
	for off+6 <= end {
		nl := int(binary.BigEndian.Uint16(buf[off : off+2]))
		off += 2
		if off+nl+4 > end {
			break
		}
		name := string(buf[off : off+nl])
		off += nl
		vl := int(binary.BigEndian.Uint32(buf[off : off+4]))
		off += 4
		if off+vl > end {
			break
		}
		i.Xattrs = append(i.Xattrs, Xattr{Name: name, Value: append([]byte(nil), buf[off:off+vl]...)})
		off += vl
	}
	return i, nil
}

func now() int64 { return time.Now().UnixNano() }
