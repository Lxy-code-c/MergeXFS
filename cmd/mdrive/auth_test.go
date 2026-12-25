package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Studio 的 Basic 认证：口令要对，错了要有退避，连错够多次连正确的也要罚站。
func TestAuthLockout(t *testing.T) {
	s := &uiServer{user: "u", pass: "correct-horse"}
	mk := func(user, pass string) *http.Request {
		r := httptest.NewRequest("GET", "/api/info", nil)
		r.SetBasicAuth(user, pass)
		return r
	}
	if !s.authOK(mk("u", "correct-horse")) {
		t.Fatal("正确口令应当通过")
	}
	if s.authOK(mk("u", "wrong")) || s.authOK(mk("x", "correct-horse")) {
		t.Fatal("错口令/错用户名不该通过")
	}
	// 连错到阈值
	for i := 0; i < authFailLimit; i++ {
		s.authOK(mk("u", "wrong-"+strings.Repeat("x", i)))
	}
	start := time.Now()
	if s.authOK(mk("u", "correct-horse")) {
		t.Fatal("连错到阈值后应当被罚站，即使口令正确也不放行")
	}
	if el := time.Since(start); el < authFailLock/2 {
		t.Fatalf("罚站时间太短: %v", el)
	}
	// 过期后应当自动放行，不需要重启服务
	ip := clientIP(mk("u", "x").RemoteAddr)
	s.authMu.Lock()
	if st := s.authFail[ip]; st != nil {
		st.last = time.Now().Add(-authFailWindow - time.Second)
	}
	s.authMu.Unlock()
	if !s.authOK(mk("u", "correct-horse")) {
		t.Fatal("罚站窗口过后应当恢复正常")
	}
}

// 锁令牌必须是不可预测的随机串，而不是时间+计数拼出来的。
func TestLockTokensUnpredictable(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		tk := newLockToken()
		if !strings.HasPrefix(tk, "opaquelocktoken:") {
			t.Fatalf("令牌前缀不对: %s", tk)
		}
		body := strings.TrimPrefix(tk, "opaquelocktoken:")
		if len(body) != 32 {
			t.Fatalf("令牌应当是 32 位十六进制（128 位随机），实际 %q", body)
		}
		for _, c := range body {
			if !strings.ContainsRune("0123456789abcdef", c) {
				t.Fatalf("令牌里有非十六进制字符: %q", body)
			}
		}
		if seen[tk] {
			t.Fatalf("令牌重复了: %s", tk)
		}
		seen[tk] = true
	}
}
