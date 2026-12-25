package fs

import (
	"strings"
	"unicode"

	"mergedrive/internal/btree"
)

// 名字折叠（casefold + 规范分解）
//
// 起因是跨系统的真实麻烦：macOS 的文件名是 NFD（é = e + U+0301），Windows/exFAT 是
// NFC（é = U+00E9），两边看着一样，在区分大小写的卷上却是两个不同的名字；同一个 U
// 盘插来插去，就会长出 "Café" 和 "Café" 两份文件（用户眼里是"垃圾文件"）。
//
// --casefold 卷做了两件事：
//   1. 规范分解（NFD）+ 逐个 rune 小写，得到比较用的"折叠名"；
//   2. 目录项哈希、查找、重名判断都用折叠名，但目录里存的仍是用户写的原始名字。
//
// 范围说明：分解表是 Unicode 15 的 canonical NFD（拉丁、希腊、西里尔、连字等），
// 不做 compatibility 分解（ﬀ 这类兼容字符不折叠），也不做土耳其语特殊规则。

// foldName 返回用于比较的折叠名。
func foldName(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if d, ok := nfdTable[r]; ok {
			for _, dr := range d {
				b.WriteRune(unicode.ToLower(dr))
			}
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// casefold 表示本卷的名字不区分大小写、并按规范分解比较。
func (fs *FS) casefold() bool { return fs.sup.Flags&FlagCasefold != 0 }

// nameKey 返回目录项在哈希桶里的键：折叠卷用折叠名算，其他卷用原名。
func (fs *FS) nameKey(name string) uint64 {
	if fs.casefold() {
		return hashName(foldName(name))
	}
	return hashName(name)
}

// nameEq 判断两个名字在本卷口径下是否同一个名字。
func (fs *FS) nameEq(a, b string) bool {
	if a == b {
		return true
	}
	if !fs.casefold() {
		return false
	}
	return foldName(a) == foldName(b)
}

// direntKey 是 btreeDirentKey 的折叠感知版本。
func (fs *FS) direntKey(dir uint64, name string) btree.Key {
	return btreeDirentKey(dir, fs.nameKey(name))
}
