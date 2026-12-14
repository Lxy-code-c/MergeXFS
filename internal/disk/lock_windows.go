//go:build windows

package disk

import (
	"fmt"
	"os"
	"time"
)

// lockFile 在 Windows 上用“同目录锁文件”实现互斥（Go 标准库没有文件锁的
// 跨平台封装，O_EXCL 创建是唯一可靠的原子动作）。
// 代价：进程被强杀会留下锁文件，需要手工删除——错误信息里会写清楚。
func lockFile(f *os.File) error {
	name := f.Name() + ".lock"
	deadline := time.Now().Add(5 * time.Second)
	for {
		fh, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(fh, "%d\n", os.Getpid())
			fh.Close()
			return nil
		}
		if !os.IsExist(err) {
			return fmt.Errorf("加锁失败: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("镜像正被另一个进程使用（锁文件 %s，若确认无进程占用可直接删除）", name)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func unlockFile(f *os.File) { _ = os.Remove(f.Name() + ".lock") }
