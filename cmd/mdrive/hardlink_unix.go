//go:build !windows

package main

import (
	"os"
	"syscall"
)

// fileID 取出设备号 + inode 号 + 硬链接数，用来在导入/导出时认出"同一个文件的多个名字"。
// 只有 Nlink > 1 才有意义；拿不到就返回 ok=false，调用方按普通文件处理。
func fileID(info os.FileInfo) (dev, ino, nlink uint64, ok bool) {
	st, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), uint64(st.Nlink), true
}
