//go:build windows

package apfs

import (
	"os"
	"syscall"
)

// deviceSize 在 Windows 上对 \\.\PhysicalDriveN / \\.\X: 这类设备取大小。
// 普通文件走 os.File.Stat；设备句柄 Stat 拿不到真实大小，退回 hint。
func deviceSize(f *os.File, hint int64) int64 {
	if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
		return st.Size()
	}
	if hint > 0 {
		return hint
	}
	// 用 DeviceIoControl(IOCTL_DISK_GET_LENGTH_INFO) 问驱动要长度
	const ioctlDiskGetLengthInfo = 0x0007405C
	var length int64
	var returned uint32
	h := syscall.Handle(f.Fd())
	err := syscall.DeviceIoControl(h, ioctlDiskGetLengthInfo,
		nil, 0,
		(*byte)(unsafePtr(&length)), 8, &returned, nil)
	if err == nil && length > 0 {
		return length
	}
	return 0
}

func isBlockDevice(fi os.FileInfo) bool {
	return fi != nil && fi.Mode()&os.ModeDevice != 0
}
