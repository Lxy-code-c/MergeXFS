package main

import (
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"

	"mergedrive/internal/fs"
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
		// 加后缀不能把名字顶出 255 字节（Windows/NTFS 上限 255 个字符），
		// 否则"避让重名"这个动作本身就会让导出失败。
		suffix := fmt.Sprintf("~%d", n)
		cand := clipName(stem, suffix, ext, maxNameBytes)
		if !taken[strings.ToLower(cand)] {
			taken[strings.ToLower(cand)] = true
			return cand
		}
	}
}

// maxNameBytes 是单个文件名的保守上限（镜像里 MaxNameLen 也是 255 字节）。
const maxNameBytes = 255

// clipName 把 stem 按 rune 截短，保证 stem+suffix+ext 不超过 limit 字节。
func clipName(stem, suffix, ext string, limit int) string {
	for len(stem)+len(suffix)+len(ext) > limit && stem != "" {
		_, size := utf8.DecodeLastRuneInString(stem)
		stem = stem[:len(stem)-size]
	}
	return stem + suffix + ext
}

// importTarget 决定导入时一个源项目在卷里最终落到哪个名字。
//
// 起因：往 --casefold 卷里导入 "Report.txt" 和 "report.txt"（或 macOS 的 NFD
// 与 Windows 的 NFC 两份 "café.txt"）时，第二个会被当成同名直接覆盖第一个——
// 导入报"7 个文件"，卷里只剩 6 个，而且是静默的。
//
// 规则：
//   - 字节完全一致的名字 = 同一次导入的重跑，照常覆盖（保持幂等）；
//   - 只是折叠后同名（大小写/规范分解不同）= 另一个文件，改成 name~2 另存。
func importTarget(f *fs.FS, cache map[string]map[string]bool, target string, isDir bool) (string, bool, error) {
	in, err := f.Stat(target)
	if err != nil {
		rememberName(cache, target)
		return target, false, nil
	}
	if !dirHasExact(f, cache, target) {
		// 折叠后撞上别的写法：另起名字，绝不覆盖
		alt := target
		ext := ""
		stem := target
		if i := strings.LastIndexByte(target, '/'); i >= 0 {
			stem, ext = target[:i+1]+target[i+1:], ""
			if j := strings.LastIndexByte(target[i+1:], '.'); j > 0 {
				stem = target[:i+1] + target[i+1:][:j]
				ext = target[i+1:][j:]
			}
		}
		for n := 2; ; n++ {
			cand := fmt.Sprintf("%s~%d%s", stem, n, ext)
			// 上一次导入已经把这个源文件放在 report~2.txt 了：认领它，
			// 而不是一路 ~3、~4 地长下去（重复导入必须收敛）。
			if same, ok := foldEqualIn(f, cache, cand); ok {
				alt = same
				break
			}
			if _, err := f.Stat(cand); err != nil {
				alt = cand
				break
			}
		}
		rememberName(cache, alt)
		return alt, true, nil
	}
	// 名字一样：文件覆盖、目录合并，都是正常重跑
	if isDir && in.Type() != fs.TypeDir {
		return "", false, fmt.Errorf("%s 在卷里已经是一个文件，不能再当目录导入", target)
	}
	rememberName(cache, target)
	return target, false, nil
}

// foldEqualIn 在目录里找一个"只是大小写不同"的同名项（report~2.txt 与 Report~2.TXT），
// 找到就返回卷里现存的写法，供重复导入认领。
func foldEqualIn(f *fs.FS, cache map[string]map[string]bool, cand string) (string, bool) {
	dir, base := "/", cand
	if i := strings.LastIndexByte(cand, '/'); i >= 0 {
		dir, base = cand[:i], cand[i+1:]
		if dir == "" {
			dir = "/"
		}
	}
	set, ok := cache[dir]
	if !ok {
		set = map[string]bool{}
		if es, err := f.List(dir); err == nil {
			for _, e := range es {
				set[e.Name] = true
			}
		}
		cache[dir] = set
	}
	for name := range set {
		if strings.EqualFold(name, base) {
			if dir == "/" {
				return "/" + name, true
			}
			return dir + "/" + name, true
		}
	}
	return "", false
}

// dirHasExact 判断 target 的原始名字是否已经存在（而不是折叠后同名）。
func dirHasExact(f *fs.FS, cache map[string]map[string]bool, target string) bool {
	dir, base := "/", target
	if i := strings.LastIndexByte(target, '/'); i >= 0 {
		dir, base = target[:i], target[i+1:]
		if dir == "" {
			dir = "/"
		}
	}
	set, ok := cache[dir]
	if !ok {
		set = map[string]bool{}
		if es, err := f.List(dir); err == nil {
			for _, e := range es {
				set[e.Name] = true
			}
		}
		cache[dir] = set
	}
	return set[base]
}

func rememberName(cache map[string]map[string]bool, target string) {
	dir, base := "/", target
	if i := strings.LastIndexByte(target, '/'); i >= 0 {
		dir, base = target[:i], target[i+1:]
		if dir == "" {
			dir = "/"
		}
	}
	set, ok := cache[dir]
	if !ok {
		set = map[string]bool{}
		cache[dir] = set
	}
	set[base] = true
}
