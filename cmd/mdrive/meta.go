package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

var errUnsupportedMeta = errors.New("元数据文件版本不认识（只认 version 1）")

// 目录元数据旁挂文件
//
// `export --xattrs --times` 会往每个目录里写一份 .mxfs-meta.json，
// 把"镜像里但普通文件系统装不下"的东西记下来：扩展属性（macOS 资源分支就在这里）
// 和 修改时间 / 权限。`import --xattrs --times` 再把它贴回去，于是
// "macOS 资源分支 → U 盘 → 另一台机器" 也能原样往返。
//
// 这个文件本身永远不参与导入导出（IsJunkName 认识它），也不会因为
// 用户没开开关而出现——默认行为与以前完全一致。
const metaFileName = ".mxfs-meta.json"

type metaEntry struct {
	Mode   uint32            `json:"mode,omitempty"`
	Mtime  int64             `json:"mtime,omitempty"`
	Xattrs map[string]string `json:"xattrs,omitempty"` // base64，属性值可能不是文本
}

type metaDoc struct {
	Version int                  `json:"version"`
	Files   map[string]metaEntry `json:"files"`
}

func writeMeta(dir string, files map[string]metaEntry) error {
	if len(files) == 0 {
		return nil
	}
	data, err := json.MarshalIndent(metaDoc{Version: 1, Files: files}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(dir, metaFileName), data, 0o644)
}

func readMeta(dir string) (map[string]metaEntry, error) {
	data, err := os.ReadFile(filepath.Join(dir, metaFileName))
	if err != nil {
		return nil, err
	}
	var doc metaDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.Version != 1 {
		return nil, errUnsupportedMeta
	}
	if doc.Files == nil {
		doc.Files = map[string]metaEntry{}
	}
	return doc.Files, nil
}
