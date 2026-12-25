package main

// MergeXFS Studio（mxfs ui）的后端接口测试。
//
// 这里刻意不用"造一个假 FS"，而是真建一个镜像文件、真起一个 httptest 服务、
// 真发 HTTP 请求：界面上点一下会发生什么，这里就是什么（包括状态码与错误文案）。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"mergexfs/internal/disk"
	ifs "mergexfs/internal/fs"
)

// uiTestServer 建一个临时镜像 + 图形界面服务。hosts 在服务起来后才能确定，
// 所以这里按 httptest 的真实 Host 填进白名单。
func uiTestServer(t *testing.T, fopt ifs.FormatOptions, pass string, ro bool) (*uiServer, *httptest.Server) {
	t.Helper()
	if fopt.SizeBlocks == 0 {
		fopt.SizeBlocks = 4096
	}
	path := filepath.Join(t.TempDir(), "ui.mxfs")
	if err := disk.CreateFile(path, fopt.SizeBlocks); err != nil {
		t.Fatalf("建镜像: %v", err)
	}
	dev, err := disk.OpenFile(path, nil, fopt.SizeBlocks)
	if err != nil {
		t.Fatalf("打开镜像: %v", err)
	}
	f, err := ifs.Format(dev, fopt)
	if err != nil {
		t.Fatalf("格式化: %v", err)
	}
	_ = f.Close()
	_ = dev.Close()

	dev2, err := disk.OpenFile(path, nil, 0)
	if err != nil {
		t.Fatalf("再打开: %v", err)
	}
	vfs, err := ifs.Open(dev2, ifs.OpenOptions{Passphrase: pass, ReadOnly: ro})
	if err != nil {
		dev2.Close()
		t.Fatalf("挂载: %v", err)
	}
	s := &uiServer{vfs: vfs, dev: dev2, path: path, ro: ro, addr: "127.0.0.1:0"}
	srv := httptest.NewServer(s.routes())
	u, _ := url.Parse(srv.URL)
	s.hosts = map[string]bool{strings.ToLower(u.Host): true}
	s.port = u.Port()
	t.Cleanup(func() {
		srv.Close()
		_ = vfs.Close()
		_ = dev2.Close()
	})
	return s, srv
}

func jsonReq(t *testing.T, srv *httptest.Server, method, p string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, srv.URL+p, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func rawUpload(t *testing.T, srv *httptest.Server, dir, name, content string) (int, map[string]any) {
	t.Helper()
	p := "/api/upload?dir=" + url.QueryEscape(dir) + "&name=" + url.QueryEscape(name)
	req, err := http.NewRequest("POST", srv.URL+p, strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestUIUploadDownloadChineseName(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{Compress: true, Dedup: true}, "", false)

	code, out := rawUpload(t, srv, "/", "带 空格 的中文.txt", "studio 内容")
	if code != 200 || out["ok"] != true {
		t.Fatalf("上传: %d %v", code, out)
	}

	resp, err := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape("/带 空格 的中文.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "studio 内容" {
		t.Fatalf("下载内容不对: %q", body)
	}
	// 中文文件名必须走 RFC 5987 编码，否则浏览器拿到的是乱码
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "filename*=UTF-8''") {
		t.Fatalf("Content-Disposition 没带 UTF-8 文件名: %q", cd)
	}

	// 覆盖上传：从大变小，尾巴不能残留
	rawUpload(t, srv, "/", "带 空格 的中文.txt", "短")
	resp2, err := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape("/带 空格 的中文.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	body2, _ := io.ReadAll(resp2.Body)
	if string(body2) != "短" {
		t.Fatalf("覆盖后内容不对（旧内容残留？）: %q", body2)
	}
}

func TestUIMkdirAllNested(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)

	// "上传文件夹"会一次要求建出多层目录，所以 mkdir 必须是 MkdirAll
	code, out := jsonReq(t, srv, "POST", "/api/mkdir", map[string]string{"path": "/a/b/c"})
	if code != 200 {
		t.Fatalf("多层建目录失败: %d %v", code, out)
	}
	if code, _ := rawUpload(t, srv, "/a/b/c", "f.txt", "x"); code != 200 {
		t.Fatalf("往深层目录上传失败: %d", code)
	}
	code, out = jsonReq(t, srv, "GET", "/api/ls?path="+url.QueryEscape("/a/b/c"), nil)
	if code != 200 {
		t.Fatalf("列目录: %d %v", code, out)
	}
	entries, _ := out["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("应有 1 个文件，实际 %d", len(entries))
	}
}

func TestUIRenameRefusesOverwrite(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)
	rawUpload(t, srv, "/", "a.txt", "AAA")
	rawUpload(t, srv, "/", "b.txt", "BBB")

	// 界面上把 a 改名成 b：必须报冲突，而不是把 b 悄悄覆盖掉
	code, out := jsonReq(t, srv, "POST", "/api/rename", map[string]string{"from": "/a.txt", "to": "/b.txt"})
	if code != http.StatusConflict {
		t.Fatalf("改名到已存在的名字应 409，实际 %d %v", code, out)
	}
	resp, err := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape("/b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "BBB" {
		t.Fatalf("b.txt 被覆盖了: %q", body)
	}

	// 正常改名仍然要能用
	if code, out := jsonReq(t, srv, "POST", "/api/rename", map[string]string{"from": "/a.txt", "to": "/c.txt"}); code != 200 {
		t.Fatalf("正常改名失败: %d %v", code, out)
	}
}

func TestUIDeleteRecursive(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)
	jsonReq(t, srv, "POST", "/api/mkdir", map[string]string{"path": "/d"})
	rawUpload(t, srv, "/d", "x.txt", "x")

	// 非空目录不递归删，要明确报 409，而不是删一半
	code, _ := jsonReq(t, srv, "POST", "/api/delete", map[string]any{"path": "/d"})
	if code != http.StatusConflict {
		t.Fatalf("删非空目录应 409，实际 %d", code)
	}
	code, out := jsonReq(t, srv, "POST", "/api/delete", map[string]any{"path": "/d", "recursive": true})
	if code != 200 {
		t.Fatalf("递归删除失败: %d %v", code, out)
	}
	if code, _ := jsonReq(t, srv, "GET", "/api/ls?path="+url.QueryEscape("/d"), nil); code != http.StatusNotFound {
		t.Fatalf("目录应已不存在，ls 返回 %d", code)
	}

	// 根目录永远不能删
	code, out = jsonReq(t, srv, "POST", "/api/delete", map[string]any{"path": "/", "recursive": true})
	if code != 400 {
		t.Fatalf("删根应 400，实际 %d %v", code, out)
	}
}

func TestUISnapshotFlow(t *testing.T) {
	s, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)
	rawUpload(t, srv, "/", "v1.txt", "第一版")

	code, out := jsonReq(t, srv, "POST", "/api/snap", map[string]string{"action": "create", "name": "起点"})
	if code != 200 {
		t.Fatalf("建快照: %d %v", code, out)
	}
	// 改动文件
	rawUpload(t, srv, "/", "v1.txt", "第二版改过了")

	code, out = jsonReq(t, srv, "POST", "/api/snap", map[string]any{"action": "rollback", "id": 1})
	if code != 200 {
		t.Fatalf("回滚: %d %v", code, out)
	}
	resp, err := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape("/v1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "第一版" {
		t.Fatalf("回滚后内容不对: %q", body)
	}
	// 回滚不还原快照账本：快照本身还在
	if n := len(mustSnaps(t, s)); n != 1 {
		t.Fatalf("回滚后快照应仍是 1 个，实际 %d", n)
	}

	code, out = jsonReq(t, srv, "POST", "/api/snap", map[string]any{"action": "delete", "id": 1})
	if code != 200 {
		t.Fatalf("删快照: %d %v", code, out)
	}
	if n := len(mustSnaps(t, s)); n != 0 {
		t.Fatalf("删完应 0 个快照，实际 %d", n)
	}
	// 不存在的快照要报 404 而不是 500
	if code, _ := jsonReq(t, srv, "POST", "/api/snap", map[string]any{"action": "rollback", "id": 99}); code != 404 {
		t.Fatalf("回滚不存在的快照应 404，实际 %d", code)
	}
}

func mustSnaps(t *testing.T, s *uiServer) []any {
	t.Helper()
	snaps, err := s.vfs.Snapshots()
	if err != nil {
		t.Fatalf("列快照: %v", err)
	}
	out := make([]any, len(snaps))
	for i := range snaps {
		out[i] = snaps[i]
	}
	return out
}

func TestUIFsckAndGC(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)
	rawUpload(t, srv, "/", "a.txt", "aaa")

	code, out := jsonReq(t, srv, "GET", "/api/fsck", nil)
	if code != 200 {
		t.Fatalf("体检: %d %v", code, out)
	}
	rep, _ := out["report"].(map[string]any)
	if rep == nil {
		t.Fatalf("体检没返回 report: %v", out)
	}
	if errs, ok := rep["Errors"].([]any); ok && len(errs) != 0 {
		t.Fatalf("空卷应体检健康，却报 %v", errs)
	}

	// 删了文件再 GC，空间要真的回来
	jsonReq(t, srv, "POST", "/api/delete", map[string]any{"path": "/a.txt"})
	_, before := jsonReq(t, srv, "GET", "/api/info", nil)
	code, out = jsonReq(t, srv, "POST", "/api/gc", map[string]any{})
	if code != 200 {
		t.Fatalf("GC: %d %v", code, out)
	}
	_, after := jsonReq(t, srv, "GET", "/api/info", nil)
	b, _ := before["info"].(map[string]any)
	a, _ := after["info"].(map[string]any)
	if b["usedBlocks"].(float64) <= a["usedBlocks"].(float64) {
		t.Fatalf("GC 没释放空间：%v → %v", b["usedBlocks"], a["usedBlocks"])
	}
}

func TestUIGrowExtendsImage(t *testing.T) {
	s, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)
	cur := s.vfs.Super().TotalBlocks
	want := cur + 1024

	code, out := jsonReq(t, srv, "POST", "/api/grow", map[string]string{"size": strconv.FormatInt(int64(want*disk.BlockSize), 10)})
	if code != 200 {
		t.Fatalf("扩容: %d %v", code, out)
	}
	if got := s.vfs.Super().TotalBlocks; got != want {
		t.Fatalf("超级块容量没变: %d != %d", got, want)
	}
	// 镜像文件也必须真的变长了，否则下次打开会发现"设备比超级块小"
	if got := s.dev.NumBlocks(); got != want {
		t.Fatalf("镜像文件没变长: %d != %d", got, want)
	}
	// 变小要拒绝
	if code, _ := jsonReq(t, srv, "POST", "/api/grow", map[string]string{"size": "1M"}); code != 400 {
		t.Fatalf("缩小应 400，实际 %d", code)
	}
}

func TestUIReadOnlyRejectsWrites(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", true)

	code, out := jsonReq(t, srv, "GET", "/api/info", nil)
	if code != 200 {
		t.Fatalf("只读卷也要能看: %d %v", code, out)
	}
	info, _ := out["info"].(map[string]any)
	if info["readOnly"] != true {
		t.Fatalf("info.readOnly 应为 true: %v", info)
	}
	if info["roReason"] == "" {
		t.Fatalf("只读要给出原因: %v", info)
	}
	if code, _ := jsonReq(t, srv, "POST", "/api/mkdir", map[string]string{"path": "/x"}); code != 403 {
		t.Fatalf("只读卷建目录应 403，实际 %d", code)
	}
	if code, _ := rawUpload(t, srv, "/", "x.txt", "x"); code != 403 {
		t.Fatalf("只读卷上传应 403，实际 %d", code)
	}
	if code, _ := jsonReq(t, srv, "POST", "/api/gc", map[string]any{}); code != 403 {
		t.Fatalf("只读卷 GC 应 403，实际 %d", code)
	}
}

func TestUIGuardsAgainstCrossSiteAndRebinding(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)

	post := func(mut func(*http.Request)) int {
		req, _ := http.NewRequest("POST", srv.URL+"/api/mkdir", strings.NewReader(`{"path":"/guard"}`))
		req.Header.Set("Content-Type", "application/json")
		mut(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	if c := post(func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }); c != 403 {
		t.Fatalf("跨站 Origin 应 403，实际 %d", c)
	}
	if c := post(func(r *http.Request) { r.Host = "evil.example" }); c != 403 {
		t.Fatalf("DNS rebinding Host 应 403，实际 %d", c)
	}
	if c := post(func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }); c != 415 {
		t.Fatalf("错 Content-Type 应 415，实际 %d", c)
	}
	// GET 打写接口要被挡
	resp, _ := http.Get(srv.URL + "/api/upload?dir=/&name=x")
	resp.Body.Close()
	if resp.StatusCode != 405 {
		t.Fatalf("GET 写接口应 405，实际 %d", resp.StatusCode)
	}
	// 同源正常请求要能过
	if c := post(func(r *http.Request) { r.Header.Set("Origin", srv.URL) }); c != 200 {
		t.Fatalf("同源请求应 200，实际 %d", c)
	}
}

func TestUIPathTraversal(t *testing.T) {
	_, srv := uiTestServer(t, ifs.FormatOptions{}, "", false)

	// 卷外的东西一个字节都不能露出来：穿越路径会被夹回卷内的 /etc/passwd，那当然不存在
	for _, p := range []string{"/../../etc/passwd", "/..%2F..%2Fetc/passwd", "/a/../../../../etc/hostname"} {
		resp, _ := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape(p))
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("穿越路径 %q 应 404，实际 %d", p, resp.StatusCode)
		}
	}
	// 上传时带斜杠的文件名要直接拒（否则能在卷里乱建目录）
	if code, _ := rawUpload(t, srv, "/", "../../escape.txt", "x"); code != 400 {
		t.Fatalf("非法文件名应 400，实际 %d", code)
	}
	if code, _ := rawUpload(t, srv, "/", "a/b.txt", "x"); code != 400 {
		t.Fatalf("带斜杠文件名应 400，实际 %d", code)
	}
}

func TestUIRekeyThroughUI(t *testing.T) {
	s, srv := uiTestServer(t, ifs.FormatOptions{Passphrase: "oldsecret1"}, "oldsecret1", false)
	rawUpload(t, srv, "/", "keep.txt", "数据不能动")

	code, out := jsonReq(t, srv, "POST", "/api/rekey", map[string]string{"new": "newsecret2"})
	if code != 200 {
		t.Fatalf("换口令: %d %v", code, out)
	}
	// 换口令后数据仍在（同一进程内）
	resp, err := http.Get(srv.URL + "/api/download?path=" + url.QueryEscape("/keep.txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "数据不能动" {
		t.Fatalf("换口令后数据坏了: %q", body)
	}

	// 关掉再用新口令打开，能开；用旧口令打不开
	path := s.path
	_ = s.vfs.Close()
	_ = s.dev.Close()

	dev, err := disk.OpenFile(path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	f, err := ifs.Open(dev, ifs.OpenOptions{Passphrase: "newsecret2"})
	if err != nil {
		t.Fatalf("新口令打不开: %v", err)
	}
	if in, err := f.Stat("/keep.txt"); err != nil || in.Size != uint64(len("数据不能动")) {
		t.Fatalf("新口令下文件不对: %v %v", in, err)
	}
	_ = f.Close()

	dev2, _ := disk.OpenFile(path, nil, 0)
	defer dev2.Close()
	if _, err := ifs.Open(dev2, ifs.OpenOptions{Passphrase: "oldsecret1"}); err == nil {
		t.Fatal("旧口令居然还能打开")
	}
}
