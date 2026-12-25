// Package disk 提供块设备抽象：固定 4KiB 块、端到端校验和、可选 AES-256-GCM 加密。
//
// 物理块布局（4096 字节）：
//
//	[0:8]    逻辑块号（大端），用于发现错位写
//	[8:12]   payload 的 CRC32C（未加密时有效，加密时置 0）
//	[12:16]  nonce 盐（每写一次换一次随机值，为 0 表示旧格式）
//	[16:32]  GCM tag（未加密时置 0）
//	[32:48]  保留
//	[48:4096] payload（4048 字节），加密时为其密文
package disk

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	randv2 "math/rand/v2"
	"os"
	"sync"
)

const (
	BlockSize   = 4096
	PayloadSize = BlockSize - HdrSize // 4048
	HdrSize     = 48
)

var (
	ErrCorrupt  = errors.New("块数据损坏（校验失败）")
	ErrBlockNum = errors.New("逻辑块号不匹配（脏数据块/错位写入）")
	castagnoli  = crc32.MakeTable(crc32.Castagnoli)
)

// Sealer 负责块的密封与解封。Key 为 nil 时只做 CRC 校验（明文模式）。
type Sealer struct {
	Key      []byte // 32 字节
	aead     cipher.AEAD
	scratch  []byte
	scratch2 []byte
	mu       sync.Mutex
	// rng 只用来出块盐。盐要不可预测（否则攻击者能选nonce），但不必真随机到
	// 每次系统调用：ChaCha8 用 crypto/rand 播种后流式出数就够。
	rng *randv2.ChaCha8
}

// NewSealer 构造密封器。key 必须为 32 字节或 nil。
func NewSealer(key []byte) (*Sealer, error) {
	if key == nil {
		return &Sealer{}, nil
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("密钥长度必须为 32 字节，实际 %d", len(key))
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	a, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	var seed [32]byte
	if _, err := io.ReadFull(crand.Reader, seed[:]); err != nil {
		return nil, fmt.Errorf("初始化随机盐失败: %w", err)
	}
	return &Sealer{
		Key:      append([]byte(nil), key...),
		aead:     a,
		scratch:  make([]byte, 0, PayloadSize+16),
		scratch2: make([]byte, 0, PayloadSize+16),
		rng:      randv2.NewChaCha8(seed),
	}, nil
}

func (s *Sealer) Encrypted() bool { return s.aead != nil }

// Seal 把 payload 封成 4096 字节的物理块。
func (s *Sealer) Seal(blkNo uint64, payload []byte, out []byte) error {
	if len(payload) != PayloadSize || len(out) != BlockSize {
		return fmt.Errorf("Seal 长度错误: payload=%d out=%d", len(payload), len(out))
	}
	binary.BigEndian.PutUint64(out[0:8], blkNo)
	binary.BigEndian.PutUint32(out[12:16], 0)
	clear(out[16:48])
	if s.aead == nil {
		binary.BigEndian.PutUint32(out[8:12], crc32.Checksum(payload, castagnoli))
		copy(out[48:], payload)
		return nil
	}
	binary.BigEndian.PutUint32(out[8:12], 0)
	s.mu.Lock()
	defer s.mu.Unlock()
	// nonce = 块号 || 每块新随机盐。
	//
	// 原先盐恒为 0，nonce 只由块号决定：同一个块被重写一次（超级块每提交一次
	// 就是同一个块号，只是内容不同），GCM 就出现 nonce 复用——两条密文的
	// keystream 相同，异或出来就是两份明文的异或，而 GHASH 的 H 一旦被求出，
	// 整个卷的认证标签都能伪造。所以必须每写一次换一次盐。
	// 盐是 4 字节，随机值可能抽到 0，而 0 表示"旧格式"，所以强行置最低位。
	salt := uint32(s.rng.Uint64()) | 1
	binary.BigEndian.PutUint32(out[12:16], salt)
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[0:8], blkNo)
	binary.BigEndian.PutUint32(nonce[8:12], salt)
	ct := s.aead.Seal(s.scratch[:0], nonce[:], payload, out[0:12])
	if len(ct) != PayloadSize+16 {
		return fmt.Errorf("GCM 输出长度异常: %d", len(ct))
	}
	copy(out[48:], ct[:PayloadSize])
	copy(out[16:32], ct[PayloadSize:])
	return nil
}

// Unseal 校验并还原 payload。
func (s *Sealer) Unseal(blkNo uint64, phys []byte, payload []byte) error {
	if len(phys) != BlockSize || len(payload) != PayloadSize {
		return fmt.Errorf("Unseal 长度错误")
	}
	if got := binary.BigEndian.Uint64(phys[0:8]); got != blkNo {
		return fmt.Errorf("%w: 期望 %d 实际 %d", ErrBlockNum, blkNo, got)
	}
	if s.aead == nil {
		if crc32.Checksum(phys[48:], castagnoli) != binary.BigEndian.Uint32(phys[8:12]) {
			return ErrCorrupt
		}
		copy(payload, phys[48:])
		return nil
	}
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[0:8], blkNo)
	salt := binary.BigEndian.Uint32(phys[12:16])
	binary.BigEndian.PutUint32(nonce[8:12], salt)
	aad := phys[0:8]
	if salt != 0 {
		aad = phys[0:12]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := s.scratch2[:0]
	buf = append(buf, phys[48:]...)
	buf = append(buf, phys[16:32]...)
	if _, err := s.aead.Open(payload[:0], nonce[:], buf, aad); err != nil {
		return ErrCorrupt
	}
	return nil
}

// Device 是密封后的块设备。实现 ReadBlock/WriteBlock（payload 语义）。
type Device struct {
	mu     sync.RWMutex
	f      *os.File
	nblk   uint64
	sealer *Sealer
	buf    []byte // 复用缓冲（单线程写路径）
	wg     sync.WaitGroup
}

// OpenFile 打开镜像文件，nblk 由外部（超级块）决定时传 0 表示按文件大小。
func OpenFile(path string, sealer *Sealer, nblk uint64) (*Device, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if nblk == 0 {
		nblk = uint64(st.Size()) / BlockSize
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Device{f: f, nblk: nblk, sealer: sealer}, nil
}

// CreateFile 创建指定块数的镜像。
func CreateFile(path string, nblk uint64) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Truncate(int64(nblk) * BlockSize)
}

func (d *Device) NumBlocks() uint64 { return d.nblk }
func (d *Device) CapBytes() uint64  { return d.nblk * BlockSize }
func (d *Device) File() *os.File    { return d.f }
func (d *Device) Sealer() *Sealer   { return d.sealer }
func (d *Device) Close() error {
	unlockFile(d.f)
	return d.f.Close()
}
func (d *Device) offset(b uint64) int64 { return int64(b) * BlockSize }

// SetSealer 替换密封器（打开加密卷时使用）。
func (d *Device) SetSealer(s *Sealer) {
	d.mu.Lock()
	d.sealer = s
	d.mu.Unlock()
}

// 物理块缓冲池：每块读写各分配一次 4 KiB，大文件传输时就是几万个临时对象，
// GC 压力全堆在这。池子里循环用，读写各取一个。
var physPool = sync.Pool{New: func() any { return new([BlockSize]byte) }}

// ReadBlock 读第 b 块到 payload。
func (d *Device) ReadBlock(b uint64, payload []byte) error {
	if b >= d.nblk {
		return fmt.Errorf("读越界: 块 %d >= %d", b, d.nblk)
	}
	bp := physPool.Get().(*[BlockSize]byte)
	phys := bp[:]
	defer physPool.Put(bp)
	d.mu.RLock()
	_, err := d.f.ReadAt(phys, d.offset(b))
	d.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("读块 %d: %w", b, err)
	}
	return d.sealer.Unseal(b, phys, payload)
}

// WriteBlock 把 payload 写入第 b 块。
func (d *Device) WriteBlock(b uint64, payload []byte) error {
	if b >= d.nblk {
		return fmt.Errorf("写越界: 块 %d >= %d", b, d.nblk)
	}
	bp := physPool.Get().(*[BlockSize]byte)
	phys := bp[:]
	defer physPool.Put(bp)
	if err := d.sealer.Seal(b, payload, phys); err != nil {
		return err
	}
	d.mu.Lock()
	_, err := d.f.WriteAt(phys, d.offset(b))
	d.mu.Unlock()
	if err != nil {
		return fmt.Errorf("写块 %d: %w", b, err)
	}
	return nil
}

// ReadRaw / WriteRaw 绕过密封（仅用于超级块）。
func (d *Device) ReadRaw(b uint64, buf []byte) error {
	if len(buf) != BlockSize {
		return fmt.Errorf("ReadRaw 缓冲长度必须 %d", BlockSize)
	}
	_, err := d.f.ReadAt(buf, d.offset(b))
	return err
}

func (d *Device) WriteRaw(b uint64, buf []byte) error {
	if len(buf) != BlockSize {
		return fmt.Errorf("WriteRaw 缓冲长度必须 %d", BlockSize)
	}
	_, err := d.f.WriteAt(buf, d.offset(b))
	return err
}

func (d *Device) Sync() error {
	return d.f.Sync()
}

// Grow 把镜像扩容到 nblk 块。
func (d *Device) Grow(nblk uint64) error {
	if nblk <= d.nblk {
		return fmt.Errorf("扩容目标 %d 不大于当前 %d", nblk, d.nblk)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.f.Truncate(int64(nblk) * BlockSize); err != nil {
		return err
	}
	d.nblk = nblk
	return nil
}

// MemDevice 用于单元测试的内存设备。
type MemDevice struct {
	mu     sync.Mutex
	data   []byte
	sealer *Sealer
	Writes int
}

func NewMemDevice(nblk uint64, sealer *Sealer) *MemDevice {
	return &MemDevice{data: make([]byte, nblk*BlockSize), sealer: sealer}
}

func (m *MemDevice) NumBlocks() uint64 { return uint64(len(m.data)) / BlockSize }
func (m *MemDevice) CapBytes() uint64  { return uint64(len(m.data)) }
func (m *MemDevice) Close() error      { return nil }
func (m *MemDevice) Sync() error       { return nil }
func (m *MemDevice) Sealer() *Sealer   { return m.sealer }
func (m *MemDevice) SetSealer(s *Sealer) {
	m.mu.Lock()
	m.sealer = s
	m.mu.Unlock()
}

func (m *MemDevice) ReadBlock(b uint64, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b >= m.NumBlocks() {
		return fmt.Errorf("读越界")
	}
	return m.sealer.Unseal(b, m.data[b*BlockSize:(b+1)*BlockSize], payload)
}

func (m *MemDevice) WriteBlock(b uint64, payload []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b >= m.NumBlocks() {
		return fmt.Errorf("写越界")
	}
	m.Writes++
	return m.sealer.Seal(b, payload, m.data[b*BlockSize:(b+1)*BlockSize])
}

func (m *MemDevice) ReadRaw(b uint64, buf []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(buf, m.data[b*BlockSize:(b+1)*BlockSize])
	return nil
}

func (m *MemDevice) WriteRaw(b uint64, buf []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(m.data[b*BlockSize:(b+1)*BlockSize], buf)
	return nil
}

func (m *MemDevice) Grow(nblk uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if nblk <= m.NumBlocks() {
		return fmt.Errorf("扩容目标过小")
	}
	m.data = append(m.data, make([]byte, (nblk-m.NumBlocks())*BlockSize)...)
	return nil
}

// Snapshot 返回内存镜像的副本（测试用）。
func (m *MemDevice) Snapshot() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.data...)
}

// Restore 用副本覆盖内存镜像（测试用）。
func (m *MemDevice) Restore(b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy(m.data, b)
}

// CorruptBlock 测试辅助：破坏某块的最后一个字节。
func (m *MemDevice) CorruptBlock(b uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[b*BlockSize+BlockSize-1] ^= 0xFF
}

// BlockIO 是 fs 层需要的设备接口。
type BlockIO interface {
	ReadBlock(b uint64, payload []byte) error
	WriteBlock(b uint64, payload []byte) error
	ReadRaw(b uint64, buf []byte) error
	WriteRaw(b uint64, buf []byte) error
	NumBlocks() uint64
	CapBytes() uint64
	Sync() error
	Grow(nblk uint64) error
	Sealer() *Sealer
	SetSealer(*Sealer)
	Close() error
}

var _ BlockIO = (*Device)(nil)
var _ BlockIO = (*MemDevice)(nil)

// DeriveKey 用 PBKDF2-HMAC-SHA256（自实现，标准库即可）从口令派生 256 位密钥。
func DeriveKey(pass string, salt []byte, iter int) []byte {
	if iter <= 0 {
		iter = 300000
	}
	var key [32]byte
	pbkdf2SHA256([]byte(pass), salt, iter, key[:])
	return key[:]
}

func pbkdf2SHA256(password, salt []byte, iter int, out []byte) {
	prf := hmacSHA256(password)
	var idx [4]byte
	var u, t [32]byte
	for block := 1; len(out) > 0; block++ {
		binary.BigEndian.PutUint32(idx[:], uint32(block))
		prf(u[:0], salt, idx[:])
		copy(t[:], u[:])
		for i := 1; i < iter; i++ {
			prf(u[:0], u[:])
			for j := range t {
				t[j] ^= u[j]
			}
		}
		n := copy(out, t[:])
		out = out[n:]
	}
}

// hmacSHA256 返回 HMAC-SHA256 的 PRF（h func(dst, p...) 形式）。
func hmacSHA256(key []byte) func(dst []byte, p ...[]byte) []byte {
	return func(dst []byte, parts ...[]byte) []byte {
		m := hmac.New(sha256.New, key)
		for _, p := range parts {
			m.Write(p)
		}
		return m.Sum(dst)
	}
}

var _ = io.EOF
var _ = bytes.Equal

// SaltOf 只读出第 b 块块头里的 nonce 盐（不校验、不解密）。
// 用来体检"这个加密卷里还有多少块是旧格式（盐恒为 0，存在 nonce 复用）"。
func (d *Device) SaltOf(b uint64) (uint32, error) {
	if b >= d.nblk {
		return 0, fmt.Errorf("读越界: 块 %d >= %d", b, d.nblk)
	}
	var head [16]byte
	d.mu.RLock()
	_, err := d.f.ReadAt(head[:], d.offset(b))
	d.mu.RUnlock()
	if err != nil {
		return 0, fmt.Errorf("读块 %d 头: %w", b, err)
	}
	return binary.BigEndian.Uint32(head[12:16]), nil
}
