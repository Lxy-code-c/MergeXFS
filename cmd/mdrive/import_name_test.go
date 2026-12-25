package main

import (
	"testing"

	"mergedrive/internal/disk"
	"mergedrive/internal/fs"
)

func newTestFS(t *testing.T) *fs.FS {
	t.Helper()
	sealer, err := disk.NewSealer(nil)
	if err != nil {
		t.Fatal(err)
	}
	dev := disk.NewMemDevice(512, sealer)
	v, err := fs.Format(dev, fs.FormatOptions{SizeBlocks: 512, Casefold: true})
	if err != nil {
		t.Fatalf("mkfs: %v", err)
	}
	return v
}

// 折叠卷导入 "Report.txt" 之后再来 "report.txt"：必须另存，不能覆盖。
func TestImportTargetRenamesFoldCollision(t *testing.T) {
	v := newTestFS(t)
	if err := v.WriteFile("/Report.txt", []byte("A")); err != nil {
		t.Fatal(err)
	}
	cache := map[string]map[string]bool{}
	got, renamed, err := importTarget(v, cache, "/report.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if !renamed || got != "/report~2.txt" {
		t.Fatalf("应改名到 /report~2.txt，实际 %q renamed=%v", got, renamed)
	}
	// 同一名字再来一次是"重跑"，照常覆盖
	if got2, r2, err := importTarget(v, cache, "/Report.txt", false); err != nil || r2 || got2 != "/Report.txt" {
		t.Fatalf("同名重导不该改名: %q %v %v", got2, r2, err)
	}
}

// 重复导入必须收敛：第二次仍应认领 report~2.txt，而不是长成 ~3。
func TestImportTargetConverges(t *testing.T) {
	v := newTestFS(t)
	if err := v.WriteFile("/Report.txt", []byte("A")); err != nil {
		t.Fatal(err)
	}
	if err := v.WriteFile("/report~2.txt", []byte("a")); err != nil {
		t.Fatal(err)
	}
	cache := map[string]map[string]bool{}
	got, renamed, err := importTarget(v, cache, "/report.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	if !renamed || got != "/report~2.txt" {
		t.Fatalf("应认领已有的 report~2.txt，实际 %q", got)
	}
}

// 目录与文件同名冲突时要说清楚，而不是硬覆盖。
func TestImportTargetRejectsFileDirClash(t *testing.T) {
	v := newTestFS(t)
	if err := v.WriteFile("/thing", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := importTarget(v, map[string]map[string]bool{}, "/thing", true); err == nil {
		t.Fatal("文件位置要当目录导入时必须报错")
	}
}
