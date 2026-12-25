//go:build !windows

package main

import (
	"fmt"
	"os"
)

// runStudioHeadless 在非 Windows 上和普通入口一样：直接开界面。
func runStudioHeadless() error { return cmdUI(nil) }

// fatalGUI 在非 Windows 上就是打印到 stderr 并退出（这些平台永远有终端或日志）。
func fatalGUI(err error) {
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "错误: %v\n", err)
	os.Exit(1)
}
