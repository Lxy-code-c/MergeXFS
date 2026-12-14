//go:build !fuse

package main

import "fmt"

func cmdMount(args []string) error {
	fmt.Println("当前二进制未包含 FUSE 挂载支持。")
	fmt.Println("在 Linux/macOS 上重新构建： go build -tags fuse -o mxfs ./cmd/mxfs")
	fmt.Println("（需要 FUSE：Linux 安装 fuse3，macOS 安装 macFUSE）")
	fmt.Println()
	fmt.Println("不挂载也能完整访问卷内容，例如：")
	fmt.Println("  mxfs export disk.mxfs ./out     # 导出为普通目录")
	fmt.Println("  mxfs ls disk.mxfs / -l          # 直接浏览")
	return nil
}
