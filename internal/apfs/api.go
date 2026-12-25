// Package apfs 是一个纯 Go 的 APFS 只读解析层：能打开 APFS 容器（磁盘镜像、整盘设备、
// 带 GPT/APM 分区表的镜像），列出卷、浏览目录、按块读文件、读快照。
//
// 它来自作者自己的 apfslens（MIT）：只做「读」，任何时候都不会往被打开的盘写一个字节。
// 加密卷（FileVault）需要口令解密，本包不含解锁实现，遇到会返回明确的错误。
package apfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/blacktop/go-apfs/pkg/disk/dmg"
)

// ErrEncrypted 表示卷被 FileVault 加密，需要口令才能读。
var ErrEncrypted = errors.New("这是加密的 APFS 卷（FileVault），需要口令才能读；本版本不带解锁模块")

// Options 打开选项。
type Options struct {
	// PartOff / PartSize 指定容器在文件里的位置；都为 0 时自动探测分区表。
	PartOff  int64
	PartSize int64
	// Passphrase 是压缩/加密 dmg 的口令（普通镜像不需要）。
	Passphrase string
}

// VolInfo 一个 APFS 卷的概况。
type VolInfo struct {
	Index           int    `json:"index"`
	Oid             uint64 `json:"oid"`
	Name            string `json:"name"`
	Role            string `json:"role"`
	UUID            string `json:"uuid"`
	Capacity        uint64 `json:"capacity"`
	Used            uint64 `json:"used"`
	Files           uint64 `json:"files"`
	Dirs            uint64 `json:"dirs"`
	Snaps           uint64 `json:"snaps"`
	Encrypted       bool   `json:"encrypted"`
	Sealed          bool   `json:"sealed"`
	CaseInsensitive bool   `json:"caseInsensitive"`
	OpenErr         string `json:"openErr,omitempty"`
}

// Entry 目录里的一项。
type Entry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Link  bool   `json:"link"`
	Size  uint64 `json:"size"`
	Mtime int64  `json:"mtime"`
}

// SnapInfo 一个快照。
type SnapInfo struct {
	Name    string `json:"name"`
	Xid     uint64 `json:"xid"`
	Created int64  `json:"created"`
	Sblock  uint64 `json:"sblock"`
}

// Stat 一个条目的详情。
type Stat struct {
	Name   string `json:"name"`
	Size   uint64 `json:"size"`
	Type   string `json:"type"`
	Mode   uint32 `json:"mode"`
	Create int64  `json:"create"`
	Mod    int64  `json:"mod"`
	Owner  uint32 `json:"owner"`
	Group  uint32 `json:"group"`
}

// Container 打开着的 APFS 容器。
type Container struct {
	mu    sync.Mutex
	f     *os.File
	dm    *dmg.DMG // 压缩 dmg 时走这条路
	c     *apfsContainer
	path  string
	size  int64
	off   int64
	isDMG bool
}

// Open 以只读方式打开一个 APFS 容器。
// path 可以是镜像文件，也可以是整盘设备（Windows 用 \\.\PhysicalDrive1）。
func Open(path string, opt Options) (*Container, error) {
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, path[2:])
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	// 压缩 dmg：尾部 512 字节是 'koly' 资源叉。这种镜像 RAW 解不开，
	// 得先经 UDIF 解码器摊平（它内部会挑出 Apple_APFS 那个分区）。
	if isDMG(f) {
		f.Close()
		return openDMG(path, opt)
	}

	size := opt.PartSize
	st, serr := f.Stat()
	if serr == nil && st.Mode().IsRegular() {
		size = st.Size()
	} else if size <= 0 {
		size = deviceSize(f, 0)
	}
	if size <= 0 {
		f.Close()
		return nil, errors.New("拿不到大小：请确认这是个镜像文件或可访问的磁盘设备")
	}
	off := opt.PartOff

	// 先按「整体就是一个容器」试；不行再走分区表找 Apple_APFS。
	c, cerr := openAPFSContainer(io.NewSectionReader(f, off, size), size)
	if cerr != nil && off == 0 {
		if parts, _, perr := parseAppPartitionTable(f, 0); perr == nil {
			for _, p := range parts {
				if p.GUID != "7C3457EF-0000-11AA-AA11-00306543ECAC" {
					continue
				}
				if cc, e2 := openAPFSContainer(io.NewSectionReader(f, p.Off, p.Size), p.Size); e2 == nil {
					return &Container{f: f, c: cc, path: path, size: p.Size, off: p.Off}, nil
				}
			}
		}
		f.Close()
		return nil, fmt.Errorf("这个盘/镜像里没有可解析的 APFS 容器：%v", cerr)
	}
	if cerr != nil {
		f.Close()
		return nil, cerr
	}
	return &Container{f: f, c: c, path: path, size: size, off: off}, nil
}

// isDMG 判断是不是压缩 dmg（尾部 512 字节的签名是 koly）。
func isDMG(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Mode().IsRegular() == false || st.Size() < 512+4 {
		return false
	}
	buf := make([]byte, 4)
	if _, err := f.ReadAt(buf, st.Size()-512); err != nil {
		return false
	}
	return string(buf) == "koly"
}

// openDMG 用 UDIF 解码器打开压缩 dmg。
// 注意：加密 dmg（尾部签名 encrcdsa）要口令；口令错会在这里报错，不会写出任何东西。
func openDMG(path string, opt Options) (*Container, error) {
	d, err := dmg.Open(path, &dmg.Config{Password: opt.Passphrase})
	if err != nil {
		if opt.Passphrase == "" {
			return nil, fmt.Errorf("打不开这个 dmg（可能是加密的，需要口令）：%w", err)
		}
		return nil, err
	}
	size := int64(d.Footer.SectorCount) * 512
	if size <= 0 {
		if st, e := os.Stat(path); e == nil {
			size = st.Size()
		}
	}
	c, cerr := openAPFSContainer(d, size)
	if cerr != nil {
		d.Close()
		return nil, fmt.Errorf("这个 dmg 里没有可解析的 APFS 容器：%v", cerr)
	}
	return &Container{dm: d, c: c, path: path, size: size, isDMG: true}, nil
}

// Close 关掉底层文件（只读句柄）。
func (ct *Container) Close() error {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	if ct.dm != nil {
		err := ct.dm.Close()
		ct.dm = nil
		return err
	}
	if ct.f == nil {
		return nil
	}
	err := ct.f.Close()
	ct.f = nil
	return err
}

// Path 打开时的原始路径。
func (ct *Container) Path() string { return ct.path }

// Size 容器字节数。
func (ct *Container) Size() int64 { return ct.size }

// BlockSize APFS 块大小。
func (ct *Container) BlockSize() uint64 { return ct.c.bs }

// Notes 解析过程中的提醒（例如某些卷没解开）。
func (ct *Container) Notes() []string { return append([]string(nil), ct.c.notes...) }

// Volumes 列出容器里的卷。
func (ct *Container) Volumes() []VolInfo {
	out := make([]VolInfo, 0, len(ct.c.volumes))
	for i, v := range ct.c.volumes {
		out = append(out, VolInfo{
			Index: i, Oid: uint64(v.oid), Name: v.Name, Role: v.Role, UUID: v.UUID,
			Capacity: v.Capacity, Used: v.Used, Files: v.Files, Dirs: v.Dirs, Snaps: v.Snaps,
			Encrypted: v.Encrypted, Sealed: v.Sealed, CaseInsensitive: v.CaseInsensitive,
			OpenErr: v.OpenErr,
		})
	}
	// 完全没解开的加密卷也列出来，名字标出来，别让人以为盘是空的
	for i, lv := range ct.c.locked {
		out = append(out, VolInfo{
			Index: len(ct.c.volumes) + i, Oid: uint64(lv.Oid), Name: lv.Name, Role: lv.Role,
			UUID: lv.UUID, Capacity: lv.Capacity, Used: lv.Used, Files: lv.Files, Dirs: lv.Dirs,
			Snaps: lv.Snaps, Encrypted: true, OpenErr: ErrEncrypted.Error(),
		})
	}
	return out
}

func (ct *Container) volume(i int) (*apfsVolume, error) {
	if i < 0 || i >= len(ct.c.volumes) {
		return nil, fmt.Errorf("卷号 %d 不存在（共 %d 个可读卷）", i, len(ct.c.volumes))
	}
	v := ct.c.volumes[i]
	if v.Encrypted && v.OpenErr != "" {
		return nil, ErrEncrypted
	}
	return v, nil
}

// List 列出目录。path 用 "/" 开头的绝对路径。
func (ct *Container) List(vol int, path string) ([]Entry, error) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	v, err := ct.volume(vol)
	if err != nil {
		return nil, err
	}
	ents, err := v.listDirOpt(cleanAPFSPath(path), 0, false)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(ents))
	for _, e := range ents {
		out = append(out, Entry{
			Name: e.Name, Dir: e.Type == "dir", Link: e.Type == "link",
			Size: e.Size, Mtime: e.Mtime,
		})
	}
	return out, nil
}

// Stat 看一个条目的详情。
func (ct *Container) Stat(vol int, path string) (*Stat, error) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	v, err := ct.volume(vol)
	if err != nil {
		return nil, err
	}
	st, err := v.stat(cleanAPFSPath(path), 0)
	if err != nil {
		return nil, err
	}
	return &Stat{Name: st.Name, Size: st.Size, Type: st.Type, Mode: st.Mode,
		Create: st.Create, Mod: st.Mod, Owner: st.Owner, Group: st.Group}, nil
}

// Read 把一个文件读进 w，返回字节数。
func (ct *Container) Read(vol int, path string, w io.Writer) (int64, error) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	v, err := ct.volume(vol)
	if err != nil {
		return 0, err
	}
	return v.readFile(cleanAPFSPath(path), 0, w)
}

// ReadRange 读文件的一段（导出大文件时用，避免整份进内存）。
func (ct *Container) ReadRange(vol int, path string, off, length int64, w io.Writer) (int64, error) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	v, err := ct.volume(vol)
	if err != nil {
		return 0, err
	}
	return v.readFileRange(cleanAPFSPath(path), 0, off, length, w)
}

// Snapshots 列出卷里的快照。
func (ct *Container) Snapshots(vol int) ([]SnapInfo, error) {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	v, err := ct.volume(vol)
	if err != nil {
		return nil, err
	}
	snaps, err := v.snapshots()
	if err != nil {
		return nil, err
	}
	out := make([]SnapInfo, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, SnapInfo{Name: s.Name, Xid: s.Xid, Created: s.Created, Sblock: s.Sblock})
	}
	return out, nil
}

// cleanAPFSPath 把用户给的各种写法收敛成 APFS 里的绝对路径。
func cleanAPFSPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	if len(p) > 1 && strings.HasSuffix(p, "/") {
		p = p[:len(p)-1]
	}
	return p
}

// PlatformSupport 说明当前系统能不能直接读「整盘设备」。
func PlatformSupport() string {
	switch runtime.GOOS {
	case "linux":
		return "Linux 可读镜像，也能读块设备（/dev/sdX），需要相应读权限"
	case "darwin":
		return "macOS 可读镜像与 /dev/diskX（需要 sudo 或对盘有读权限）"
	case "windows":
		return "Windows 可读镜像文件；整盘用 \\\\.\\PhysicalDriveN（需管理员）"
	default:
		return runtime.GOOS + " 上只保证能读镜像文件"
	}
}
