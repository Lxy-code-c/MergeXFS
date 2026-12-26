package fs

import (
	"path"
)

// maxSymlinkHops 是沿符号链接链连续跟随的最大跳数。POSIX 常用 8 左右，
// 超过即判定为循环，避免恶意/误建的链接环把遍历拖死。
const maxSymlinkHops = 8

// Follow 沿符号链接链解析到最终目标（文件或目录）。
// 相对目标按所在目录解析；命中链接环或超过跳数返回 ErrSymlinkCycle。
// 返回解析后的路径与最终 inode；调用方据此再做读/列目录等操作。
func (fs *FS) Follow(p string) (string, *Inode, error) {
	visited := map[string]bool{}
	for i := 0; i <= maxSymlinkHops; i++ {
		in, err := fs.Stat(p)
		if err != nil {
			return p, nil, err
		}
		if !in.IsSymlink() {
			return p, in, nil
		}
		if visited[p] {
			return p, nil, ErrSymlinkCycle
		}
		visited[p] = true
		t, err := fs.Readlink(p)
		if err != nil {
			return p, nil, err
		}
		if !path.IsAbs(t) {
			t = path.Join(path.Dir(p), t)
		}
		p = path.Clean(t)
	}
	return p, nil, ErrSymlinkCycle
}
