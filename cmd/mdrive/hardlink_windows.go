//go:build windows

package main

import "os"

// Windows 上 os.FileInfo 拿不到稳定的 inode/链接数，硬链接保留在导入导出里直接跳过。
// （镜像内部依旧支持硬链接，只是从 NTFS 搬进来时不自动认。）
func fileID(info os.FileInfo) (dev, ino, nlink uint64, ok bool) {
	return 0, 0, 0, false
}
