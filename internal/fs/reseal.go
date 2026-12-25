package fs

import (
	"errors"
	"fmt"

	"mergedrive/internal/disk"
)

// ResealAll 把已占用的块逐块重封一遍（内容不变，只换密文 nonce）。
//
// 为什么需要它：v0.1.24 及更早的加密卷里，块头的"nonce 盐"恒为 0，nonce 只由
// 块号决定。同一个块被重写（超级块每次提交就是同一个块号）就会出现 GCM nonce
// 复用，属于可被分析、被伪造的严重问题。新版本写入时每块带新随机盐，但老块不会
// 自己变——要把老卷彻底洗一遍，就跑这个。
//
// 中断安全性：块之间互不影响，新旧格式都能读，所以中途掉电只是"一部分块洗过了"，
// 再跑一次就接着洗。
func (fs *FS) ResealAll(progress func(done, total uint64)) (uint64, error) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if !fs.sup.Encrypted() {
		return 0, errors.New("这个卷没有加密，不需要重封（nonce 复用只影响加密卷）")
	}
	// 前 3 个块（超级块 A/B、事务日志）是明文记录，不走块密封，不能当载荷读。
	total := uint64(0)
	for b := DataStart; b < fs.dev.NumBlocks(); b++ {
		if fs.used.test(b) {
			total++
		}
	}
	buf := make([]byte, disk.PayloadSize)
	var done, n uint64
	for b := DataStart; b < fs.dev.NumBlocks(); b++ {
		if !fs.used.test(b) {
			continue
		}
		if err := fs.dev.ReadBlock(b, buf); err != nil {
			return n, fmt.Errorf("块 %d 读不出来（先跑 mdrive fsck）: %w", b, err)
		}
		if err := fs.dev.WriteBlock(b, buf); err != nil {
			return n, fmt.Errorf("块 %d 写不回去: %w", b, err)
		}
		done++
		n++
		if progress != nil && n%4096 == 0 {
			progress(done, total)
		}
	}
	if progress != nil {
		progress(done, total)
	}
	// 元数据块刚被重写过，缓存里的节点还是旧密文对应的明文——明文没变，缓存仍然有效。
	return n, nil
}

// CountLegacySalts 数一数还有多少已占用的数据块是旧格式（盐为 0）。
// 加密卷才有意义；不加密的卷直接返回 0。
func (fs *FS) CountLegacySalts(progress func(done, total uint64)) (legacy, total uint64, err error) {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	if !fs.sup.Encrypted() {
		return 0, 0, nil
	}
	sd, ok := fs.dev.(interface{ SaltOf(uint64) (uint32, error) })
	if !ok {
		return 0, 0, errors.New("当前设备不支持读块盐（内存设备？）")
	}
	for b := DataStart; b < fs.dev.NumBlocks(); b++ {
		if !fs.used.test(b) {
			continue
		}
		salt, serr := sd.SaltOf(b)
		if serr != nil {
			return legacy, total, serr
		}
		total++
		if salt == 0 {
			legacy++
		}
		if progress != nil && total%4096 == 0 {
			progress(legacy, total)
		}
	}
	return legacy, total, nil
}
