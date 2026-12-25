package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newLockReq(p string) (*httptest.ResponseRecorder, *http.Request, string) {
	req := httptest.NewRequest("LOCK", p, nil)
	return httptest.NewRecorder(), req, p
}

// LOCK 不能无限占用内存：超过上限要回 507，而不是继续往 map 里塞。
func TestLockTableBounded(t *testing.T) {
	s := &davServer{locks: map[string]davLock{}}
	future := time.Now().Add(time.Minute)
	for i := 0; i < maxLocks; i++ {
		s.locks["/fill-"+itoa(i)] = davLock{token: "t", expires: future}
	}
	w, r, fp := newLockReq("/overflow")
	s.lock(w, r, fp)
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("超过上限应回 507，实际 %d", w.Code)
	}
	if _, ok := s.locks["/overflow"]; ok {
		t.Fatal("被拒绝的 LOCK 不应写进锁表")
	}
	// 已经持有锁的路径再 LOCK 是"刷新"，即使满了也要放行
	w2, r2, fp2 := newLockReq("/fill-0")
	s.lock(w2, r2, fp2)
	if w2.Code != http.StatusOK {
		t.Fatalf("同一路径重新 LOCK 应当放行，实际 %d", w2.Code)
	}
}

// 过期锁要被清掉，否则挂了客户端的锁会一直占着名额。
func TestLockExpirySweep(t *testing.T) {
	s := &davServer{locks: map[string]davLock{
		"/old": {token: "t1", expires: time.Now().Add(-time.Minute)},
		"/new": {token: "t2", expires: time.Now().Add(time.Minute)},
	}}
	s.sweepLocks(time.Now())
	if _, ok := s.locks["/old"]; ok {
		t.Fatal("过期锁没被清掉")
	}
	if _, ok := s.locks["/new"]; !ok {
		t.Fatal("未过期锁被误删")
	}
	// 全是过期锁时，新 LOCK 不能因为"表满"被拒
	s = &davServer{locks: map[string]davLock{}}
	for i := 0; i < maxLocks; i++ {
		s.locks["/k"+itoa(i)] = davLock{token: "x", expires: time.Now().Add(-time.Second)}
	}
	w, r, fp := newLockReq("/fresh")
	s.lock(w, r, fp)
	if w.Code != http.StatusOK {
		t.Fatalf("过期锁应先被清理腾出位置，实际 %d", w.Code)
	}
}

// UNLOCK 之后名额要还回来。
func TestUnlockFreesSlot(t *testing.T) {
	s := &davServer{locks: map[string]davLock{}}
	w, r, fp := newLockReq("/a")
	s.lock(w, r, fp)
	tok := w.Header().Get("Lock-Token") // 解锁必须带令牌，不带要 409
	w2, r2 := httptest.NewRecorder(), httptest.NewRequest("UNLOCK", "/a", nil)
	r2.Header.Set("Lock-Token", tok)
	s.unlock(w2, r2, "/a")
	if len(s.locks) != 0 {
		t.Fatalf("UNLOCK 后锁表应为空，实际 %d", len(s.locks))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// 锁必须真的拦住写：这是"两个客户端同时改一个文档"唯一的保护。
// 旧实现只记锁、不检查，PUT 一路直通，令牌等于摆设。
func TestLockBlocksWritesWithoutToken(t *testing.T) {
	s := &davServer{locks: map[string]davLock{
		"/doc.txt": {token: "opaquelocktoken:abc", expires: time.Now().Add(time.Hour)},
		"/dir":     {token: "opaquelocktoken:def", expires: time.Now().Add(time.Hour)},
	}}
	cases := []struct {
		name  string
		path  string
		token string
		want  int
	}{
		{"无令牌写被锁文件", "/doc.txt", "", http.StatusLocked},
		{"错令牌写被锁文件", "/doc.txt", "opaquelocktoken:zzz", http.StatusLocked},
		{"对令牌写被锁文件", "/doc.txt", "opaquelocktoken:abc", http.StatusOK},
		{"锁目录盖住子文件", "/dir/a/b.txt", "", http.StatusLocked},
		{"锁目录时正确令牌放行", "/dir/a/b.txt", "opaquelocktoken:def", http.StatusOK},
		{"无关路径不受影响", "/other.txt", "", http.StatusOK},
	}
	for _, c := range cases {
		req := httptest.NewRequest("PUT", c.path, nil)
		if c.token != "" {
			req.Header.Set("If", "(<"+c.token+">)")
		}
		w := httptest.NewRecorder()
		if !s.guardLocked(w, req, c.path) {
			if w.Code != c.want {
				t.Fatalf("%s：回 %d，期望 %d", c.name, w.Code, c.want)
			}
			continue
		}
		if c.want != http.StatusOK {
			t.Fatalf("%s：应当被拦下（期望 %d），却放行了", c.name, c.want)
		}
	}
}

// 令牌不对不许解锁，否则谁都能替别人解锁。
func TestUnlockRequiresMatchingToken(t *testing.T) {
	s := &davServer{locks: map[string]davLock{
		"/f": {token: "opaquelocktoken:keep", expires: time.Now().Add(time.Hour)},
	}}
	req := httptest.NewRequest("UNLOCK", "/f", nil)
	req.Header.Set("Lock-Token", "<opaquelocktoken:bogus>")
	w := httptest.NewRecorder()
	s.unlock(w, req, "/f")
	if w.Code != http.StatusConflict {
		t.Fatalf("错令牌解锁应回 409，实际 %d", w.Code)
	}
	if _, ok := s.locks["/f"]; !ok {
		t.Fatal("错令牌不该把锁删掉")
	}
	req2 := httptest.NewRequest("UNLOCK", "/f", nil)
	req2.Header.Set("Lock-Token", "<opaquelocktoken:keep>")
	w2 := httptest.NewRecorder()
	s.unlock(w2, req2, "/f")
	if w2.Code != http.StatusNoContent {
		t.Fatalf("对令牌解锁应回 204，实际 %d", w2.Code)
	}
	if _, ok := s.locks["/f"]; ok {
		t.Fatal("解锁后锁应消失")
	}
}
