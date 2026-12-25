package fs

import "testing"

func newFindFS(t *testing.T) *FS {
	t.Helper()
	f, _ := mkfsMem(t, 4096, FormatOptions{Compress: true, Dedup: true})
	if err := f.Mkdir("/a", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/b", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir("/b/c", 0o755); err != nil {
		t.Fatal(err)
	}
	for p, body := range map[string]string{
		"/a/照片-001.txt":   "one",
		"/b/c/照片-002.txt": "two",
		"/b/报告.DOCX":      "three",
	} {
		if err := f.WriteFile(p, []byte(body)); err != nil {
			t.Fatalf("写 %s: %v", p, err)
		}
	}
	return f
}

func TestFindByName(t *testing.T) {
	f := newFindFS(t)
	hits, err := f.Find(FindOpts{Pattern: "照片"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("按包含匹配应有 2 条，实际 %d: %+v", len(hits), hits)
	}
	for _, h := range hits {
		if h.Dir || h.Size != 3 {
			t.Fatalf("命中项字段不对: %+v", h)
		}
	}

	// 通配 + 忽略大小写
	hits, err = f.Find(FindOpts{Pattern: "*.docx", IgnoreCase: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Path != "/b/报告.DOCX" {
		t.Fatalf("通配匹配不对: %+v", hits)
	}
	// 大小写敏感时不该命中
	hits, _ = f.Find(FindOpts{Pattern: "*.docx"})
	if len(hits) != 0 {
		t.Fatalf("大小写敏感时不该命中: %+v", hits)
	}

	// 只要目录
	hits, err = f.Find(FindOpts{Pattern: "c", DirsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !hits[0].Dir || hits[0].Path != "/b/c" {
		t.Fatalf("目录匹配不对: %+v", hits)
	}
	// 只要文件
	hits, _ = f.Find(FindOpts{Pattern: "a", FilesOnly: true})
	if len(hits) != 0 {
		t.Fatalf("FilesOnly 时不该返回目录: %+v", hits)
	}
}

func TestFindLimitsAndErrors(t *testing.T) {
	f := newFindFS(t)
	hits, err := f.Find(FindOpts{Pattern: "*", Max: 2})
	if err == nil {
		t.Fatal("撞到上限应当给出提示")
	}
	if len(hits) != 2 {
		t.Fatalf("上限 2，实际返回 %d 条", len(hits))
	}
	if _, err := f.Find(FindOpts{Pattern: ""}); err == nil {
		t.Fatal("空关键词应当报错")
	}
	long := make([]byte, FindPatternMax+1)
	for i := range long {
		long[i] = 'x'
	}
	if _, err := f.Find(FindOpts{Pattern: string(long)}); err == nil {
		t.Fatal("超长关键词应当报错")
	}
}

// 快照差异：加一条、删一条、改一条，目录 mtime 变化不该被算成差异。
func TestDiffSnapshot(t *testing.T) {
	f := newFindFS(t)
	snap, err := f.Snapshot("base")
	if err != nil {
		t.Fatal(err)
	}
	// 快照建完之后改卷
	if err := f.WriteFile("/a/照片-001.txt", []byte("one-changed-longer")); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove("/b/报告.DOCX"); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteFile("/a/新.txt", []byte("new")); err != nil {
		t.Fatal(err)
	}

	ents, err := f.DiffSnapshot(snap.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]DiffEntry{}
	for _, e := range ents {
		got[e.Path] = e
	}
	if len(ents) != 3 {
		t.Fatalf("应当正好 3 处差异，实际 %d: %+v", len(ents), ents)
	}
	if e, ok := got["/a/新.txt"]; !ok || e.Kind != DiffAdded || e.NewSize != 3 {
		t.Fatalf("新增项不对: %+v", e)
	}
	if e, ok := got["/b/报告.DOCX"]; !ok || e.Kind != DiffRemoved || e.OldSize != 5 {
		t.Fatalf("删除项不对: %+v", e)
	}
	if e, ok := got["/a/照片-001.txt"]; !ok || e.Kind != DiffModified || e.OldSize != 3 || e.NewSize != 18 {
		t.Fatalf("修改项不对: %+v", e)
	}
	// 目录 /a 的 mtime 变了，但不该单独报一条
	if _, ok := got["/a"]; ok {
		t.Fatal("目录仅 mtime 变化不该算差异")
	}

	// 没有变化时必须干净
	if err := f.DeleteSnapshot(snap.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DiffSnapshot(snap.ID); err == nil {
		t.Fatal("快照已删，diff 应当报不存在")
	}
}

// 快照没改动时 diff 应为空；回滚后 diff 也该为空。
func TestDiffSnapshotStableAndRollback(t *testing.T) {
	f := newFindFS(t)
	snap, err := f.Snapshot("stable")
	if err != nil {
		t.Fatal(err)
	}
	if ents, err := f.DiffSnapshot(snap.ID); err != nil || len(ents) != 0 {
		t.Fatalf("刚建的快照不该有差异: %v %+v", err, ents)
	}
	if err := f.WriteFile("/z.txt", []byte("zz")); err != nil {
		t.Fatal(err)
	}
	if ents, _ := f.DiffSnapshot(snap.ID); len(ents) != 1 {
		t.Fatalf("应当只有 1 处差异: %+v", ents)
	}
	if err := f.Rollback(snap.ID); err != nil {
		t.Fatal(err)
	}
	if ents, err := f.DiffSnapshot(snap.ID); err != nil || len(ents) != 0 {
		t.Fatalf("回滚后应当没有差异: %v %+v", err, ents)
	}
	if _, err := f.Stat("/z.txt"); err == nil {
		t.Fatal("回滚后 /z.txt 应当消失")
	}
}

// 加密卷重封：内容不能变，重开后仍然健康。
func TestResealAllKeepsContent(t *testing.T) {
	f, dev := mkfsMemPass(t, 4096, "hardenpass1", FormatOptions{Passphrase: "hardenpass1", Compress: true, Dedup: true})
	if err := f.Mkdir("/d", 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("重封测试：内容必须一字不差")
	if err := f.WriteFile("/d/f.txt", body); err != nil {
		t.Fatal(err)
	}
	n, err := f.ResealAll(nil)
	if err != nil {
		t.Fatalf("重封失败: %v", err)
	}
	if n == 0 {
		t.Fatal("一个块都没重封，说明遍历没走到数据区")
	}
	got, err := f.ReadAll("/d/f.txt")
	if err != nil || string(got) != string(body) {
		t.Fatalf("重封后内容变了: %v %q", err, got)
	}
	// 关掉再开，确认落盘的是可读的新密文
	_ = f.Close()
	f2, err := Open(dev, OpenOptions{Passphrase: "hardenpass1"})
	if err != nil {
		t.Fatalf("重开后打不开: %v", err)
	}
	got, err = f2.ReadAll("/d/f.txt")
	if err != nil || string(got) != string(body) {
		t.Fatalf("重开后内容不对: %v %q", err, got)
	}
	if _, err := f2.ResealAll(nil); err != nil {
		t.Fatalf("再洗一遍应当幂等: %v", err)
	}
}

// 明文卷不该允许重封（那是无意义操作，容易让人误以为加密了）。
func TestResealAllRejectsPlain(t *testing.T) {
	f, _ := mkfsMem(t, 256, FormatOptions{})
	if _, err := f.ResealAll(nil); err == nil {
		t.Fatal("明文卷重封应当报错")
	}
}

func TestUsage(t *testing.T) {
	f := newFindFS(t)
	if err := f.Symlink("/a/照片-001.txt", "/link"); err != nil {
		t.Fatal(err)
	}
	u, err := f.Usage("/")
	if err != nil {
		t.Fatal(err)
	}
	// 三个文件：one(3)+two(3)+three(5)=11 B；目录：/、/a、/b、/b/c 共 4；符号链接 1。
	if u.Bytes != 11 || u.Files != 3 || u.Dirs != 4 || u.Links != 1 {
		t.Fatalf("根目录统计不对: %+v", u)
	}
	ua, err := f.Usage("/a")
	if err != nil {
		t.Fatal(err)
	}
	if ua.Bytes != 3 || ua.Files != 1 || ua.Dirs != 1 {
		t.Fatalf("/a 统计不对: %+v", ua)
	}
	ul, err := f.Usage("/link")
	if err != nil {
		t.Fatal(err)
	}
	if ul.Links != 1 || ul.Files != 0 {
		t.Fatalf("链接统计不对: %+v", ul)
	}
}
