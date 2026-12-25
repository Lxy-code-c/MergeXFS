package apfs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 这份 test.dmg 是 go-apfs 仓库自带的极小 APFS 样本（10 MiB 卷，根目录一个 README.md）。
// 用它把「打开 dmg → 找卷 → 列目录 → 读文件」整条链路钉住。
const sampleDMG = "testdata/test.dmg"

func openSample(t *testing.T) *Container {
	t.Helper()
	ct, err := Open(sampleDMG, Options{})
	if err != nil {
		t.Fatalf("打开样本 dmg: %v", err)
	}
	t.Cleanup(func() { ct.Close() })
	return ct
}

func TestOpenDMGAndVolumes(t *testing.T) {
	ct := openSample(t)
	if ct.BlockSize() != 4096 {
		t.Fatalf("块大小 = %d，期望 4096", ct.BlockSize())
	}
	vols := ct.Volumes()
	if len(vols) != 1 {
		t.Fatalf("卷数 = %d，期望 1", len(vols))
	}
	if vols[0].Name != "TEST" {
		t.Fatalf("卷名 = %q，期望 TEST", vols[0].Name)
	}
	if vols[0].Encrypted {
		t.Fatal("样本卷不该是加密的")
	}
	if vols[0].Capacity == 0 {
		t.Fatal("卷容量不该是 0")
	}
}

func TestListAndRead(t *testing.T) {
	ct := openSample(t)
	ents, err := ct.List(0, "/")
	if err != nil {
		t.Fatalf("列根目录: %v", err)
	}
	var readme *Entry
	for i := range ents {
		if ents[i].Name == "README.md" {
			readme = &ents[i]
		}
	}
	if readme == nil {
		t.Fatalf("根目录里没有 README.md：%+v", ents)
	}
	if readme.Dir {
		t.Fatal("README.md 不该是目录")
	}
	if readme.Size == 0 {
		t.Fatal("README.md 大小不该是 0")
	}
	if readme.Mtime <= 0 {
		t.Fatalf("README.md 修改时间 = %d，应大于 0", readme.Mtime)
	}

	var buf bytes.Buffer
	n, err := ct.Read(0, "/README.md", &buf)
	if err != nil {
		t.Fatalf("读文件: %v", err)
	}
	if uint64(n) != readme.Size {
		t.Fatalf("读到 %d 字节，大小字段是 %d", n, readme.Size)
	}
	if !strings.Contains(buf.String(), "APFS") {
		t.Fatalf("内容不像 APFS 的 README：%.80q", buf.String())
	}

	st, err := ct.Stat(0, "/README.md")
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Type != "file" {
		t.Fatalf("类型 = %q，期望 file", st.Type)
	}
	if st.Size != readme.Size {
		t.Fatalf("stat 大小 %d 与列表 %d 不一致", st.Size, readme.Size)
	}
}

func TestReadRange(t *testing.T) {
	ct := openSample(t)
	full := &bytes.Buffer{}
	if _, err := ct.Read(0, "/README.md", full); err != nil {
		t.Fatal(err)
	}
	part := &bytes.Buffer{}
	n, err := ct.ReadRange(0, "/README.md", 0, 16, part)
	if err != nil {
		t.Fatalf("区间读: %v", err)
	}
	if n != 16 {
		t.Fatalf("区间读返回 %d 字节", n)
	}
	if part.String() != full.String()[:16] {
		t.Fatalf("区间读内容不对：%q vs %q", part.String(), full.String()[:16])
	}
}

func TestErrors(t *testing.T) {
	ct := openSample(t)
	if _, err := ct.List(0, "/definitely-not-here"); err == nil {
		t.Fatal("不存在的目录应当报错")
	}
	if _, err := ct.Read(0, "/definitely-not-here", &bytes.Buffer{}); err == nil {
		t.Fatal("不存在的文件应当报错")
	}
	if _, err := ct.List(9, "/"); err == nil {
		t.Fatal("越界的卷号应当报错")
	}

	// 完全不是 APFS 的文件
	junk := filepath.Join(t.TempDir(), "junk.img")
	if err := os.WriteFile(junk, bytes.Repeat([]byte{0x5A}, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(junk, Options{}); err == nil {
		t.Fatal("随机字节不该被当成 APFS 容器")
	}
	if _, err := Open(filepath.Join(t.TempDir(), "missing.dmg"), Options{}); err == nil {
		t.Fatal("不存在的路径应当报错")
	}
}

func TestCleanPath(t *testing.T) {
	cases := map[string]string{
		"":        "/",
		"/":       "/",
		"a":       "/a",
		"/a/":     "/a",
		"/a//b":   "/a/b",
		"\\a\\b":  "/a/b",
		"/a/b/c/": "/a/b/c",
	}
	for in, want := range cases {
		if got := cleanAPFSPath(in); got != want {
			t.Fatalf("cleanAPFSPath(%q) = %q，期望 %q", in, got, want)
		}
	}
}
