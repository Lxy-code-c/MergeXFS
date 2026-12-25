//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

// runStudioHeadless 是给"没有控制台"的 Windows GUI 版本用的启动路径：
// 没有终端可打印，出错也不能静默消失——统一写日志，再弹一个消息框告诉人发生了什么。
func runStudioHeadless() error {
	// 界面里的提示（"没有指定镜像，使用默认卷……"）在 GUI 版本里看不到，
	// 但留着不影响功能；真正的错误由 fatalGUI 弹窗 + 日志兜住。
	return cmdUI(nil)
}

// studioLogPath 返回 GUI 版本的日志位置：%LOCALAPPDATA%\MergeDrive\studio.log
// （取不到就用用户目录下的 MergeDrive\studio.log）。
func studioLogPath() string {
	base, err := os.UserCacheDir() // Windows 上是 %LOCALAPPDATA%
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil || home == "" {
			return ""
		}
		base = filepath.Join(home, "MergeDrive")
	}
	dir := filepath.Join(base, "MergeDrive")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	return filepath.Join(dir, "studio.log")
}

// appendStudioLog 把一行带时间的记录追加进日志（失败就算了，不能因为日志写不了而崩）。
func appendStudioLog(line string) {
	p := studioLogPath()
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), line)
}

// messageBox 弹一个 Windows 原生消息框（GUI 版本唯一的"说话"方式）。
func messageBox(title, text string) {
	const mbIconError = 0x00000010
	user32 := syscall.NewLazyDLL("user32.dll")
	proc := user32.NewProc("MessageBoxW")
	t, _ := syscall.UTF16PtrFromString(text)
	c, _ := syscall.UTF16PtrFromString(title)
	_, _, _ = proc.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), mbIconError)
}

// fatalGUI 收尾：写日志 + 弹窗，然后退出。err 为 nil 表示正常结束（用户关掉服务）。
func fatalGUI(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	appendStudioLog("错误: " + msg)
	messageBox("MergeDrive Studio 启动失败", msg+"\n\n日志："+studioLogPath())
	os.Exit(1)
}
