package main

import (
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPortableName(t *testing.T) {
	cases := []struct {
		in          string
		portability bool
		want        string
	}{
		{"normal.txt", true, "normal.txt"},
		{"中文名.md", true, "中文名.md"},
		{"a:b", false, "a%3Ab"}, // 非法字符始终转义，与系统无关
		{"a:b", true, "a%3Ab"},
		{"CON", true, "_CON"},           // Windows 设备名
		{"con.txt", true, "_con.txt"},   // 带扩展名同样是设备名
		{"COM7.log", true, "_COM7.log"}, //
		{"CONSOLE", true, "CONSOLE"},    // 只是前缀像，不误伤
		{"trail.", true, "trail%2E"},    // 结尾点会被 Windows 丢掉
		{"trail ", true, "trail%20"},    // 结尾空格同理
		{"trail.", false, "trail."},     // 不开 portability 就保持原样
		{"a|b?c", true, "a%7Cb%3Fc"},    //
	}
	for _, c := range cases {
		if got := portableName(c.in, c.portability); got != c.want {
			t.Errorf("portableName(%q, %v) = %q，期望 %q", c.in, c.portability, got, c.want)
		}
	}
}

func TestUniqueName(t *testing.T) {
	taken := map[string]bool{}
	for _, name := range []string{"a.txt", "A.TXT", "a~2.txt", "b"} {
		uniqueName(name, taken)
	}
	// a.txt 占位；A.TXT 大小写撞车 → A~2.TXT；但 a~2.txt 已经被占，
	// 所以 A.TXT 只能退到 A~3.TXT。
	if !taken["a~3.txt"] {
		t.Fatalf("大小写冲突没有正确避让: %v", taken)
	}
	if got := uniqueName("A.TXT", taken); got != "A~4.TXT" {
		t.Fatalf("A.TXT 再次冲突应继续退让，得到 %q", got)
	}
}

// 构造/损坏的镜像可以给出 "."、".."、含 "/" 的名字。
// 导出时 filepath.Join(目标目录, 名字) 一旦拿到 ".." 就会写到目标目录之外，
// 所以这些名字必须在导出名转换阶段就被转义掉。
func TestExportNameBlocksTraversal(t *testing.T) {
	cases := map[string]string{
		".":       "%2E",
		"..":      "%2E%2E",
		"...":     "...", // 不是 . 也不是 ..，合法名字，不动
		"a/b":     "a%2Fb",
		"../evil": "..%2Fevil", // 斜杠被转义后就只是普通文件名，跳不出去
		"a\x00b":  "a%00b",
		"正常.txt":  "正常.txt",
	}
	for in, want := range cases {
		got := exportName(in)
		if got != want {
			t.Fatalf("exportName(%q) = %q，期望 %q", in, got, want)
		}
		if strings.ContainsAny(got, `/\`) || got == "." || got == ".." {
			t.Fatalf("exportName(%q) 仍然可以逃出目录：%q", in, got)
		}
	}
	// 真正落盘时再确认一次：拼出来的路径必须还在目标目录里
	base := "/tmp/mdrive-export"
	for _, in := range []string{"..", "../x", "a/b", ".", "../../etc/passwd"} {
		got := filepath.Join(base, exportName(in))
		if !strings.HasPrefix(got, base+string(filepath.Separator)) {
			t.Fatalf("名字 %q 导出成 %q，跑出了 %q", in, got, base)
		}
	}
}

// 长名 + 避让后缀不能超 255 字节，否则"改名"直接变成导出失败。
func TestUniqueNameStaysWithinLimit(t *testing.T) {
	long := strings.Repeat("a", 250) + ".txt"
	taken := map[string]bool{strings.ToLower(long): true}
	got := uniqueName(long, taken)
	if len(got) > maxNameBytes {
		t.Fatalf("改名后 %d 字节，超过上限: %q", len(got), got)
	}
	if !strings.HasSuffix(got, "~2.txt") {
		t.Fatalf("后缀不对: %q", got)
	}
	// UTF-8 多字节也不能被截半个字符
	cn := strings.Repeat("文", 83) + ".txt" // 249+4 字节
	taken2 := map[string]bool{strings.ToLower(cn): true}
	got2 := uniqueName(cn, taken2)
	if !utf8.ValidString(got2) || len(got2) > maxNameBytes {
		t.Fatalf("截断把字符切坏了: %q", got2)
	}
}
