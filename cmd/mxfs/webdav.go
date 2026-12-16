package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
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
		return fmt.Errorf("用法: mxfs webdav <镜像> [--addr 127.0.0.1:8080] [--user 用户 --pass 口令] [--ro]")
	}
	img := args[0]
	pass := os.Getenv("MXFS_PASS")
	addr := "127.0.0.1:8080"
	var user, httpPass string
	ro := false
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
		default:
			return fmt.Errorf("webdav: 不认识的参数 %s（支持 --addr --user --http-pass --pass --ro）", a)
		}
	}
	if (user == "") != (httpPass == "") {
		return fmt.Errorf("webdav: --user 与 --http-pass 要一起给，否则等于没有认证")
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

	srv := &davServer{vfs: v, ro: ro, user: user, pass: httpPass, locks: map[string]string{}}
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

type davServer struct {
	vfs  *mxfs.FS
	ro   bool
	user string
	pass string

	mu    sync.Mutex
	locks map[string]string // 路径 -> 令牌（最简：后到覆盖）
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

func (s *davServer) auth(w http.ResponseWriter, r *http.Request) bool {
	if s.user == "" {
		return true
	}
	u, p, ok := r.BasicAuth()
	if ok && u == s.user && p == s.pass {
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
		s.del(w, p)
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
		ents, err := s.vfs.List(p)
		if err != nil {
			s.fail(w, err, "列出 "+p)
			return
		}
		prefix := strings.TrimSuffix(href, "/")
		for _, e := range ents {
			cp := path.Join(p, e.Name)
			cin, err := s.vfs.Stat(cp)
			if err != nil {
				continue // 列目录期间被删掉的项跳过，别让整次 PROPFIND 失败
			}
			ch := prefix + "/" + urlEscape(e.Name)
			if cin.Type() == mxfs.TypeDir {
				ch += "/"
			}
			b.WriteString(s.responseXML(cp, cin, ch))
		}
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

func (s *davServer) get(w http.ResponseWriter, r *http.Request, p string) {
	in, err := s.vfs.Stat(p)
	if err != nil {
		s.fail(w, err, "读取 "+p)
		return
	}
	if in.Type() == mxfs.TypeDir {
		http.Error(w, p+" 是目录", http.StatusMethodNotAllowed)
		return
	}
	data, err := s.vfs.ReadAll(p)
	if err != nil {
		s.fail(w, err, "读取 "+p)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x-%x"`, in.Ino, in.Size, in.Mtime))
	w.Header().Set("Content-Type", contentTypeOf(p))
	http.ServeContent(w, r, path.Base(p), time.Unix(0, in.Mtime), bytes.NewReader(data))
}

func (s *davServer) put(w http.ResponseWriter, r *http.Request, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许写入", http.StatusForbidden)
		return
	}
	if p == "/" {
		http.Error(w, "不能覆盖根目录", http.StatusConflict)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<32))
	if err != nil {
		http.Error(w, "读取请求体失败: "+err.Error(), http.StatusBadRequest)
		return
	}
	existed := true
	if _, err := s.vfs.Stat(p); err != nil {
		existed = false
	}
	if err := s.vfs.WriteFile(p, body); err != nil {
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

func (s *davServer) del(w http.ResponseWriter, p string) {
	if s.ro {
		http.Error(w, "只读模式，不允许删除", http.StatusForbidden)
		return
	}
	if p == "/" {
		http.Error(w, "不能删除根目录", http.StatusForbidden)
		return
	}
	if err := s.vfs.Remove(p); err != nil {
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
	dp := dstHdr
	if i := strings.Index(dp, "://"); i >= 0 {
		dp = dp[i+3:]
		if j := strings.Index(dp, "/"); j >= 0 {
			dp = dp[j:]
		} else {
			dp = "/"
		}
	}
	dst, ok := cleanPath(dp)
	if !ok || dst == "/" {
		http.Error(w, "Destination 非法", http.StatusBadRequest)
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
	token := fmt.Sprintf("opaquelocktoken:%d-%d", time.Now().UnixNano(), len(s.locks))
	s.mu.Lock()
	s.locks[p] = token
	s.mu.Unlock()
	w.Header().Set("Lock-Token", "<"+token+">")
	body := xml.Header + `<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock>` +
		`<D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope>` +
		`<D:depth>infinity</D:depth><D:timeout>Second-3600</D:timeout>` +
		`<D:locktoken><D:href>` + token + `</D:href></D:locktoken>` +
		`</D:activelock></D:lockdiscovery></D:prop>`
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, body)
}

func (s *davServer) unlock(w http.ResponseWriter, r *http.Request, p string) {
	s.mu.Lock()
	delete(s.locks, p)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *davServer) proppatch(w http.ResponseWriter, r *http.Request, p string) {
	// 不支持自定义属性（Finder 打标签会走到这里）：按规范回 207 + 403，
	// 客户端会当成"该属性不支持"继续干活，而不是把整个挂载判失败。
	body := xml.Header + `<D:multistatus xmlns:D="DAV:"><D:response><D:href>` +
		urlEscape(p) + `</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 403 Forbidden</D:status>` +
		`</D:propstat></D:response></D:multistatus>`
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, body)
}
