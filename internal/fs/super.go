package fs

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"time"

	"mergedrive/internal/disk"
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
	ErrNotFound     = errors.New("路径不存在")
	ErrExists       = errors.New("已存在")
	ErrNotDir       = errors.New("不是目录")
	ErrIsDir        = errors.New("是目录")
	ErrIsSymlink    = errors.New("是符号链接")
	ErrSymlinkCycle = errors.New("符号链接形成循环")
	ErrNotEmpty     = errors.New("目录非空")
	ErrTooBig       = errors.New("文件太大，无法定格读取")
	ErrNoSpace      = errors.New("空间不足（写时复制留下的旧节点要回收才有空间；已试过自动回收还不成，可用 mdrive gc <镜像>，或 mdrive grow 扩容）")
	ErrInvalid      = errors.New("参数无效")
	ErrCorrupt      = errors.New("文件系统损坏")
	ErrReadOnly     = errors.New("只读")
	ErrEncrypted    = errors.New("文件系统已加密，需要口令")
	ErrBadPass      = errors.New("口令错误")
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
	// 钥匙槽（v2）：卷的数据密钥由口令派生的 KEK 包住存在这里。
	// 换口令只重包这 32 字节，数据块一个都不用重写，也不会出现"重写到一半掉电"的半新半旧卷。
	KeyNonce   [12]byte
	WrappedKey [48]byte // 32 字节数据密钥 + 16 字节 GCM 认证标签
	// 恢复钥匙槽（可选）：用恢复码派生的 KEK 再包一份 DEK。口令丢了可凭恢复码打开；
	// 未启用时这段全零、FlagRecover 不置位，老版本照常只读打开。
	RecoverNonce   [12]byte
	RecoverWrapped [48]byte
	// BadBlocks 是持久化坏块登记表：这些块不再参与分配。单副本坏块内容救不回来，
	// 登记只保证不把它再分出去，extent 仍指向旧块（读取按既有路径报错）。
	BadBlocks []uint64
	CRC       uint32
}

// maxBadBlocks 是超级块里能登记的坏块上限，超出部分留给下一轮 gc/巡检。
const maxBadBlocks = 256

// maxKDFIter 是能接受的 PBKDF2 迭代次数上限。
//
// 这个数来自盘上的超级块，属于不可信输入：mkfs 写的是 300000，放宽到 500 万
// 已经足够覆盖以后调高迭代的需求；不设上限的话，一个精心构造的镜像把这里写成
// 0xFFFFFFFF，打开时就要在 PBKDF2 里空转约 4 亿次 HMAC（实测 4000 万次已卡 15 秒
// 以上，4.29e9 次约 25 分钟），GUI 与 fsck 都会看着像死了 —— 拿镜像当武器就能
// 白耗一台机器的一个核。所以解超级块时直接判损坏，而不是硬跑下去。
const maxKDFIter = 5_000_000

// superEncLen 是被 CRC 保护、也需要整体存进日志的超级块长度（口令槽 + 恢复槽 + 坏块表段）。
const superEncLen = 272 + 2 + maxBadBlocks*9 + 4

const (
	FlagEncrypted  uint32 = 1 << 0
	FlagCompress   uint32 = 1 << 1
	FlagDedup      uint32 = 1 << 2
	FlagReplicas   uint32 = 1 << 3
	FlagCasefold   uint32 = 1 << 4 // 名字不区分大小写并按 NFD 比较（跨 macOS/Windows 友好）
	FlagKeySlot    uint32 = 1 << 5 // 密钥槽（v2）：数据密钥由 KEK 包住，支持换口令
	FlagMetaMirror uint32 = 1 << 6 // 树节点双份（成对分配，(2k,2k+1) 互为镜像），根/中间节点坏一个不丢卷
	FlagRecover    uint32 = 1 << 7 // 恢复钥匙槽：恢复码也能解开 DEK
)

// allKnownFlags 是本实现认识的全部特性位；其余一律视为"新版本才有"。
const allKnownFlags = FlagEncrypted | FlagCompress | FlagDedup | FlagReplicas | FlagCasefold | FlagKeySlot | FlagMetaMirror | FlagRecover

func (s *Super) Encrypted() bool { return s.Flags&FlagEncrypted != 0 }

func putUvarint(b []byte, v uint64) int {
	i := 0
	for v >= 0x80 {
		b[i] = byte(v) | 0x80
		v >>= 7
		i++
	}
	b[i] = byte(v)
	return i + 1
}

func readUvarint(b []byte, off int) (uint64, int, error) {
	var v uint64
	for shift := uint(0); ; shift += 7 {
		if off >= len(b) {
			return 0, 0, ErrCorrupt
		}
		c := b[off]
		off++
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			return v, off, nil
		}
		if shift >= 63 {
			return 0, 0, ErrCorrupt
		}
	}
}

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
	// 尾巴（144 起）是 v2 的钥匙槽，单独一段 CRC：老版本只校验前 140 字节，
	// 照样能认出"这是个带未知特性位的卷"并只读打开，不会拿错钥匙往里写。
	copy(buf[144:156], s.KeyNonce[:])
	copy(buf[156:204], s.WrappedKey[:])
	crc2 := crc32.Checksum(buf[144:204], crc32.MakeTable(crc32.Castagnoli))
	binary.BigEndian.PutUint32(buf[204:208], crc2)
	// 恢复钥匙槽段（208 起），单独一段 CRC；未启用时全零，老版本不校验这段。
	copy(buf[208:220], s.RecoverNonce[:])
	copy(buf[220:268], s.RecoverWrapped[:])
	crc3 := crc32.Checksum(buf[208:268], crc32.MakeTable(crc32.Castagnoli))
	binary.BigEndian.PutUint32(buf[268:272], crc3)
	// 坏块表段（272 起）：u16 条数 + 变长 u64 数组，末尾独立 CRC4。
	n := len(s.BadBlocks)
	if n > maxBadBlocks {
		n = maxBadBlocks
	}
	off := 272
	binary.BigEndian.PutUint16(buf[off:off+2], uint16(n))
	off += 2
	for _, v := range s.BadBlocks[:n] {
		off += putUvarint(buf[off:], v)
	}
	crc4 := crc32.Checksum(buf[272:off], crc32.MakeTable(crc32.Castagnoli))
	binary.BigEndian.PutUint32(buf[off:off+4], crc4)
	return buf
}

// decodeSuperHead 只解前 144 字节（v1 日志的布局），不校验钥匙槽段。
func decodeSuperHead(buf []byte) (*Super, error) {
	s, err := decodeSuper(buf)
	if err != nil {
		// v1 日志没有尾巴，crc2 校验会失败，这里退回到"只解字段"。
		if s2, err2 := decodeSuperFields(buf); err2 == nil {
			return s2, nil
		}
		return nil, err
	}
	return s, nil
}

// decodeSuperFields 解字段但不做任何校验（只给 v1 日志兼容用）。
func decodeSuperFields(buf []byte) (*Super, error) {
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
	if s.KDFIter > maxKDFIter {
		return nil, fmt.Errorf("%w: KDF 迭代次数异常（%d，上限 %d）—— 镜像可能是伪造或已损坏", ErrCorrupt, s.KDFIter, maxKDFIter)
	}
	copy(s.Salt[:], buf[64:80])
	copy(s.UUID[:], buf[80:96])
	s.CreatedAt = int64(binary.BigEndian.Uint64(buf[96:104]))
	copy(s.Label[:], buf[104:136])
	return s, nil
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
	if s.KDFIter > maxKDFIter {
		return nil, fmt.Errorf("%w: KDF 迭代次数异常（%d，上限 %d）—— 镜像可能是伪造或已损坏", ErrCorrupt, s.KDFIter, maxKDFIter)
	}
	copy(s.Salt[:], buf[64:80])
	copy(s.UUID[:], buf[80:96])
	s.CreatedAt = int64(binary.BigEndian.Uint64(buf[96:104]))
	copy(s.Label[:], buf[104:136])
	copy(s.KeyNonce[:], buf[144:156])
	copy(s.WrappedKey[:], buf[156:204])
	if s.Version >= 2 && s.Flags&FlagKeySlot != 0 {
		if crc32.Checksum(buf[144:204], crc32.MakeTable(crc32.Castagnoli)) != binary.BigEndian.Uint32(buf[204:208]) {
			return nil, fmt.Errorf("%w: 钥匙槽校验失败", ErrCorrupt)
		}
	}
	copy(s.RecoverNonce[:], buf[208:220])
	copy(s.RecoverWrapped[:], buf[220:268])
	if s.Flags&FlagRecover != 0 {
		if crc32.Checksum(buf[208:268], crc32.MakeTable(crc32.Castagnoli)) != binary.BigEndian.Uint32(buf[268:272]) {
			return nil, fmt.Errorf("%w: 恢复钥匙槽校验失败", ErrCorrupt)
		}
	}
	// 坏块表段：条数 + 变长数组，CRC4 校验；老卷这段全零。
	off := 272
	cnt := int(binary.BigEndian.Uint16(buf[off : off+2]))
	off += 2
	if cnt > maxBadBlocks {
		return nil, fmt.Errorf("%w: 坏块表条数异常", ErrCorrupt)
	}
	s.BadBlocks = s.BadBlocks[:0]
	for i := 0; i < cnt; i++ {
		v, n, err := readUvarint(buf, off)
		if err != nil {
			return nil, fmt.Errorf("%w: 坏块表解码失败", ErrCorrupt)
		}
		off = n
		s.BadBlocks = append(s.BadBlocks, v)
	}
	if crc32.Checksum(buf[272:off], crc32.MakeTable(crc32.Castagnoli)) != binary.BigEndian.Uint32(buf[off:off+4]) {
		return nil, fmt.Errorf("%w: 坏块表校验失败", ErrCorrupt)
	}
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
const journalCRC = 16 + superEncLen // v2：日志里放完整超级块（含口令槽 + 恢复槽）
const journalHead = journalCRC + 4
const journalCRCV1 = 160 // v1 老日志只放 144 字节
const journalHeadV1 = 164

func (fs *FS) writeJournal(s *Super) error {
	buf := make([]byte, disk.BlockSize)
	copy(buf[0:8], JournalMagic[:])
	binary.BigEndian.PutUint64(buf[8:16], s.Gen)
	// 必须连钥匙槽一起写：只放前 144 字节的话，回滚日志时超级块里的
	// 数据密钥会被写成全零，整个卷立刻打不开。
	copy(buf[16:16+superEncLen], s.encode()[:superEncLen])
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
	full := make([]byte, disk.BlockSize)
	var s *Super
	var err error
	if crc32.Checksum(buf[0:journalCRC], crc32.MakeTable(crc32.Castagnoli)) == binary.BigEndian.Uint32(buf[journalCRC:journalHead]) {
		copy(full, buf[16:16+superEncLen])
		s, err = decodeSuper(full)
	} else if crc32.Checksum(buf[0:journalCRCV1], crc32.MakeTable(crc32.Castagnoli)) == binary.BigEndian.Uint32(buf[journalCRCV1:journalHeadV1]) && allZero(buf[144:journalCRC]) {
		// v1 老日志（144 字节，没有钥匙槽）：钥匙槽部分留给调用方从现有超级块补。
		copy(full, buf[16:160])
		s, err = decodeSuperHead(full)
	} else {
		return nil, fmt.Errorf("%w: 事务日志校验失败", ErrCorrupt)
	}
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
	var lastErr error
	buf := make([]byte, disk.BlockSize)
	for _, slot := range []uint64{SuperA, SuperB} {
		if err := fs.dev.ReadRaw(slot, buf); err != nil {
			lastErr = err
			continue
		}
		s, err := decodeSuper(buf)
		if err != nil {
			// 留一份最近的原因："两个超级块都不可用"这种笼统话没法判断
			// 到底是口令不对、镜像损坏，还是被伪造的迭代次数挡住了。
			lastErr = err
			continue
		}
		if best == nil || s.Gen > best.Gen {
			best = s
		}
	}
	if best == nil {
		if lastErr != nil {
			// 去掉内层重复的 "文件系统损坏: " 前缀，免得输出里出现两遍
			why := strings.TrimPrefix(lastErr.Error(), ErrCorrupt.Error()+": ")
			return nil, fmt.Errorf("%w: 两个超级块都不可用（最近一次失败原因：%s）", ErrCorrupt, why)
		}
		return nil, fmt.Errorf("%w: 两个超级块都不可用", ErrCorrupt)
	}
	return best, nil
}

// readSuperSlots 把两个槽里能解出来的超级块都返回（按代次从新到旧）。
// 根节点坏掉时的"回退一个代次"要靠它：另一个槽里通常还留着上一代的根指针。
func (fs *FS) readSuperSlots() []*Super {
	var out []*Super
	buf := make([]byte, disk.BlockSize)
	for _, slot := range []uint64{SuperA, SuperB} {
		if err := fs.dev.ReadRaw(slot, buf); err != nil {
			continue
		}
		s, err := decodeSuper(buf)
		if err != nil {
			continue
		}
		dup := false
		for _, o := range out {
			if o.Gen == s.Gen {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, s)
		}
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Gen > out[i].Gen {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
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
		sup.Flags |= FlagReplicas | FlagMetaMirror
		if sup.Version < 2 {
			sup.Version = 2
		}
	}
	if opt.Casefold {
		sup.Flags |= FlagCasefold
	}
	copy(sup.Label[:], opt.Label)

	var sealer *disk.Sealer
	var vkey []byte
	if opt.Passphrase != "" {
		rand.Read(sup.Salt[:])
		sup.KDFIter = 300000
		sup.Flags |= FlagEncrypted | FlagKeySlot
		sup.Version = 2
		// 数据密钥单独随机生成，再用口令派生的 KEK 包住放进钥匙槽：
		// 换口令只重包 32 字节，数据块不用整卷重写。
		vkey = make([]byte, 32)
		rand.Read(vkey)
		kek := disk.DeriveKey(opt.Passphrase, sup.Salt[:], int(sup.KDFIter))
		nonce, wrapped, err := wrapKey(kek, vkey)
		if err != nil {
			return nil, err
		}
		sup.KeyNonce, sup.WrappedKey = nonce, wrapped
		var err2 error
		sealer, err2 = disk.NewSealer(vkey)
		if err2 != nil {
			return nil, err2
		}
	} else {
		sealer, _ = disk.NewSealer(nil)
	}

	dev.SetSealer(sealer)
	fs := &FS{
		dev:    dev,
		sup:    sup,
		sealer: sealer,
		vkey:   vkey,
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
