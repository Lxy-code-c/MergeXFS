package main

import "testing"

// mkfs/df 自己打印的单位（MiB/GiB）必须能被自己解析回来，
// 否则用户照抄文档就报错，是最招人烦的那类自相矛盾。
func TestParseSizeUnits(t *testing.T) {
	ok := map[string]int64{
		"512":    512,
		"64K":    64 << 10,
		"64KB":   64 << 10,
		"64KiB":  64 << 10,
		"64mib":  64 << 20,
		"64M":    64 << 20,
		"64MB":   64 << 20,
		"64 MiB": 64 << 20,
		"1.5GiB": (3 << 30) / 2,
		"2T":     2 << 40,
		"4096B":  4096,
	}
	for in, want := range ok {
		got, err := parseSize(in)
		if err != nil {
			t.Fatalf("parseSize(%q) 报错: %v", in, err)
		}
		// parseSize 按块向上取整
		if got%4096 != 0 || got < want {
			t.Fatalf("parseSize(%q) = %d，期望 >= %d 且按块对齐", in, got, want)
		}
	}
	for _, bad := range []string{"", "abc", "-1M", "64X", "M"} {
		if _, err := parseSize(bad); err == nil {
			t.Fatalf("parseSize(%q) 应当报错", bad)
		}
		if _, err := parseByteSize(bad); err == nil {
			t.Fatalf("parseByteSize(%q) 应当报错", bad)
		}
	}
	if v, err := parseByteSize("2"); err != nil || v != 2 {
		t.Fatalf("parseByteSize(2) = %d, %v；截断必须精确到字节", v, err)
	}
	if v, err := parseByteSize("1MiB"); err != nil || v != 1<<20 {
		t.Fatalf("parseByteSize(1MiB) = %d, %v", v, err)
	}
}
