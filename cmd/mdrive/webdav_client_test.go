package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newDavSrv(t *testing.T) (*davServer, func()) {
	t.Helper()
	v := newTestFS(t)
	s := &davServer{vfs: v, locks: map[string]davLock{}}
	return s, func() { v.Close() }
}

// MOVE/COPY 的 Destination 是 URI，非 ASCII 与空格一定被百分号编码过。
// 不解码就会在卷里建出 "%E6%90%AC..." 这种名字，客户端以为改名成功。
func TestDestinationPercentDecoded(t *testing.T) {
	s, done := newDavSrv(t)
	defer done()
	if err := s.vfs.WriteFile("/a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("MOVE", "/a.txt", nil)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Destination", "http://127.0.0.1:8080/%E6%90%AC%E8%B5%B0.bin")
	w := httptest.NewRecorder()
	s.copyMove(w, req, "/a.txt")
	if w.Code != http.StatusCreated && w.Code != http.StatusNoContent {
		t.Fatalf("MOVE 应成功，实际 %d", w.Code)
	}
	if _, err := s.vfs.Stat("/搬走.bin"); err != nil {
		t.Fatalf("目标应该是解码后的名字: %v", err)
	}
	if _, err := s.vfs.Stat("/%E6%90%AC%E8%B5%B0.bin"); err == nil {
		t.Fatal("卷里出现了百分号转义的字面名字")
	}
	// 带空格的也认
	req2 := httptest.NewRequest("COPY", "/搬走.bin", nil)
	req2.Header.Set("Destination", "/with%20space.bin")
	w2 := httptest.NewRecorder()
	s.copyMove(w2, req2, "/搬走.bin")
	if w2.Code != http.StatusCreated {
		t.Fatalf("COPY 到带空格的名字应成功，实际 %d", w2.Code)
	}
	if _, err := s.vfs.Stat("/with space.bin"); err != nil {
		t.Fatalf("空格应被解码成真空格: %v", err)
	}
}

// 坏编码要明确 400，不能猜一个名字出来。
func TestDestinationBadEscapeRejected(t *testing.T) {
	s, done := newDavSrv(t)
	defer done()
	if err := s.vfs.WriteFile("/a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("MOVE", "/a.txt", nil)
	req.Header.Set("Destination", "/bad%zz.bin")
	w := httptest.NewRecorder()
	s.copyMove(w, req, "/a.txt")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("坏百分号编码应回 400，实际 %d", w.Code)
	}
	if _, err := s.vfs.Stat("/a.txt"); err != nil {
		t.Fatal("被拒绝的 MOVE 不该动源文件")
	}
}

// PROPPATCH 里 DAV:getlastmodified 要真的落盘（Windows 复制文件后会 SET 它），
// 其余属性继续 403，让客户端知道"这个属性不支持"而不是整个挂载失败。
func TestProppatchAppliesLastModified(t *testing.T) {
	s, done := newDavSrv(t)
	defer done()
	if err := s.vfs.WriteFile("/f.txt", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	body := `<?xml version="1.0" encoding="utf-8"?>
<D:propertyupdate xmlns:D="DAV:" xmlns:Z="urn:schemas-microsoft-com:">
 <D:set><D:prop>
  <D:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</D:getlastmodified>
  <Z:Win32LastModifiedTime>Mon, 01 Jan 2024 00:00:00 GMT</Z:Win32LastModifiedTime>
 </D:prop></D:set></D:propertyupdate>`
	req := httptest.NewRequest("PROPPATCH", "/f.txt", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.proppatch(w, req, "/f.txt")
	if w.Code != http.StatusMultiStatus {
		t.Fatalf("PROPPATCH 应回 207，实际 %d", w.Code)
	}
	text := w.Body.String()
	if !strings.Contains(text, "200 OK") || !strings.Contains(text, "403 Forbidden") {
		t.Fatalf("应该同时有 200 与 403 两段 propstat: %s", text)
	}
	in, err := s.vfs.Stat("/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	if in.Mtime != want {
		t.Fatalf("修改时间没被应用: 期望 %d 实际 %d", want, in.Mtime)
	}
}

// 只读挂载上不该真的改时间，但仍要回 207（否则客户端会认为整次复制失败）。
func TestProppatchReadOnlyIgnored(t *testing.T) {
	s, done := newDavSrv(t)
	defer done()
	if err := s.vfs.WriteFile("/f.txt", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	before, err := s.vfs.Stat("/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	s.ro = true
	body := `<D:propertyupdate xmlns:D="DAV:"><D:set><D:prop>` +
		`<D:getlastmodified>Mon, 01 Jan 2024 00:00:00 GMT</D:getlastmodified>` +
		`</D:prop></D:set></D:propertyupdate>`
	req := httptest.NewRequest("PROPPATCH", "/f.txt", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.proppatch(w, req, "/f.txt")
	if w.Code != http.StatusMultiStatus {
		t.Fatalf("只读卷仍应回 207，实际 %d", w.Code)
	}
	after, err := s.vfs.Stat("/f.txt")
	if err != nil {
		t.Fatal(err)
	}
	if after.Mtime != before.Mtime {
		t.Fatal("只读挂载却改了修改时间")
	}
}

// Destination 指向另一台主机/端口时必须拒绝，不跟着跨主机 URI 走。
func TestDestinationCrossHostRejected(t *testing.T) {
	s, done := newDavSrv(t)
	defer done()
	if err := s.vfs.WriteFile("/a.txt", []byte("x")); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("MOVE", "/a.txt", nil)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("Destination", "http://evil.example.com:9999/b.txt")
	w := httptest.NewRecorder()
	s.copyMove(w, req, "/a.txt")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("跨主机 Destination 应 400，实际 %d", w.Code)
	}
	if _, err := s.vfs.Stat("/b.txt"); err == nil {
		t.Fatal("跨主机目标被写进了卷")
	}
}
