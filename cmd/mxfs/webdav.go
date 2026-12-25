package main

import (
	crand "crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	mxfs "mergexfs/internal/fs"
)

// webdav 把卷挂成一个 HTTP 目录：Windows 资源管理器、macOS Finder、rclone、
// 手机文件管理器都能直接连——不需要 root、不需要 /dev/fuse、不需要装内核驱动。
//
// 老实说清楚边界：这是个"够用的 WebDAV"，实现 Level 1（读写、目录、复制、移动）
// 加最简 LOCK（Finder 写入前会先 LOCK，不给会直接报错），但不做锁的强一致仲裁：
// 后到的 LOCK 会覆盖前一个，令牌只用于让客户端走完流程。
const davNS = `xmlns:D="DAV:"`

func cmdWebDAV(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法: mxfs webdav <镜像> [--addr 127.0.0.1:8080] [--user 用户 --http-pass 口令] [--ro] [--allow-anonymous]")
	}
	img := args[0]
	pass := os.Getenv("MXFS_PASS")
	addr := "127.0.0.1:8080"
	var user, httpPass string
	ro := false
	allowAnon := false
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--addr" && i+1 < len(args):
			addr = args[i+1]
			i++
		case strings.HasPrefix(a, "--addr="):
			addr = strings.TrimPrefix(a, "--addr=")
		case a == "--user" && i+1 < len(args):
			user = args[i+1]
			i++
		case a == "--http-pass" && i+1 < len(args):
			httpPass = args[i+1]
			i++
		case a == "--pass" && i+1 < len(args):
			pass = args[i+1]
			i++
		case a == "--ro":
			ro = true
		case a == "--allow-anonymous":
			allowAnon = true
		default:
			return fmt.Errorf("webdav: 不认识的参数 %s（支持 --addr --user --http-pass --pass --ro --allow-anonymous）", a)
		}
	}
	if (user == "") != (httpPass == "") {
		return fmt.Errorf("webdav: --user 与 --http-pass 要一起给，否则等于没有认证")
	}
	// 没口令又监听在对外地址上，等于把整盘镜像（含删除/写入）交给整个网段。
	// 以前只在启动日志里软提示一句，用户一个 --addr 0.0.0.0 就中招了，这里改成硬拦。
	if user == "" && !listenLocalOnly(addr) && !allowAnon {
		return fmt.Errorf("webdav: %s 不是回环地址，但没给 --user/--http-pass，任何人都能读写和删除。\n"+
			"        要么加认证：--user 用户名 --http-pass 口令；\n"+
			"        要么只给本机用：--addr 127.0.0.1:8080；\n"+
			"        确实要在内网做匿名共享，再显式加 --allow-anonymous", addr)
	}
	dev, err := openImage(img)
	if err != nil {
		return fmt.Errorf("打开镜像 %s: %w", img, err)
	}
	v, err := mxfs.Open(dev, mxfs.OpenOptions{Passphrase: pass, ReadOnly: ro})
	if err != nil {
		dev.Close()
		return err
	}
	defer v.Close()

	srv := &davServer{vfs: v, ro: ro, user: user, pass: httpPass, locks: map[string]davLock{}}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 15 * time.Second}
	fmt.Printf("MergeXFS WebDAV 已就绪: http://%s/\n", ln.Addr())
	if user != "" {
		fmt.Printf("认证: 基本认证（用户 %s）\n", user)
	} else {
		fmt.Println("认证: 无（只建议监听 127.0.0.1；要给别人用请加 --user/--http-pass）")
	}
	if ro {
		fmt.Println("模式: 只读")
	}
	fmt.Println("挂载示例: Windows「映射网络驱动器」、macOS Finder「连接服务器」、rclone/ RaiDrive 选 WebDAV")
	fmt.Println("按 Ctrl-C 停止。")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		hs.Close()
	}()
	if err := hs.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// listenLocalOnly 判断监听地址是不是只对本机开放。
// 空 host（":8080"）表示绑全部网卡，按"对外"处理——宁可多要一次 --allow-anonymous。
func listenLocalOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type davServer struct {
	vfs  *mxfs.FS
	ro   bool
	user string
	pass string

	mu    sync.Mutex
	locks map[string]davLock // 路径 -> 锁（最简：后到覆盖）
}

// davLock 带过期时间：客户端 LOCK 之后不 UNLOCK 就断线是常态，
// 只增不删的 map 会被慢慢撑大（每个不同路径一条，等于可以无限灌内存）。
type davLock struct {
	token   string
	expires time.Time
}

const (
	// lockTTL 与响应里声明的 <D:timeout>Second-3600</D:timeout> 保持一致
	lockTTL = time.Hour
	// maxLocks 兜住"一秒一个 LOCK"的最坏情况，超了直接拒绝而不是无限增长
	maxLocks = 4096
)

// sweepLocks 清掉过期锁；调用方必须已持 s.mu。
func (s *davServer) sweepLocks(now time.Time) {
	for k, v := range s.locks {
		if !v.expires.After(now) {
			delete(s.locks, k)
		}
	}
}

// lockTokenOf 取请求里声明的锁令牌：RFC 4918 里客户端有两种写法——
// If: (<opaquelocktoken:...>) 或 Lock-Token: <opaquelocktoken:...>。
func lockTokenOf(r *http.Request) string {
	for _, h := range []string{"Lock-Token", "If"} {
		v := r.Header.Get(h)
		if v == "" {
			continue
		}
		if i := strings.Index(v, "opaquelocktoken:"); i >= 0 {
			t := v[i:]
			if j := strings.IndexAny(t, ">) \t"); j >= 0 {
				t = t[:j]
			}
			return t
		}
	}
	return ""
}

// heldLock 返回路径 p 上（含祖先目录）仍然有效的锁，没有则 nil。
// 祖先目录的锁按 depth=infinity 处理——Finder 锁一个文件夹就是整个子树。
func (s *davServer) heldLock(p string, now time.Time) *davLock {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocks(now)
	for cur := p; ; {
		if lk, ok := s.locks[cur]; ok {
			c := lk
			return &c
		}
		if cur == "/" {
			return nil
		}
		cur = path.Dir(cur)
	}
}

// guardLocked 是写操作的第一道门：资源被别人的锁占着就回 423。
// 没有这道门，两个客户端同时打开同一个 Office 文档会互相覆盖，
// 而且 LOCK 拿到的令牌毫无意义（客户端会以为"锁生效了"）。
func (s *davServer) guardLocked(w http.ResponseWriter, r *http.Request, p string) bool {
	lk := s.heldLock(p, time.Now())
	if lk == nil {
		return true
	}
	if lockTokenOf(r) == lk.token {
		return true
	}
	w.Header().Set("Lock-Token", "<"+lk.token+">")
	http.Error(w, "资源已被锁定（缺少正确的锁令牌）", http.StatusLocked)
	return false
}

// ---- 路径与认证 ----

func cleanPath(p string) (string, bool) {
	if p == "" {
		return "/", true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", false
		}
	}
	c := path.Clean("/" + p)
	return c, true
}

// subtleEq 恒定时间比较，避免按字节提前返回泄露口令前缀。
func subtleEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *davServer) auth(w http.ResponseWriter, r *http.Request) bool {
	if s.user == "" {
		return true
	}
	u, p, ok := r.BasicAuth()
	if ok && subtleEq(u, s.user) && subtleEq(p, s.pass) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="MergeXFS"`)
	http.Error(w, "需要认证", http.StatusUnauthorized)
	return false
}

func (s *davServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.auth(w, r) {
		return
	}
	p, ok := cleanPath(r.URL.Path)
	if !ok {
		http.Error(w, "路径非法", http.StatusBadRequest)
		return
	}
	w.Header().Set("DAV", "1, 2")
	w.Header().Set("MS-Author-Via", "DAV")
	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PUT, DELETE, PROPFIND, PROPPATCH, MKCOL, COPY, MOVE, LOCK, UNLOCK")
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		s.propfind(w, r, p)
	case http.MethodGet, http.MethodHead:
		s.get(w, r, p)
	case http.MethodPut:
		s.put(w, r, p)
	case http.MethodDelete:
		s.del(w, r, p)
	case "MKCOL":
		s.mkcol(w, r, p)
	case "COPY", "MOVE":
		s.copyMove(w, r, p)
	case "LOCK":
		s.lock(w, r, p)
	case "UNLOCK":
		s.unlock(w, r, p)
	case "PROPPATCH":
		s.proppatch(w, r, p)
	default:
		http.Error(w, "不支持的方法 "+r.Method, http.StatusMethodNotAllowed)
	}
}

func statusOf(err error) int {
	if err == nil {
		return http.StatusOK
	}
	// 必须用 errors.Is：fs 抛出的错误经常是"包了一层说明"的
	// （例如折叠卷撞名是 ErrExists + 已有名字提示），直接 == 会掉进 500。
	switch {
	case strings.Contains(err.Error(), "符号链接跳转次数过多"):
		return 508 // Loop Detected：镜像里的链接成环，别报成 500
	case errors.Is(err, mxfs.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, mxfs.ErrExists):
		return http.StatusMethodNotAllowed // WebDAV 规范：目标已存在时 MKCOL 返回 405
	case errors.Is(err, mxfs.ErrNotDir), errors.Is(err, mxfs.ErrIsDir), errors.Is(err, mxfs.ErrNotEmpty):
		return http.StatusConflict
	case errors.Is(err, mxfs.ErrNoSpace):
		return http.StatusInsufficientStorage
	case errors.Is(err, mxfs.ErrReadOnly):
		return http.StatusForbidden
	case errors.Is(err, mxfs.ErrInvalid), errors.Is(err, mxfs.ErrIsSymlink):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func (s *davServer) fail(w http.ResponseWriter, err error, what string) {
	code := statusOf(err)
	if code == http.StatusInternalServerError {
		http.Error(w, what+"失败: "+err.Error(), code)
		return
	}
	http.Error(w, what+"失败: "+err.Error(), code)
}

// ---- PROPFIND ----
//
// 这里手写 XML 而不是用 encoding/xml 序列化结构体：DAV 客户端（尤其 Explorer）
// 对命名空间声明、ETag 里引号的实体转义很挑，手写能保证输出就是 `xmlns:D="DAV:"`
// 和 `"1a2b-3c"` 这种原样字节。

func xmlEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&apos;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func etagOf(in *mxfs.Inode) string {
	return fmt.Sprintf(`"%x-%x-%x"`, in.Ino, in.Size, in.Mtime)
}

func (s *davServer) responseXML(p string, in *mxfs.Inode, href string) string {
	var b strings.Builder
	b.WriteString("<D:response><D:href>")
	b.WriteString(xmlEscape(href))
	b.WriteString("</D:href><D:propstat><D:prop>")
	name := path.Base(p)
	if p == "/" {
		name = "/"
	}
	b.WriteString("<D:displayname>" + xmlEscape(name) + "</D:displayname>")
	b.WriteString("<D:getlastmodified>" + time.Unix(0, in.Mtime).UTC().Format(http.TimeFormat) + "</D:getlastmodified>")
	b.WriteString("<D:getetag>" + etagOf(in) + "</D:getetag>")
	if in.Type() == mxfs.TypeDir {
		b.WriteString("<D:resourcetype><D:collection/></D:resourcetype>")
		b.WriteString("<D:getcontenttype>httpd/unix-directory</D:getcontenttype>")
	} else {
		b.WriteString("<D:resourcetype/>")
		b.WriteString(fmt.Sprintf("<D:getcontentlength>%d</D:getcontentlength>", in.Size))
		if in.Type() == mxfs.TypeSymlink {
			b.WriteString("<D:getcontenttype>application/octet-stream</D:getcontenttype>")
		} else {
			b.WriteString("<D:getcontenttype>" + contentTypeOf(p) + "</D:getcontenttype>")
		}
	}
	b.WriteString("<D:supportedlock><D:lockentry><D:lockscope><D:exclusive/></D:lockscope>")
	b.WriteString("<D:locktype><D:write/></D:locktype></D:lockentry></D:supportedlock>")
	b.WriteString("</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>")
	return b.String()
}

func (s *davServer) propfind(w http.ResponseWriter, r *http.Request, p string) {
	depth := r.Header.Get("Depth")
	if depth == "" {
		depth = "1"
	}
	in, err := s.vfs.Stat(p)
	if err != nil {
		s.fail(w, err, "读取 "+p)
		return
	}
	base := strings.TrimSuffix(r.URL.EscapedPath(), "/")
	if base == "" {
		base = "/"
	}
	href := base
	if in.Type() == mxfs.TypeDir && !strings.HasSuffix(href, "/") {
		href += "/" // 目录 href 必须带尾斜杠，Explorer/Finder 靠这个判断类型
	}
	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString(`<D:multistatus xmlns:D="DAV:">`)
	b.WriteString(s.responseXML(p, in, href))
	if in.Type() == mxfs.TypeDir && depth != "0" {
		// Depth: infinity 也支持（有些客户端一次要整棵树），但封顶 20000 条：
		// 否则一个几十万文件的卷被 PROPFIND 一次就够服务器缓半天。
		limit := 20000
		var walk func(dir, hrefBase string, level int)
		walk = func(dir, hrefBase string, level int) {
			if limit <= 0 || level > 32 {
				return
			}
			ents, err := s.vfs.List(dir)
			if err != nil {
				return
			}
			for _, e := range ents {
				if limit <= 0 {
					return
				}
				cp := path.Join(dir, e.Name)
				cin, err := s.vfs.Stat(cp)
				if err != nil {
					continue // 列目录期间被删掉的项跳过，别让整次 PROPFIND 失败
				}
				ch := hrefBase + "/" + urlEscape(e.Name)
				if cin.Type() == mxfs.TypeDir {
					ch += "/"
				}
				b.WriteString(s.responseXML(cp, cin, ch))
				limit--
				if cin.Type() == mxfs.TypeDir && depth == "infinity" {
					walk(cp, strings.TrimSuffix(ch, "/"), level+1)
				}
			}
		}
		walk(p, strings.TrimSuffix(href, "/"), 0)
	}
	b.WriteString("</D:multistatus>")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, b.String())
}

func contentTypeOf(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".txt", ".md", ".log", ".csv", ".go", ".c", ".h", ".py", ".js", ".json", ".xml", ".html", ".css":
		return "text/plain; charset=utf-8"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".pdf":
		return "application/pdf"
	case ".mp4":
		return "video/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".zip":
		return "application/zip"
	}
	return "application/octet-stream"
}

func urlEscape(name string) string {
	var b strings.Builder
	for _, c := range []byte(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			b.WriteString(fmt.Sprintf("%%%02X", c))
		}
	}
	return b.String()
}

// ---- GET / PUT ----

// followSymlink 解开符号链接（最多 8 跳，防环）。目标不存在时报 404 而不是 500。
func (s *davServer) followSymlink(p string) (string, *mxfs.Inode, error) {
	cur := p
	for i := 0; i < 8; i++ {
		in, err := s.vfs.Stat(cur)
		if err != nil {
			return cur, nil, err
		}
		if in.Type() != mxfs.TypeSymlink {
			return cur, in, nil
		}
		t, err := s.vfs.Readlink(cur)
		if err != nil {
			return cur, nil, err
		}
		if !strings.HasPrefix(t, "/") {
			t = path.Join(path.Dir(cur), t)
		}
		cur = t
	}
	return cur, nil, fmt.Errorf("符号链接跳转次数过多: %s", p)
}

func (s *davServer) get(w http.ResponseWriter, r *http.Request, p string) {
	_, in, err := s.followSymlink(p)
	if err != nil {
		s.fail(w, err, "读取 "+p)
		return
	}
	if in.Type() == mxfs.TypeDir {
		http.Error(w, p+" 是目录", http.StatusMethodNotAllowed)
		return
	}
	tag := etagOf(in)
	// 条件请求：客户端拿 ETag 做缓存/乐观并发，不实现的话 Finder 会反复整文件重传
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if inm == "*" || strings.Contains(inm, tag) {
			w.Header().Set("ETag", tag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if im := r.Header.Get("If-Match"); im != "" && im != "*" && !strings.Contains(im, tag) {
		http.Error(w, "ETag 不匹配（文件已被别人改过）", http.StatusPreconditionFailed)
		return
	}
	w.Header().Set("ETag", tag)
	w.Header().Set("Content-Type", contentTypeOf(p))
	// 流式 + Range：ServeContent 只要一个 ReadSeeker。
	// 优先用"定格读取器"：下载过程中有人覆盖同名文件时，本次下载仍然发的是
	// 打开那一刻的那一份完整内容——否则 Content-Length 会和实际字节数对不上，
	// Windows 资源管理器收到"半截文件+连接异常"，整个复制失败。
	var rs io.ReadSeeker
	if snap, err := s.vfs.OpenSnap(p); err == nil {
		defer snap.Close() // 松手之后那些块才能被 GC 回收
		rs = snap
		w.Header().Set("Content-Length", fmt.Sprint(snap.Size()))
	} else {
		rs = &davFile{vfs: s.vfs, ino: in.Ino, size: int64(in.Size)}
	}
	http.ServeContent(w, r, path.Base(p), time.Unix(0, in.Mtime), rs)
}

func (s *davServer) put(w http.ResponseWriter, r *http.Request, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许写入", http.StatusForbidden)
		return
	}
	if !s.guardLocked(w, r, p) {
		return
	}
	if p == "/" {
		http.Error(w, "不能覆盖根目录", http.StatusConflict)
		return
	}
	existed := true
	var oldTag string
	if in, err := s.vfs.Stat(p); err != nil {
		existed = false
	} else if in.Type() == mxfs.TypeDir {
		http.Error(w, p+" 是目录，不能当文件写", http.StatusMethodNotAllowed)
		return
	} else {
		oldTag = etagOf(in)
	}
	if im := r.Header.Get("If-Match"); im != "" && im != "*" && oldTag != "" && !strings.Contains(im, oldTag) {
		http.Error(w, "ETag 不匹配（文件已被别人改过）", http.StatusPreconditionFailed)
		return
	}
	if inm := r.Header.Get("If-None-Match"); inm == "*" && existed {
		// "只有不存在时才创建"：这是客户端安全新建的方式
		http.Error(w, "目标已存在（If-None-Match: *）", http.StatusPreconditionFailed)
		return
	}
	// 流式落盘：请求体再大也只占一个 chunk 的缓冲
	if _, err := s.vfs.WriteFrom(p, r.Body); err != nil {
		s.fail(w, err, "写入 "+p)
		return
	}
	in, _ := s.vfs.Stat(p)
	if in != nil {
		w.Header().Set("ETag", fmt.Sprintf(`"%x-%x-%x"`, in.Ino, in.Size, in.Mtime))
	}
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (s *davServer) del(w http.ResponseWriter, r *http.Request, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许删除", http.StatusForbidden)
		return
	}
	if !s.guardLocked(w, r, p) {
		return
	}
	if p == "/" {
		http.Error(w, "不能删除根目录", http.StatusForbidden)
		return
	}
	// RFC 4918：对集合的 DELETE 语义上等价于 Depth: infinity，必须连同内容一起删，
	// 否则 Finder/Explorer 删个非空文件夹就报错——这是最容易被当成"这盘坏了"的地方。
	if err := s.vfs.RemoveAll(p); err != nil {
		s.fail(w, err, "删除 "+p)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *davServer) mkcol(w http.ResponseWriter, r *http.Request, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许创建目录", http.StatusForbidden)
		return
	}
	if !s.guardLocked(w, r, p) {
		return
	}
	if err := s.vfs.Mkdir(p, 0o755); err != nil {
		s.fail(w, err, "创建目录 "+p)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *davServer) copyMove(w http.ResponseWriter, r *http.Request, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许写入", http.StatusForbidden)
		return
	}
	dstHdr := r.Header.Get("Destination")
	if dstHdr == "" {
		http.Error(w, "缺少 Destination 头", http.StatusBadRequest)
		return
	}
	// Destination 是完整 URI 时，主机必须和当前请求一致：指向别的主机/端口
	// 直接拒绝（本服务只在卷内操作，跨主机不是合法目标）。
	if du, derr := url.Parse(dstHdr); derr == nil && du.Host != "" &&
		!strings.EqualFold(du.Host, r.Host) {
		http.Error(w, "Destination 指向另一台主机，拒绝", http.StatusBadRequest)
		return
	}
	dp := dstHdr
	if i := strings.Index(dp, "://"); i >= 0 {
		dp = dp[i+3:]
		if j := strings.Index(dp, "/"); j >= 0 {
			dp = dp[j:]
		} else {
			dp = "/"
		}
	}
	// Destination 是 URI，非 ASCII 与空格一定被百分号编码过（Finder/Explorer 都这样）。
	// 不解码就会在卷里真的建出 "%E6%90%AC%E8%B5%B0.bin" 这种名字：
	// 客户端以为改名成功，用户在卷里看到一串 %XX——静默改名，比报错难查得多。
	if un, uerr := url.PathUnescape(dp); uerr == nil {
		dp = un
	} else {
		http.Error(w, "Destination 的百分号编码不合法", http.StatusBadRequest)
		return
	}
	dst, ok := cleanPath(dp)
	if !ok || dst == "/" {
		http.Error(w, "Destination 非法", http.StatusBadRequest)
		return
	}
	sp, _ := cleanPath(p)
	if strings.HasPrefix(dst+"/", sp+"/") {
		// 把目录搬进/复制到自己的子孙里：Rename/Copy 做不成，也不是客户端的本意
		http.Error(w, "目标在源目录内部，拒绝", http.StatusConflict)
		return
	}
	if !s.guardLocked(w, r, p) || !s.guardLocked(w, r, dst) {
		return
	}
	overwrite := strings.EqualFold(r.Header.Get("Overwrite"), "T")
	_, statErr := s.vfs.Stat(dst)
	existed := statErr == nil
	if existed && !overwrite {
		http.Error(w, "目标已存在（Overwrite: F）", http.StatusPreconditionFailed)
		return
	}
	if existed {
		if err := s.vfs.Remove(dst); err != nil {
			s.fail(w, err, "覆盖前删除 "+dst)
			return
		}
	}
	var err error
	if r.Method == "MOVE" {
		err = s.vfs.Rename(p, dst)
	} else if sin, serr := s.vfs.Stat(p); serr == nil && sin.Type() == mxfs.TypeDir && r.Header.Get("Depth") == "0" {
		// Depth: 0 是"只复制集合本身、不要内容"（客户端用它建空目录），
		// 不是"拒绝复制目录"—— fs.Copy 的 recursive=false 恰好是后者，所以单独走 Mkdir
		err = s.vfs.Mkdir(dst, sin.Mode&0o777)
	} else {
		err = s.vfs.Copy(p, dst, true)
	}
	if err != nil {
		s.fail(w, err, r.Method+" "+p+" -> "+dst)
		return
	}
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

// ---- LOCK ----

func (s *davServer) lock(w http.ResponseWriter, r *http.Request, p string) {
	now := time.Now()
	// 刷新已有锁：客户端续期时带 If: (<token>)，必须回同一个令牌，
	// 否则续期反而让客户端手里的令牌失效（Office 会当场报"文件被锁定"）。
	if tk := lockTokenOf(r); tk != "" {
		s.mu.Lock()
		s.sweepLocks(now)
		for cur := p; ; {
			if lk, ok := s.locks[cur]; ok && lk.token == tk {
				s.locks[cur] = davLock{token: tk, expires: now.Add(lockTTL)}
				s.mu.Unlock()
				s.writeLockBody(w, tk, http.StatusOK)
				return
			}
			if cur == "/" {
				break
			}
			cur = path.Dir(cur)
		}
		s.mu.Unlock()
	}
	// 先判容量再动盘：锁表满了就直接 507，别先给人建出一个空文件来。
	s.mu.Lock()
	s.sweepLocks(now)
	_, locked := s.locks[p]
	full := !locked && len(s.locks) >= maxLocks
	s.mu.Unlock()
	if full {
		// 507 是 RFC 4918 里"服务端存不下锁"的标准回法
		http.Error(w, "锁表已满（清理后仍超过上限），稍后再试", http.StatusInsufficientStorage)
		return
	}
	// LOCK 一个还不存在的资源（lock-null，RFC 4918 9.10.4）：先建空文件再上锁，
	// 回 201。Finder 拖入新文件、Explorer 新建文档都会走这条路。
	created := false
	if s.vfs != nil {
		if _, err := s.vfs.Stat(p); err != nil {
			if s.ro {
				http.Error(w, "只读模式，不允许创建", http.StatusForbidden)
				return
			}
			if _, werr := s.vfs.WriteFrom(p, strings.NewReader("")); werr != nil {
				s.fail(w, werr, "锁定前创建 "+p)
				return
			}
			created = true
		}
	}
	s.mu.Lock()
	s.sweepLocks(now)
	if _, exists := s.locks[p]; !exists && len(s.locks) >= maxLocks {
		s.mu.Unlock()
		http.Error(w, "锁表已满（清理后仍超过上限），稍后再试", http.StatusInsufficientStorage)
		return
	}
	token := newLockToken()
	s.locks[p] = davLock{token: token, expires: now.Add(lockTTL)}
	s.mu.Unlock()
	if created {
		s.writeLockBody(w, token, http.StatusCreated)
	} else {
		s.writeLockBody(w, token, http.StatusOK)
	}
}

// newLockToken 生成不可预测的锁令牌。
//
// 原来是 "块号-纳秒时间-锁数量" 拼出来的：同一个局域网上谁拿到口令，就能按
// 大致时间推算出别人的令牌，然后伪造 If: 头把别人的锁"合法"顶掉。
// 加锁是为了防止互相踩，令牌可预测等于没加。
func newLockToken() string {
	var b [16]byte
	if _, err := crand.Read(b[:]); err != nil {
		// 极端情况下退化：至少别给出可预测的固定值
		binary.BigEndian.PutUint64(b[0:8], uint64(time.Now().UnixNano()))
		binary.BigEndian.PutUint64(b[8:16], uint64(os.Getpid()))
	}
	return "opaquelocktoken:" + hex.EncodeToString(b[:])
}

// writeLockBody 输出 lockdiscovery 正文；令牌每次都不一样，别在别处硬编码。
func (s *davServer) writeLockBody(w http.ResponseWriter, token string, code int) {
	w.Header().Set("Lock-Token", "<"+token+">")
	body := xml.Header + `<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>` +
		`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope>` +
		`<D:depth>infinity</D:depth><D:timeout>Second-3600</D:timeout>` +
		`<D:locktoken><D:href>` + token + `</D:href></D:locktoken>` +
		`</D:activelock></D:lockdiscovery></D:prop>`
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(code)
	io.WriteString(w, body)
}

func (s *davServer) unlock(w http.ResponseWriter, r *http.Request, p string) {
	tk := lockTokenOf(r)
	s.mu.Lock()
	s.sweepLocks(time.Now())
	lk, ok := s.locks[p]
	// 令牌不对就不许解：否则任何人 DELETE 一遍就能替别人解锁，
	// 锁等于没上（旧实现就是这么写的）。RFC 4918 用 409 表示令牌不匹配。
	if ok && (tk == "" || tk != lk.token) {
		s.mu.Unlock()
		http.Error(w, "锁令牌不匹配，拒绝解锁", http.StatusConflict)
		return
	}
	delete(s.locks, p)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *davServer) proppatch(w http.ResponseWriter, r *http.Request, p string) {
	if !s.guardLocked(w, r, p) {
		return
	}
	// 能落地的只做 getlastmodified（Windows/Office 复制文件后会 SET 它，
	// 一律 403 会让"复制后时间变了"变成每次都要吵的问题）；其余属性照规范 403，
	// 客户端会把它们当成"该属性不支持"继续干活，而不是把挂载判失败。
	okProps, badProps := s.applyProps(r, p)
	var b strings.Builder
	b.WriteString(xml.Header + `<D:multistatus xmlns:D="DAV:"><D:response><D:href>`)
	b.WriteString(xmlEscape(p))
	b.WriteString(`</D:href>`)
	if len(okProps) > 0 {
		b.WriteString(`<D:propstat><D:prop>`)
		for _, n := range okProps {
			b.WriteString(`<D:` + n + `/>`)
		}
		b.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
	}
	b.WriteString(`<D:propstat><D:prop>`)
	for _, n := range badProps {
		b.WriteString(`<D:` + n + `/>`)
	}
	if len(badProps) == 0 {
		b.WriteString(`<D:x-ignored/>`)
	}
	b.WriteString(`</D:prop><D:status>HTTP/1.1 403 Forbidden</D:status></D:propstat>`)
	b.WriteString(`</D:response></D:multistatus>`)
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, b.String())
}

// applyProps 处理 PROPPATCH 里的 set 段：只认 DAV:getlastmodified，其余原样报回去。
func (s *davServer) applyProps(r *http.Request, p string) (ok, bad []string) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(raw) == 0 {
		return nil, []string{"unknown"}
	}
	dec := xml.NewDecoder(strings.NewReader(string(raw)))
	inProp, inSet := 0, 0
	var cur string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "prop":
				inProp++
			case "set":
				inSet++
			default:
				if inProp > 0 && inSet > 0 {
					cur = t.Name.Local
					if t.Name.Space == "DAV:" && cur == "getlastmodified" {
						var v string
						if err := dec.DecodeElement(&v, &t); err == nil {
							if mt, perr := http.ParseTime(strings.TrimSpace(v)); perr == nil && !s.ro {
								if in, serr := s.vfs.Stat(p); serr == nil {
									s.vfs.Utimens(p, in.Mtime, mt.UnixNano())
									ok = append(ok, cur)
									continue
								}
							}
						}
						bad = append(bad, cur)
						continue
					}
					bad = append(bad, cur)
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "prop":
				inProp--
			case "set":
				inSet--
			}
		}
	}
	if ok == nil && bad == nil {
		bad = []string{"unknown"}
	}
	return ok, bad
}

// davFile 把 inode 包成 io.ReadSeeker，供 http.ServeContent 做 Range 与流式发送。
type davFile struct {
	vfs  *mxfs.FS
	ino  uint64
	size int64
	off  int64
}

func (f *davFile) Read(p []byte) (int, error) {
	if f.off >= f.size {
		return 0, io.EOF
	}
	if rem := f.size - f.off; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := f.vfs.ReadAtIno(f.ino, f.off, p)
	if n > 0 {
		f.off += int64(n)
	}
	if err != nil && err != io.EOF {
		return n, err
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (f *davFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.off = off
	case io.SeekCurrent:
		f.off += off
	case io.SeekEnd:
		f.off = f.size + off
	default:
		return 0, fmt.Errorf("非法 whence %d", whence)
	}
	if f.off < 0 {
		return 0, fmt.Errorf("偏移为负")
	}
	return f.off, nil
}
