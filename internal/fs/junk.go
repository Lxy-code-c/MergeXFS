package fs

import "strings"

// 跨系统搬文件时最常见的"垃圾文件"：Windows 的回收站/卷信息/缩略图，
// macOS 的 AppleDouble（._ 开头）、Spotlight/Trash 索引，以及 Linux 的 .Trash-*。
// 它们不是用户数据，却会在另一套系统上变成一堆看不懂的怪文件——
// 正是 exFAT 那种"横跨两个系统就长出一堆垃圾"的锅（其实多半是这些元数据）。
//
// 判定只做"名字级"匹配，不递归、不看内容，误判风险低；import / export 默认跳过，
// 想保留用 --keep-junk。
var junkExact = map[string]bool{
	// Windows
	"system volume information": true,
	"$recycle.bin":              true,
	"recycler":                  true,
	"desktop.ini":               true,
	"thumbs.db":                 true,
	"ehthumbs.db":               true,
	"found.000":                 true,
	"pagefile.sys":              true,
	"hiberfil.sys":              true,
	"swapfile.sys":              true,
	// macOS
	".ds_store":                           true,
	".spotlight-v100":                     true,
	".trashes":                            true,
	".fseventsd":                          true,
	".temporaryitems":                     true,
	".apdisk":                             true,
	".documentrevisions-v100":             true,
	".com.apple.timemachine.donotpresent": true,
	// Linux（挂载过的 U 盘）
	".trash": true,
	// 本工具自己的目录元数据（export --xattrs/--times 生成，import 单独处理）
	".mxfs-meta.json": true,
}

var junkPrefixes = []string{
	"._",      // macOS AppleDouble：和真实文件成对出现，跨系统后满屏
	".trash-", // Linux .Trash-1000
	"$extend", // NTFS 元数据目录
}

// IsJunkName 判断一个名字是不是跨系统垃圾（大小写不敏感，Windows 上本来就不区分）。
func IsJunkName(name string) bool {
	lower := strings.ToLower(name)
	if junkExact[lower] {
		return true
	}
	for _, p := range junkPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}
