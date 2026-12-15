package main

import "testing"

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
