//go:build !windows

package disk

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockFile 给镜像加排他建议锁：两个 mdrive 进程同时写同一个镜像会互相覆盖，
// 这一层保证同一时刻只有一个进程能持有它。等待最多 5 秒再报错。
func lockFile(f *os.File) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			return fmt.Errorf("加锁失败: %w", err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("镜像正被另一个进程使用（等待 5 秒仍未释放）")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func unlockFile(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
