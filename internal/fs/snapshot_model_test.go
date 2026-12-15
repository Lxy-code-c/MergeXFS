package fs

import (
	"bytes"
	"fmt"
	mrand "math/rand"
	"testing"
)

func newRnd(seed int64) *mrand.Rand { return mrand.New(mrand.NewSource(seed)) }

func randBytes(r *mrand.Rand, n int) []byte {
	b := make([]byte, n)
	r.Read(b)
	return b
}

// TestSpaceAccounting 反复"写入-删除"之后空间必须回到原点：块泄漏是长期使用中最隐蔽的故障。
func TestSpaceAccounting(t *testing.T) {
	f, _ := mkfsMem(t, 4096, FormatOptions{Compress: true, Dedup: true})
	defer f.Close()

	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	_, base, _ := f.Statfs()
	data := bytes.Repeat([]byte("leak-check-payload|"), 2000) // ≈ 38 KB，压不动，正好 10 个块
	for i := 0; i < 200; i++ {
		p := "/cycle.bin"
		if err := f.WriteFile(p, data); err != nil {
			t.Fatalf("第 %d 轮写入: %v", i, err)
		}
		if err := f.Remove(p); err != nil {
			t.Fatalf("第 %d 轮删除: %v", i, err)
		}
		if i%50 == 49 {
			if _, err := f.GC(); err != nil {
				t.Fatalf("第 %d 轮 GC: %v", i, err)
			}
		}
	}
	if _, err := f.GC(); err != nil {
		t.Fatal(err)
	}
	total, used, _ := f.Statfs()
	if used > base+32 { // 树节点允许有一点历史残留
		t.Fatalf("200 轮增删后泄漏了 %d 块（基线 %d，现在 %d，共 %d）", used-base, base, used, total)
	}
	rep, err := f.Fsck(false)
	if err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
}

// TestSnapshotModel 随机操作 + 快照 + 回滚 + GC，全程与内存模型对照。
// 快照是 O(1) 指针切换，最容易出的错是"回滚后指向了已被回收的块"。
func TestSnapshotModel(t *testing.T) {
	f, dev := mkfsMem(t, 8192, FormatOptions{Compress: true, Dedup: true})
	defer f.Close()

	type snap struct {
		id   uint64
		gen  uint64
		body map[string]string
	}
	model := map[string]string{}
	var snaps []snap
	rnd := newRnd(20251215)
	snapSeq := 0

	must := func(err error, what string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	for step := 0; step < 300; step++ {
		switch rnd.Intn(10) {
		case 0, 1, 2: // 写
			p := fmt.Sprintf("/f%d", rnd.Intn(12))
			body := string(randBytes(rnd, rnd.Intn(9000)))
			must(f.WriteFile(p, []byte(body)), "write "+p)
			model[p] = body
		case 3: // 删除
			p := fmt.Sprintf("/f%d", rnd.Intn(12))
			if _, ok := model[p]; ok {
				must(f.Remove(p), "remove "+p)
				delete(model, p)
			}
		case 4: // 复制（块共享）
			src := fmt.Sprintf("/f%d", rnd.Intn(12))
			dst := fmt.Sprintf("/c%d", rnd.Intn(12))
			if body, ok := model[src]; ok {
				must(f.Copy(src, dst, false), "copy "+src)
				model[dst] = body
			}
		case 5: // 建快照
			snapSeq++
			name := fmt.Sprintf("s%d", snapSeq)
			s, err := f.Snapshot(name)
			must(err, "snapshot "+name)
			cp := map[string]string{}
			for k, v := range model {
				cp[k] = v
			}
			snaps = append(snaps, snap{s.ID, s.Gen, cp})
		case 6: // 回滚到某个快照
			if len(snaps) > 0 {
				s := snaps[rnd.Intn(len(snaps))]
				must(f.Rollback(s.id), "rollback")
				model = map[string]string{}
				for k, v := range s.body {
					model[k] = v
				}
			}
		case 7: // GC（快照里引用的块不能被回收）
			_, err := f.GC()
			must(err, "gc")
		case 8: // 改名
			src := fmt.Sprintf("/f%d", rnd.Intn(12))
			if body, ok := model[src]; ok {
				_ = f.Rename(src, src+"x")
				delete(model, src)
				model[src+"x"] = body
			}
		case 9: // 逐字节核对
			for p, want := range model {
				got, err := f.ReadAll(p)
				if err != nil {
					t.Fatalf("第 %d 步读 %s: %v", step, p, err)
				}
				if string(got) != want {
					t.Fatalf("第 %d 步 %s 内容不一致", step, p)
				}
			}
		}
	}

	// 收尾：全量核对 + 体检 + 重新打开再核对（验证提交真的落盘）
	for p, want := range model {
		got, err := f.ReadAll(p)
		if err != nil || string(got) != want {
			t.Fatalf("收尾核对 %s: %v", p, err)
		}
	}
	if rep, err := f.Fsck(false); err != nil || !rep.OK() {
		t.Fatalf("体检失败: %v %v", err, rep.Errors)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	f2 := reopen(t, dev, "")
	defer f2.Close()
	for p, want := range model {
		got, err := f2.ReadAll(p)
		if err != nil || string(got) != want {
			t.Fatalf("重开后核对 %s: %v", p, err)
		}
	}
}
