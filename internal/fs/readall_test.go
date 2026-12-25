package fs

import (
	"errors"
	"testing"
)

// 坏镜像里 inode 的 Size 可以被改得很大：ReadAll 不能先按这个假尺寸预分配，
// 否则在还没读到任何 extent 之前就 OOM。
func TestReadAllDoesNotTrustSize(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	body := []byte("hello-hostile-size")
	if err := f.WriteFile("/x", body); err != nil {
		t.Fatal(err)
	}

	// 正常往返：内容一字不差
	got, err := f.ReadAll("/x")
	if err != nil || string(got) != string(body) {
		t.Fatalf("正常读取不对: %v %q", err, got)
	}

	// 把存储里的 inode 尺寸改成天文数字，再读必须报 ErrTooBig，而不是分配 1 EiB。
	tx := f.Begin()
	in, err := tx.resolve("/x")
	if err != nil {
		t.Fatal(err)
	}
	in.Size = 1 << 60
	if err := tx.putInode(in); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if _, err := f.ReadAll("/x"); !errors.Is(err, ErrTooBig) {
		t.Fatalf("假尺寸应当报 ErrTooBig，实际 %v", err)
	}
}
