package btree

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"mergedrive/internal/disk"
)

type testStore struct {
	blocks map[uint64][]byte
	next   uint64
}

func newStore() *testStore {
	return &testStore{blocks: map[uint64][]byte{}, next: 1}
}

func (s *testStore) ReadNode(ptr uint64) ([]byte, error) {
	b, ok := s.blocks[ptr]
	if !ok {
		return nil, fmt.Errorf("块 %d 不存在", ptr)
	}
	return append([]byte(nil), b...), nil
}

func (s *testStore) AllocWrite(p []byte) (uint64, error) {
	buf := make([]byte, disk.PayloadSize)
	copy(buf, p)
	id := s.next
	s.next++
	s.blocks[id] = buf
	return id, nil
}

func TestRandomizedAgainstModel(t *testing.T) {
	for _, seed := range []int64{1, 7, 42, 1234} {
		rng := rand.New(rand.NewSource(seed))
		st := newStore()
		tr := New(st)
		model := map[Key][]byte{}

		mkKey := func() Key {
			return MakeKey(uint8(1+rng.Intn(3)), uint64(rng.Intn(400)), uint64(rng.Intn(6)))
		}
		mkVal := func() []byte {
			n := rng.Intn(3)
			switch n {
			case 0:
				return make([]byte, rng.Intn(8))
			case 1:
				b := make([]byte, 40+rng.Intn(160))
				rng.Read(b)
				return b
			default:
				b := make([]byte, 900+rng.Intn(1200))
				rng.Read(b)
				return b
			}
		}

		for op := 0; op < 4000; op++ {
			k := mkKey()
			switch r := rng.Intn(10); {
			case r < 6:
				v := mkVal()
				if err := tr.Put(k, v); err != nil {
					t.Fatalf("seed %d op %d put: %v", seed, op, err)
				}
				model[k] = v
				if bad := checkInvariants(tr); bad != "" {
					t.Fatalf("seed %d op %d put key=%v 后不变量破坏: %s", seed, op, k, bad)
				}
			case r < 9:
				got, err := tr.Delete(k)
				if err != nil {
					t.Fatalf("seed %d op %d delete: %v", seed, op, err)
				}
				_, want := model[k]
				if got != want {
					t.Fatalf("seed %d op %d delete 返回值错: got %v want %v key=%v", seed, op, got, want, k)
				}
				delete(model, k)
				if bad := checkInvariants(tr); bad != "" {
					t.Fatalf("seed %d op %d delete key=%v 后不变量破坏: %s", seed, op, k, bad)
				}
			default:
				v, ok, err := tr.Get(k)
				if err != nil {
					t.Fatalf("seed %d op %d get: %v", seed, op, err)
				}
				wv, wok := model[k]
				if ok != wok || (ok && !bytes.Equal(v, wv)) {
					t.Fatalf("seed %d op %d get 不一致 key=%v ok=%v want %v", seed, op, k, ok, wok)
				}
			}
			if op%400 == 399 {
				// 提交并“重新挂载”，必须与模型完全一致
				root, err := tr.Commit(st)
				if err != nil {
					t.Fatalf("commit: %v", err)
				}
				tr2, err := Open(st, root)
				if err != nil {
					t.Fatalf("reopen: %v", err)
				}
				tr = tr2
				verify(t, tr, model, seed, op)
			}
		}
	}
}

func verify(t *testing.T, tr *Tree, model map[Key][]byte, seed int64, op int) {
	t.Helper()
	var got []Key
	err := tr.ScanAll(func(k Key, v []byte) bool {
		got = append(got, k)
		wv, ok := model[k]
		if !ok {
			t.Fatalf("seed %d op %d 出现多余键 %v", seed, op, k)
		}
		if !bytes.Equal(v, wv) {
			t.Fatalf("seed %d op %d 键 %v 值不一致", seed, op, k)
		}
		return true
	})
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(got) != len(model) {
		t.Fatalf("seed %d op %d 键数量不一致: got %d want %d (深度 %d)", seed, op, len(got), len(model), tr.Depth())
	}
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i].Less(got[j]) }) {
		t.Fatal("扫描顺序不是升序")
	}
}

func TestScanRange(t *testing.T) {
	st := newStore()
	tr := New(st)
	for i := 0; i < 2000; i++ {
		tr.Put(MakeKey(1, uint64(i), 0), []byte(fmt.Sprintf("v%d", i)))
	}
	lo, hi := MakeKey(1, 500, 0), MakeKey(1, 700, 0)
	var got []uint64
	tr.Scan(lo, &hi, func(k Key, v []byte) bool {
		got = append(got, k.Ino())
		return true
	})
	if len(got) != 200 || got[0] != 500 || got[len(got)-1] != 699 {
		t.Fatalf("范围扫描错误: len=%d first=%v", len(got), got[:min(3, len(got))])
	}
}

func TestOverflowCascade(t *testing.T) {
	st := newStore()
	tr := New(st)
	// 无提交，连续插入大量键，触发多层分裂（全部走虚拟块号路径）
	for i := 0; i < 20000; i++ {
		if err := tr.Put(MakeKey(1, uint64(i), 0), bytes.Repeat([]byte("x"), 100)); err != nil {
			t.Fatal(err)
		}
	}
	if d := tr.Depth(); d < 3 {
		t.Fatalf("预期树高 >=3，实际 %d", d)
	}
	root, err := tr.Commit(st)
	if err != nil {
		t.Fatal(err)
	}
	tr2, err := Open(st, root)
	if err != nil {
		t.Fatal(err)
	}
	if d := tr2.Depth(); d < 3 {
		t.Fatalf("重开后树高异常 %d", d)
	}
	for i := 0; i < 20000; i += 997 {
		v, ok, err := tr2.Get(MakeKey(1, uint64(i), 0))
		if err != nil || !ok || len(v) != 100 {
			t.Fatalf("键 %d 读取失败 ok=%v err=%v len=%d", i, ok, err, len(v))
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// checkInvariants 走查整棵树，验证节点容量与键/值/子指针一致性。
func checkInvariants(tr *Tree) string {
	var bad string
	seen := map[uint64]bool{}
	_ = tr.WalkNodes(func(n RunNode) {
		if seen[n.Ptr] && bad == "" {
			bad = fmt.Sprintf("节点 %d 在树中出现两次（子指针重复）", n.Ptr)
		}
		seen[n.Ptr] = true
	})
	tr.WalkNodes(func(n RunNode) {})
	var walk func(*Node)
	walk = func(n *Node) {
		if bad != "" {
			return
		}
		if n.size() > disk.PayloadSize {
			ks := []string{}
			for i := range n.Keys {
				ks = append(ks, fmt.Sprintf("%v/%d", n.Keys[i], len(n.Vals[i])))
			}
			bad = fmt.Sprintf("节点 level=%d keys=%d size=%d 超限 %v", n.Level, len(n.Keys), n.size(), ks)
			return
		}
		if n.Level == 0 {
			if len(n.Vals) != len(n.Keys) {
				bad = fmt.Sprintf("叶子键/值数量不一致 keys=%d vals=%d", len(n.Keys), len(n.Vals))
			}
			return
		}
		if len(n.Child) != len(n.Keys) {
			bad = fmt.Sprintf("内部节点键/子数量不一致 keys=%d child=%d", len(n.Keys), len(n.Child))
			return
		}
		for i := 1; i < len(n.Keys); i++ {
			if !n.Keys[i-1].Less(n.Keys[i]) {
				bad = fmt.Sprintf("内部节点分隔键未严格递增: %v >= %v", n.Keys[i-1], n.Keys[i])
				return
			}
		}
		for i, c := range n.Child {
			ch, err := tr.load(c)
			if err != nil {
				bad = "加载子节点失败: " + err.Error()
				return
			}
			if len(ch.Keys) > 0 && !ch.Keys[0].Equal(n.Keys[i]) {
				bad = fmt.Sprintf("分隔键与子树首键不符: 父键 %v, 子首键 %v (i=%d)", n.Keys[i], ch.Keys[0], i)
				return
			}
			if i+1 < len(n.Keys) && len(ch.Keys) > 0 && !ch.Keys[len(ch.Keys)-1].Less(n.Keys[i+1]) {
				bad = fmt.Sprintf("子树末键越界: %v >= %v", ch.Keys[len(ch.Keys)-1], n.Keys[i+1])
				return
			}
			walk(ch)
		}
	}
	walk(tr.root)
	return bad
}
