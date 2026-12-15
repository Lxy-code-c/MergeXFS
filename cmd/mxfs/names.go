package main

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
)

// 目标系统默认是否大小写不敏感。导出到这类系统时，"README" 和 "readme"
// 会落到同一个文件上，后者把前者冲掉——必须提前避让。
func defaultCaseInsensitive() bool {
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
}

// Windows 设备名：即便带扩展名（CON.txt）也建不出来。
var winReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// portableName 把镜像里的名字翻译成目标系统能安全创建的名字。
// 非法字符（\:*?"<>|% 及控制字符）始终按 %XX 转义，保证同一个镜像
// 导出到任何系统得到同样的名字；portability 打开时再处理
// Windows 设备名和结尾的点/空格（这两类在 Windows 上会被静默改写或直接失败）。
func portableName(name string, portability bool) string {
	out := exportName(name)
	if !portability {
		return out
	}
	for len(out) > 0 && (out[len(out)-1] == '.' || out[len(out)-1] == ' ') {
		c := out[len(out)-1]
		out = out[:len(out)-1] + fmt.Sprintf("%%%02X", c)
	}
	if out == "" {
		out = "%00"
	}
	base := out
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	if winReserved[strings.ToUpper(base)] {
		out = "_" + out
	}
	return out
}

// uniqueName 在同一个目录里避让大小写冲突：a.txt / A.TXT → a.txt / A~2.TXT。
func uniqueName(name string, taken map[string]bool) string {
	if !taken[strings.ToLower(name)] {
		taken[strings.ToLower(name)] = true
		return name
	}
	ext := ""
	stem := name
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		stem, ext = name[:i], name[i:]
	}
	// 名字本身已经带 ~2 后缀时先剥掉，否则会叠成 a~2~2.txt
	if i := strings.LastIndexByte(stem, '~'); i > 0 {
		if _, err := strconv.Atoi(stem[i+1:]); err == nil {
			stem = stem[:i]
		}
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s~%d%s", stem, n, ext)
		if !taken[strings.ToLower(cand)] {
			taken[strings.ToLower(cand)] = true
			return cand
		}
	}
}
