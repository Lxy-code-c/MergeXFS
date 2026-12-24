package fs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"time"

	"mergexfs/internal/disk"
)

// 超级块常量
const (
	Magic      = "MXFS0001"
	SuperA     = uint64(0)
	SuperB     = uint64(1)
	Reserved   = uint64(2) // 事务日志块（mkfs 时清零）
	DataStart  = uint64(3) // 数据块起始
	MaxNameLen = 255
	ChunkSize  = disk.PayloadSize // 一条 extent 记录对应 4048 字节文件数据
)

var (
	ErrNotFound  = errors.New("路径不存在")
	ErrExists    = errors.New("已存在")
	ErrNotDir    = errors.New("不是目录")
	ErrIsDir     = errors.New("是目录")
	ErrIsSymlink = errors.New("是符号链接")
	ErrNotEmpty  = errors.New("目录非空")
	ErrTooBig    = errors.New("文件太大，无法定格读取")
	ErrNoSpace   = errors.New("空间不足")
	ErrInvalid   = errors.New("参数无效")
	ErrCorrupt   = errors.New("文件系统损坏")
	ErrReadOnly  = errors.New("只读")
	ErrEncrypted = errors.New("文件系统已加密，需要口令")
	ErrBadPass   = errors.New("口令错误")
)

// Super 是超级块。
type Super struct {
	Magic       [8]byte
	Version     uint32
	BlockSize   uint32
	TotalBlocks uint64
	Gen         uint64
	RootPtr     uint64
	SnapSeq     uint64
	NextIno     uint64
	Flags       uint32
	KDFIter     uint32
	Salt        [16]byte
	UUID        [16]byte
	CreatedAt   int64
	Label       [32]byte
	CRC         uint32
}

const (
	FlagEncrypted uint32 = 1 << 0
	FlagCompress  uint32 = 1 << 1
	FlagDedup     uint32 = 1 << 2
	FlagReplicas  uint32 = 1 << 3
	FlagCasefold  uint32 = 1 << 4 // 名字不区分大小写并按 NFD 比较（跨 macOS/Windows 友好）
)

// allKnownFlags 是本实现认识的全部特性位；其余一律视为"新版本才有"。
const allKnownFlags = FlagEncrypted | FlagCompress | FlagDedup | FlagReplicas | FlagCasefold

func (s *Super) Encrypted() bool { return s.Flags&FlagEncrypted != 0 }

func (s *Super) encode() []byte {
	buf := make([]byte, disk.BlockSize)
	copy(buf[0:8], s.Magic[:])
	binary.BigEndian.PutUint32(buf[8:12], s.Version)
	binary.BigEndian.PutUint32(buf[12:16], s.BlockSize)
	binary.BigEndian.PutUint64(buf[16:24], s.TotalBlocks)
	binary.BigEndian.PutUint64(buf[24:32], s.Gen)
	binary.BigEndian.PutUint64(buf[32:40], s.RootPtr)
	binary.BigEndian.PutUint64(buf[40:48], s.SnapSeq)
	binary.BigEndian.PutUint64(buf[48:56], s.NextIno)
	binary.BigEndian.PutUint32(buf[56:60], s.Flags)
	binary.BigEndian.PutUint32(buf[60:64], s.KDFIter)
	copy(buf[64:80], s.Salt[:])
	copy(buf[80:96], s.UUID[:])
	binary.BigEndian.PutUint64(buf[96:104], uint64(s.CreatedAt))
	copy(buf[104:136], s.Label[:])
	crc := crc32.Checksum(buf[0:140], crc32.MakeTable(crc32.Castagnoli))
	binary.BigEndian.PutUint32(buf[140:144], crc)
	return buf
}

func decodeSuper(buf []byte) (*Super, error) {
	if len(buf) < disk.BlockSize {
		return nil, ErrCorrupt
	}
	s := &Super{}
	copy(s.Magic[:], buf[0:8])
	if string(s.Magic[:]) != Magic {
		return nil, fmt.Errorf("%w: magic 不匹配", ErrCorrupt)
	}
	if crc32.Checksum(buf[0:140], crc32.MakeTable(crc32.Castagnoli)) != binary.BigEndian.Uint32(buf[140:144]) {
		return nil, fmt.Errorf("%w: 超级块校验失败", ErrCorrupt)
	}
	s.Version = binary.BigEndian.Uint32(buf[8:12])
	s.BlockSize = binary.BigEndian.Uint32(buf[12:16])
	s.TotalBlocks = binary.BigEndian.Uint64(buf[16:24])
	s.Gen = binary.BigEndian.Uint64(buf[24:32])
	s.RootPtr = binary.BigEndian.Uint64(buf[32:40])
	s.SnapSeq = binary.BigEndian.Uint64(buf[40:48])
	s.NextIno = binary.BigEndian.Uint64(buf[48:56])
	s.Flags = binary.BigEndian.Uint32(buf[56:60])
	s.KDFIter = binary.BigEndian.Uint32(buf[60:64])
	copy(s.Salt[:], buf[64:80])
	copy(s.UUID[:], buf[80:96])
	s.CreatedAt = int64(binary.BigEndian.Uint64(buf[96:104]))
	copy(s.Label[:], buf[104:136])
	return s, nil
}

// JournalMagic 标记事务日志块里有一条"待生效的超级块"。
var JournalMagic = [8]byte{'M', 'X', 'F', 'S', 'J', 'R', 'N', '1'}

// journalHead 是日志块的布局：
//
//	[0:8]    魔数 "MXFSJRN1"
//	[8:16]   代次（与内嵌超级块一致，方便一眼看出新旧）
//	[16:160] 完整的 144 字节编码超级块
//	[160:164] 上面三段的 CRC32C
//
// 日志块只保存"最后一次提交想写进的超级块"。提交顺序是：数据块 → 日志 → 超级块。
// 掉电落在日志和超级块之间时，下次打开看到 journal.Gen == sup.Gen+1，直接把日志里的
// 超级块补上（roll forward）；落后或损坏的日志一律忽略，以超级块为准。
const journalCRC = 160
const journalHead = 164

func (fs *FS) writeJournal(s *Super) error {
	buf := make([]byte, disk.BlockSize)
	copy(buf[0:8], JournalMagic[:])
	binary.BigEndian.PutUint64(buf[8:16], s.Gen)
	copy(buf[16:160], s.encode()[:144])
	crc := crc32.Checksum(buf[0:journalCRC], crc32.MakeTable(crc32.Castagnoli))
	binary.BigEndian.PutUint32(buf[journalCRC:journalHead], crc)
	return fs.dev.WriteRaw(Reserved, buf)
}

// readJournal 解出日志里的待生效超级块。没有日志（全零/老镜像）返回 (nil, nil)。
func (fs *FS) readJournal() (*Super, error) {
	buf := make([]byte, disk.BlockSize)
	if err := fs.dev.ReadRaw(Reserved, buf); err != nil {
		return nil, err
	}
	if string(buf[0:8]) != string(JournalMagic[:]) {
		return nil, nil
	}
	if crc32.Checksum(buf[0:journalCRC], crc32.MakeTable(crc32.Castagnoli)) != binary.BigEndian.Uint32(buf[journalCRC:journalHead]) {
		return nil, fmt.Errorf("%w: 事务日志校验失败", ErrCorrupt)
	}
	full := make([]byte, disk.BlockSize)
	copy(full, buf[16:160])
	s, err := decodeSuper(full)
	if err != nil {
		return nil, err
	}
	if s.Gen != binary.BigEndian.Uint64(buf[8:16]) {
		return nil, nil // 头部与内容对不上，按"没有日志"处理
	}
	return s, nil
}

func (fs *FS) readSuper() (*Super, error) {
	var best *Super
	buf := make([]byte, disk.BlockSize)
	for _, slot := range []uint64{SuperA, SuperB} {
		if err := fs.dev.ReadRaw(slot, buf); err != nil {
			continue
		}
		s, err := decodeSuper(buf)
		if err != nil {
			continue
		}
		if best == nil || s.Gen > best.Gen {
			best = s
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: 两个超级块都不可用", ErrCorrupt)
	}
	return best, nil
}

func (fs *FS) writeSuper() error {
	s := &fs.sup
	slot := SuperB
	if s.Gen%2 == 0 {
		slot = SuperA
	}
	return fs.dev.WriteRaw(slot, s.encode())
}

// FormatOptions 是 mkfs 参数。
type FormatOptions struct {
	SizeBlocks uint64
	Passphrase string
	Compress   bool
	Dedup      bool
	Replicas   int
	Label      string
	Casefold   bool
}

// Format 在设备上创建空文件系统。
func Format(dev disk.BlockIO, opt FormatOptions) (*FS, error) {
	if opt.SizeBlocks < 64 {
		return nil, fmt.Errorf("镜像太小，至少 64 块（256KiB）")
	}
	if opt.Replicas == 0 {
		opt.Replicas = 1
	}
	if opt.Replicas > 2 {
		return nil, fmt.Errorf("副本数最大 2")
	}
	sup := Super{
		Version:     1,
		BlockSize:   disk.BlockSize,
		TotalBlocks: opt.SizeBlocks,
		Gen:         1,
		NextIno:     1, // ino 1 = 根目录
		CreatedAt:   time.Now().Unix(),
	}
	copy(sup.Magic[:], Magic)
	rand.Read(sup.UUID[:])
	if opt.Compress {
		sup.Flags |= FlagCompress
	}
	if opt.Dedup {
		sup.Flags |= FlagDedup
	}
	if opt.Replicas == 2 {
		sup.Flags |= FlagReplicas
	}
	if opt.Casefold {
		sup.Flags |= FlagCasefold
	}
	copy(sup.Label[:], opt.Label)

	var sealer *disk.Sealer
	if opt.Passphrase != "" {
		rand.Read(sup.Salt[:])
		sup.KDFIter = 120000
		sup.Flags |= FlagEncrypted
		key := disk.DeriveKey(opt.Passphrase, sup.Salt[:], int(sup.KDFIter))
		var err error
		sealer, err = disk.NewSealer(key)
		if err != nil {
			return nil, err
		}
	} else {
		sealer, _ = disk.NewSealer(nil)
	}

	dev.SetSealer(sealer)
	fs := &FS{
		dev:    dev,
		sup:    sup,
		sealer: sealer,
		used:   newBitset(opt.SizeBlocks),
	}
	fs.tree = newTreeOn(fs)
	for b := uint64(0); b < DataStart; b++ {
		fs.markUsed(b)
	}
	fs.rebuildFree()

	// 根目录 inode
	root := &Inode{
		Ino:   1,
		Mode:  0o40755,
		Nlink: 2,
		Mtime: time.Now().UnixNano(),
		Ctime: time.Now().UnixNano(),
		Atime: time.Now().UnixNano(),
	}
	if err := fs.tree.Put(btreeInodeKey(1), root.encode()); err != nil {
		return nil, err
	}
	rootPtr, err := fs.tree.Commit(fs)
	if err != nil {
		return nil, err
	}
	fs.sup.RootPtr = rootPtr
	if err := fs.writeSuper(); err != nil {
		return nil, err
	}
	if err := fs.dev.Sync(); err != nil {
		return nil, err
	}
	// 重建空闲块表（含树节点）
	fs.markUsed(SuperA)
	fs.markUsed(SuperB)
	fs.markUsed(Reserved)
	fs.rebuildFree()
	return fs, nil
}

func hashName(name string) uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(name); i++ {
		h ^= uint64(name[i])
		h *= 1099511628211
	}
	return h
}

func hashBytes(b []byte) (uint64, uint64) {
	sum := sha256.Sum256(b)
	return binary.BigEndian.Uint64(sum[0:8]), binary.BigEndian.Uint64(sum[8:16])
}

// JournalState 是事务日志的对外视图。
type JournalState struct {
	Block   uint64
	Present bool
	Gen     uint64
}

// Journal 读取事务日志块的当前状态，供 CLI 诊断用。
func (fs *FS) Journal() (JournalState, error) {
	st := JournalState{Block: Reserved}
	j, err := fs.readJournal()
	if err != nil {
		return st, err
	}
	if j == nil {
		return st, nil
	}
	st.Present = true
	st.Gen = j.Gen
	return st, nil
}
