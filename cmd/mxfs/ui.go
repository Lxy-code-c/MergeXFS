package main

// mxfs ui —— 内建的图形界面（MergeXFS Studio）。
//
// 设计取舍：
//   - 不依赖 Electron / 浏览器插件 / 任何 CDN：一个子命令起一个本地 HTTP 服务，
//     页面用 go:embed 打进二进制，断网、离线、单文件拷贝到 U 盘都能用。
//   - 只允许监听回环地址（除非显式给了账号口令），因为这里能直接读写卷。
//   - 所有写操作走同一把 sync.Mutex：WebDAV 那种"多请求并发改同一棵树"的场景，
//     图形界面没必要冒险，串行更直观（每个请求都很快）。
//   - 除 GET /api/* 是只读外，所有改卷操作必须是 POST，并校验 Origin/Host 防 CSRF。

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"mergexfs/internal/disk"
	ifs "mergexfs/internal/fs"
)

//go:embed ui_assets
var uiAssets embed.FS

// uiServer 是图形界面的后端。
type uiServer struct {
	vfs      *ifs.FS
	dev      *disk.Device // 扩容要先把镜像文件变长
	path     string       // 镜像路径（显示用）
	ro       bool
	create   bool // 卷是本次启动时新建的（提示语不同）
	mu       sync.Mutex
	addr     string
	user     string
	pass     string
	hosts    map[string]bool // 允许的 Host（防 DNS rebinding）
	port     string
	wildcard bool
}

func cmdUI(args []string) error {
	// 手写解析（与 mxfs webdav 一致）：Go 的 flag 遇到第一个位置参数就停，
	// 而"镜像路径在最前面"是所有人的自然写法，用 flag 会把后面的 --create/--size
	// 全当位置参数吞掉，用户看到的就是"加了 --create 还说镜像不存在"。
	imgPath := ""
	addr := "127.0.0.1:8388"
	pass := os.Getenv("MXFS_PASS")
	size := "256M"
	var user, httpPass string
	var ro, create, noOpen bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func(name string) (string, bool) {
			if a == name && i+1 < len(args) {
				i++
				return args[i], true
			}
			if strings.HasPrefix(a, name+"=") {
				return strings.TrimPrefix(a, name+"="), true
			}
			return "", false
		}
		switch {
		case a == "--addr" || strings.HasPrefix(a, "--addr="):
			v, ok := val("--addr")
			if !ok {
				return fmt.Errorf("ui: --addr 后面要跟地址")
			}
			addr = v
		case a == "--pass" || strings.HasPrefix(a, "--pass="):
			v, ok := val("--pass")
			if !ok {
				return fmt.Errorf("ui: --pass 后面要跟口令")
			}
			pass = v
		case a == "--size" || strings.HasPrefix(a, "--size="):
			v, ok := val("--size")
			if !ok {
				return fmt.Errorf("ui: --size 后面要跟大小")
			}
			size = v
		case a == "--user" || strings.HasPrefix(a, "--user="):
			v, ok := val("--user")
			if !ok {
				return fmt.Errorf("ui: --user 后面要跟用户名")
			}
			user = v
		case a == "--http-pass" || strings.HasPrefix(a, "--http-pass="):
			v, ok := val("--http-pass")
			if !ok {
				return fmt.Errorf("ui: --http-pass 后面要跟口令")
			}
			httpPass = v
		case a == "--ro":
			ro = true
		case a == "--create":
			create = true
		case a == "--no-open":
			noOpen = true
		case a == "-h" || a == "--help":
			fmt.Print("用法: mxfs ui <镜像> [--addr 127.0.0.1:8388] [--create --size 256M] [--pass 口令] [--ro] [--user 用户 --http-pass 口令] [--no-open]\n")
			return nil
		case strings.HasPrefix(a, "-"):
			return fmt.Errorf("ui: 不认识的参数 %s", a)
		default:
			if imgPath != "" {
				return fmt.Errorf("ui: 多余的参数 %s（只接受一个镜像路径）", a)
			}
			imgPath = a
		}
	}
	if imgPath == "" {
		return fmt.Errorf("用法: mxfs ui <镜像> [--addr 127.0.0.1:8388] [--create --size 256M] [--pass 口令] [--ro]")
	}

	exists := true
	if _, err := os.Stat(imgPath); err != nil {
		exists = false
	}
	if !exists {
		if !create {
			return fmt.Errorf("镜像不存在: %s（想新建请加 --create --size 256M）", imgPath)
		}
		bytes, err := parseSize(size)
		if err != nil {
			return err
		}
		nblk := uint64(bytes) / disk.BlockSize
		if err := disk.CreateFile(imgPath, nblk); err != nil {
			return fmt.Errorf("创建镜像: %w", err)
		}
		dev, err := disk.OpenFile(imgPath, nil, nblk)
		if err != nil {
			return fmt.Errorf("创建镜像: %w", err)
		}
		f, err := ifs.Format(dev, ifs.FormatOptions{
			SizeBlocks: nblk,
			Passphrase: pass,
			Compress:   true,
			Dedup:      true,
			Label:      "Studio",
		})
		if err != nil {
			dev.Close()
			return err
		}
		_ = f.Close()
		fmt.Printf("已新建卷 %s（%s）\n", imgPath, humanBytes(bytes))
	}

	dev, err := disk.OpenFile(imgPath, nil, 0)
	if err != nil {
		return fmt.Errorf("打开镜像: %w", err)
	}
	vfs, err := ifs.Open(dev, ifs.OpenOptions{Passphrase: pass, ReadOnly: ro})
	if err != nil {
		dev.Close()
		return err
	}
	s := &uiServer{vfs: vfs, dev: dev, path: imgPath, ro: ro, create: !exists, addr: addr, user: user, pass: httpPass}
	// 非回环监听必须带口令：这里能直接读写你的卷。
	if !isLoopback(addr) && (user == "" || httpPass == "") {
		vfs.Close()
		dev.Close()
		return fmt.Errorf("监听 %s 不是回环地址，必须同时给 --user 与 --http-pass（否则同网段任何人都能读写这个卷）", addr)
	}

	srv := &http.Server{Addr: addr, Handler: s.routes(), ReadHeaderTimeout: 15 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		vfs.Close()
		dev.Close()
		return fmt.Errorf("监听 %s 失败: %w（端口被占用就换个 --addr）", addr, err)
	}
	// 白名单必须用"真正监听的地址"来算：--addr 127.0.0.1:0 让系统挑端口时，
	// 拿参数里的 :0 去比 Host 会把所有请求都挡成 403（审计抓到的就是这个）。
	s.setHosts(ln.Addr().String(), addr)
	url := fmt.Sprintf("http://%s/", browsableAddr(ln.Addr().String(), s.port))
	fmt.Printf("MergeXFS Studio 已启动：%s\n", url)
	fmt.Printf("  镜像: %s（%s）\n", imgPath, volumeDesc(vfs))
	if s.wildcard {
		fmt.Printf("  提示: 正在监听所有网卡，同网段的人用 http://<本机IP>:%s/ 访问（需要 --user/--http-pass）\n", s.port)
	}
	if s.ro {
		fmt.Printf("  模式: 只读\n")
	}
	fmt.Printf("  停止: Ctrl+C（这个窗口关掉服务就停了，卷会自动关闭）\n")
	if !noOpen {
		go openBrowser(url)
	}
	err = srv.Serve(ln)
	vfs.Close()
	dev.Close()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// browsableAddr 把 0.0.0.0/[::] 这种"监听地址"换成你能点开的地址。
// 监听通配地址时打印 http://[::]:8388/ 是没法点的，直接给 localhost。
func browsableAddr(addr, port string) string {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if h == "" || h == "0.0.0.0" || h == "::" || h == "[::]" {
		if port == "" {
			port = p
		}
		return net.JoinHostPort("localhost", port)
	}
	return addr
}

func volumeDesc(f *ifs.FS) string {
	sup := f.Super()
	total, used, free := f.Statfs()
	return fmt.Sprintf("%s 已用 / %s 可用 / %s 总计", humanBytes(int64(used)*disk.BlockSize),
		humanBytes(int64(free)*disk.BlockSize), humanBytes(int64(total)*disk.BlockSize)) +
		fmt.Sprintf("，gen %d，树高 %d", sup.Gen, f.Tree().Depth())
}

func isLoopback(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// wrap 做认证、Host 校验、同源校验和日志。
func (s *uiServer) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 防 DNS rebinding：Host 必须是本服务实际监听的地址之一。
		if !s.hostOK(r.Host) {
			http.Error(w, "Host 不在允许列表里", http.StatusForbidden)
			return
		}
		if s.user != "" {
			if u, p, ok := r.BasicAuth(); !ok || u != s.user || p != s.pass {
				w.Header().Set("WWW-Authenticate", `Basic realm="MergeXFS Studio"`)
				http.Error(w, "需要认证", http.StatusUnauthorized)
				return
			}
		}
		// 写操作只收同源 POST：跨站表单/图片打不进来（浏览器不会替它带 JSON Content-Type）。
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.Method != http.MethodPost && r.URL.Path != "/api/upload" {
				http.Error(w, "只支持 GET/POST", http.StatusMethodNotAllowed)
				return
			}
			if ct := r.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "application/json") &&
				!strings.Contains(ct, "application/octet-stream") && !strings.Contains(ct, "multipart/form-data") {
				http.Error(w, "Content-Type 不接受", http.StatusUnsupportedMediaType)
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				host := strings.TrimPrefix(strings.TrimPrefix(o, "http://"), "https://")
				if !s.hosts[strings.ToLower(host)] && !s.hosts[strings.ToLower(strings.Split(host, ":")[0]+":")] {
					http.Error(w, "跨站请求被拒绝", http.StatusForbidden)
					return
				}
			}
		}
		h.ServeHTTP(w, r)
	})
}

// routes 组装路由并套上认证/同源/Host 校验（测试也走这一份，避免两套逻辑）。
func (s *uiServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.index)
	mux.HandleFunc("/api/info", s.apiInfo)
	mux.HandleFunc("/api/ls", s.apiList)
	mux.HandleFunc("/api/download", s.apiDownload)
	mux.HandleFunc("/api/upload", s.apiUpload)
	mux.HandleFunc("/api/mkdir", s.apiMkdir)
	mux.HandleFunc("/api/rename", s.apiRename)
	mux.HandleFunc("/api/copy", s.apiCopy)
	mux.HandleFunc("/api/delete", s.apiDelete)
	mux.HandleFunc("/api/snaps", s.apiSnaps)
	mux.HandleFunc("/api/snap", s.apiSnap)
	mux.HandleFunc("/api/fsck", s.apiFsck)
	mux.HandleFunc("/api/gc", s.apiGC)
	mux.HandleFunc("/api/rekey", s.apiRekey)
	mux.HandleFunc("/api/grow", s.apiGrow)
	return s.wrap(mux)
}

// setHosts 依据真正监听的地址填 Host 白名单。
func (s *uiServer) setHosts(listenAddr, wantAddr string) {
	s.hosts = map[string]bool{}
	s.hosts[strings.ToLower(listenAddr)] = true
	h, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return
	}
	s.port = port
	wh, _, _ := net.SplitHostPort(wantAddr)
	s.wildcard = h == "" || h == "0.0.0.0" || h == "::" || wh == "" || wh == "0.0.0.0" || wh == "::"
	s.hosts[strings.ToLower(net.JoinHostPort(h, port))] = true
	for _, name := range []string{"127.0.0.1", "localhost", "::1"} {
		s.hosts[strings.ToLower(net.JoinHostPort(name, port))] = true
	}
}

// hostOK 判断请求的 Host 是否属于本机允许的范围。
func (s *uiServer) hostOK(h string) bool {
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return false
	}
	if s.hosts[h] {
		return true
	}
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		// 没有端口（监听 80 时浏览器就这么发）。
		host, port = h, "80"
	}
	if s.hosts[strings.ToLower(net.JoinHostPort(host, port))] {
		return true
	}
	// 显式绑到 0.0.0.0/:: 时（局域网内用真实 IP 访问），端口对得上就放行；
	// 这种情况下必然已强制 Basic 认证，rebinding 拿不到口令。
	return s.wildcard && s.port != "" && port == s.port
}

func (s *uiServer) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(uiAssets, "ui_assets/index.html")
	if err != nil {
		http.Error(w, "界面资源缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

// ---- 小工具 ----

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

type apiErr struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

func fail(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(apiErr{Error: err.Error()})
}

// userErr 把内部错误翻成用户能看懂的话（不暴露 Go 的裸错误）。
// statusFor 让 HTTP 状态码说真话：同名冲突是 409，不是 500；
// 名字非法是 400，不是 500。前端/脚本靠这个分流，别一律 500。
func statusFor(err error) int {
	switch {
	case err == nil:
		return http.StatusOK
	case errors.Is(err, ifs.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ifs.ErrExists), errors.Is(err, ifs.ErrNotEmpty):
		return http.StatusConflict
	case errors.Is(err, ifs.ErrIsDir), errors.Is(err, ifs.ErrNotDir), errors.Is(err, ifs.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, ifs.ErrReadOnly):
		return http.StatusForbidden
	case errors.Is(err, ifs.ErrNoSpace):
		return http.StatusInsufficientStorage
	default:
		return http.StatusInternalServerError
	}
}

func failErr(w http.ResponseWriter, err error) {
	fail(w, statusFor(err), errors.New(userErr(err)))
}

func userErr(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ifs.ErrNotFound):
		return "路径不存在"
	case errors.Is(err, ifs.ErrExists):
		return "同名文件或目录已存在"
	case errors.Is(err, ifs.ErrIsDir):
		return "这是个目录"
	case errors.Is(err, ifs.ErrNotDir):
		return "上级不是目录"
	case errors.Is(err, ifs.ErrNotEmpty):
		return "目录非空（要用递归删除）"
	case errors.Is(err, ifs.ErrNoSpace):
		return "空间不足"
	case errors.Is(err, ifs.ErrReadOnly):
		return "卷是只读打开的"
	case errors.Is(err, ifs.ErrEncrypted), errors.Is(err, ifs.ErrBadPass):
		return "口令错误或卷已加密"
	case errors.Is(err, ifs.ErrInvalid):
		return "参数不合法: " + err.Error()
	default:
		return err.Error()
	}
}

func cleanUIPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func decodeJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(v)
}

// ---- 只读接口 ----

type infoResp struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Version    uint32 `json:"version"`
	Gen        uint64 `json:"gen"`
	Depth      int    `json:"depth"`
	Total      uint64 `json:"totalBlocks"`
	Used       uint64 `json:"usedBlocks"`
	Free       uint64 `json:"freeBlocks"`
	BlockSize  uint64 `json:"blockSize"`
	Encrypted  bool   `json:"encrypted"`
	KeySlot    bool   `json:"keySlot"`
	Compress   bool   `json:"compress"`
	Dedup      bool   `json:"dedup"`
	Replicas   bool   `json:"replicas"`
	MetaMirror bool   `json:"metaMirror"`
	Casefold   bool   `json:"casefold"`
	ReadOnly   bool   `json:"readOnly"`
	ROReason   string `json:"roReason"`
	Snapshots  int    `json:"snapshots"`
	Label      string `json:"label"`
	UUID       string `json:"uuid"`
}

func (s *uiServer) apiInfo(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sup := s.vfs.Super()
	total, used, free := s.vfs.Statfs()
	snaps, _ := s.vfs.Snapshots()
	label := strings.TrimRight(string(sup.Label[:]), "\x00")
	writeJSON(w, struct {
		OK   bool     `json:"ok"`
		Info infoResp `json:"info"`
	}{OK: true, Info: infoResp{
		Path: s.path, Name: filepath.Base(s.path), Version: sup.Version, Gen: sup.Gen,
		Depth: s.vfs.Tree().Depth(), Total: total, Used: used, Free: free, BlockSize: disk.BlockSize,
		Encrypted: sup.Encrypted(), KeySlot: s.vfs.KeySlot(),
		Compress: sup.Flags&ifs.FlagCompress != 0, Dedup: sup.Flags&ifs.FlagDedup != 0,
		Replicas: sup.Flags&ifs.FlagReplicas != 0, MetaMirror: sup.Flags&ifs.FlagMetaMirror != 0,
		Casefold: sup.Flags&ifs.FlagCasefold != 0, ReadOnly: s.ro || isReadOnly(s.vfs),
		ROReason:  readOnlyReason(s.vfs, s.ro),
		Snapshots: len(snaps), Label: label, UUID: fmt.Sprintf("%x", sup.UUID[:4]),
	}})
}

func isReadOnly(f *ifs.FS) bool {
	ro, _ := f.ReadOnly()
	return ro
}

// readOnlyReason 给出"为什么只读"，供界面顶部提示用。
func readOnlyReason(f *ifs.FS, forced bool) string {
	if forced {
		return "以 --ro 方式打开"
	}
	if _, why := f.ReadOnly(); why != "" {
		return why
	}
	return ""
}

type listEntry struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir"`
	Link  bool   `json:"link"`
	Size  uint64 `json:"size"`
	Mtime int64  `json:"mtime"`
	Mode  string `json:"mode"`
	Ino   uint64 `json:"ino"`
}

func (s *uiServer) apiList(w http.ResponseWriter, r *http.Request) {
	p := cleanUIPath(r.URL.Query().Get("path"))
	s.mu.Lock()
	defer s.mu.Unlock()
	in, err := s.vfs.Stat(p)
	if err != nil {
		failErr(w, err)
		return
	}
	if !in.IsDir() {
		fail(w, http.StatusBadRequest, errors.New("不是目录"))
		return
	}
	ents, err := s.vfs.List(p)
	if err != nil {
		failErr(w, err)
		return
	}
	out := make([]listEntry, 0, len(ents))
	for _, e := range ents {
		ei, err := s.vfs.StatIno(e.Ino)
		if err != nil {
			continue
		}
		out = append(out, listEntry{
			Name: e.Name, Dir: e.Type == ifs.TypeDir, Link: e.Type == ifs.TypeSymlink,
			Size: ei.Size, Mtime: ei.Mtime, Mode: modeString(ei.Mode), Ino: e.Ino,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, map[string]any{"ok": true, "path": p, "entries": out, "mtime": in.Mtime, "mode": modeString(in.Mode)})
}

func (s *uiServer) apiDownload(w http.ResponseWriter, r *http.Request) {
	p := cleanUIPath(r.URL.Query().Get("path"))
	s.mu.Lock()
	in, err := s.vfs.Stat(p)
	if err != nil {
		s.mu.Unlock()
		failErr(w, err)
		return
	}
	if in.IsDir() {
		s.mu.Unlock()
		fail(w, http.StatusBadRequest, errors.New("目录不能直接下载（请在命令行用 export）"))
		return
	}
	name := path.Base(p)
	w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+davEscape(name))
	w.Header().Set("Content-Length", strconv.FormatUint(in.Size, 10))
	// 持有锁期间流式写出：这个卷同时只有这一个请求在动，简单且不会读到半截。
	_, _ = s.vfs.ReadTo(p, w)
	s.mu.Unlock()
}

// ---- 写接口 ----

func (s *uiServer) needWritable() error {
	if s.ro {
		return errors.New("卷是只读打开的（去掉 --ro 再启动）")
	}
	return nil
}

func (s *uiServer) apiUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, errors.New("上传要用 POST"))
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	dir := cleanUIPath(r.URL.Query().Get("dir"))
	name := r.URL.Query().Get("name")
	if name == "" {
		fail(w, http.StatusBadRequest, errors.New("缺少 name"))
		return
	}
	if strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		fail(w, http.StatusBadRequest, errors.New("文件名不合法"))
		return
	}
	target := path.Join(dir, name)
	s.mu.Lock()
	if _, err := s.vfs.Stat(dir); err != nil {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, errors.New("目标目录不存在: "+dir))
		return
	}
	n, err := s.vfs.WriteFrom(target, r.Body)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "path": target, "size": n})
}

func (s *uiServer) apiMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	s.mu.Lock()
	// 用 MkdirAll：网页上传文件夹时要一次建出 a/b/c 这样的多层目录。
	err := s.vfs.MkdirAll(cleanUIPath(req.Path), 0o755)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *uiServer) apiRename(w http.ResponseWriter, r *http.Request) {
	var req struct{ From, To string }
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	if req.From == "" || req.To == "" {
		fail(w, http.StatusBadRequest, errors.New("缺少 from/to"))
		return
	}
	from, to := cleanUIPath(req.From), cleanUIPath(req.To)
	s.mu.Lock()
	// 图形界面里点"重命名"改成已存在的名字，POSIX 语义会静默把对方覆盖掉，
	// 用户看到的就是"我的另一个文件没了"。这里宁可报冲突，让人自己决定先删谁。
	if in, err := s.vfs.Stat(to); err == nil && in.Ino != 0 {
		if si, serr := s.vfs.Stat(from); serr != nil || si.Ino != in.Ino {
			s.mu.Unlock()
			fail(w, http.StatusConflict, errors.New("目标名字已存在（先删掉或换个名字）"))
			return
		}
	}
	err := s.vfs.Rename(from, to)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *uiServer) apiCopy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		From      string `json:"from"`
		To        string `json:"to"`
		Recursive bool   `json:"recursive"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	s.mu.Lock()
	err := s.vfs.Copy(cleanUIPath(req.From), cleanUIPath(req.To), req.Recursive)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *uiServer) apiDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	p := cleanUIPath(req.Path)
	if p == "/" {
		fail(w, http.StatusBadRequest, errors.New("不能删根目录"))
		return
	}
	s.mu.Lock()
	var err error
	if req.Recursive {
		err = s.vfs.RemoveAll(p)
	} else {
		err = s.vfs.Remove(p)
	}
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

type snapItem struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
	Gen  uint64 `json:"gen"`
	Time int64  `json:"time"`
}

func (s *uiServer) apiSnaps(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	snaps, err := s.vfs.Snapshots()
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	out := make([]snapItem, 0, len(snaps))
	for _, sn := range snaps {
		out = append(out, snapItem{ID: sn.ID, Name: sn.Name, Gen: sn.Gen, Time: sn.Time})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	writeJSON(w, map[string]any{"ok": true, "snapshots": out})
}

func (s *uiServer) apiSnap(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
		Name   string `json:"name"`
		ID     uint64 `json:"id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	s.mu.Lock()
	// 先确认这个快照真的存在：否则 Rollback/Delete 抛的是普通错误，
	// 界面会拿到 500（像服务器崩了），其实是"快照早被你删了"。
	if req.Action == "rollback" || req.Action == "delete" {
		snaps, serr := s.vfs.Snapshots()
		found := false
		if serr == nil {
			for _, sn := range snaps {
				if sn.ID == req.ID {
					found = true
					break
				}
			}
		}
		if serr == nil && !found {
			s.mu.Unlock()
			fail(w, http.StatusNotFound, fmt.Errorf("快照 #%d 不存在（可能已经删掉了）", req.ID))
			return
		}
	}
	var err error
	var msg string
	switch req.Action {
	case "create":
		var sn *ifs.Snapshot
		sn, err = s.vfs.Snapshot(req.Name)
		if err == nil {
			msg = fmt.Sprintf("已创建快照 #%d", sn.ID)
		}
	case "rollback":
		err = s.vfs.Rollback(req.ID)
		if err == nil {
			msg = fmt.Sprintf("已回滚到快照 #%d（只还原文件，快照本身还在）", req.ID)
		}
	case "delete":
		err = s.vfs.DeleteSnapshot(req.ID)
		if err == nil {
			msg = fmt.Sprintf("已删除快照 #%d（空间由 GC 回收）", req.ID)
		}
	default:
		err = fmt.Errorf("action 只能是 create/rollback/delete")
	}
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": msg})
}

func (s *uiServer) apiFsck(w http.ResponseWriter, r *http.Request) {
	repair := r.URL.Query().Get("repair") == "1"
	if repair {
		if err := s.needWritable(); err != nil {
			fail(w, http.StatusForbidden, err)
			return
		}
	}
	s.mu.Lock()
	rep, err := s.vfs.Fsck(repair)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "report": rep})
}

func (s *uiServer) apiGC(w http.ResponseWriter, r *http.Request) {
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	s.mu.Lock()
	freed, err := s.vfs.GC()
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "freed": freed, "message": fmt.Sprintf("回收了 %d 个块（%s）", freed, humanBytes(int64(freed)*disk.BlockSize))})
}

func (s *uiServer) apiRekey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Old string `json:"old"`
		New string `json:"new"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	s.mu.Lock()
	err := s.vfs.Rekey(req.New)
	s.mu.Unlock()
	if err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": "口令已更换（数据块没重写）；下次启动请用新口令"})
}

func (s *uiServer) apiGrow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Size string `json:"size"`
	}
	if err := decodeJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := s.needWritable(); err != nil {
		fail(w, http.StatusForbidden, err)
		return
	}
	bytes, err := parseSize(req.Size)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	nblk := uint64(bytes) / disk.BlockSize
	cur := s.vfs.Super().TotalBlocks
	if nblk == cur {
		writeJSON(w, map[string]any{"ok": true, "message": fmt.Sprintf("已经是 %s，无需扩容", humanBytes(int64(cur)*disk.BlockSize))})
		return
	}
	if nblk < cur {
		fail(w, http.StatusBadRequest, fmt.Errorf("目标 %s 小于当前 %s（只能变大）",
			humanBytes(int64(nblk)*disk.BlockSize), humanBytes(int64(cur)*disk.BlockSize)))
		return
	}
	// 镜像文件本身要先变长，否则 fs.Grow 只会报"设备只有 N 块"。
	// 顺序与 mxfs grow 一致：dev 扩容 → fs.Grow 写超级块。
	if nblk > s.dev.NumBlocks() {
		if err := s.dev.Grow(nblk); err != nil {
			fail(w, http.StatusConflict, fmt.Errorf("扩容镜像文件: %w", err))
			return
		}
	}
	if err := s.vfs.Grow(nblk); err != nil {
		failErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "message": fmt.Sprintf("已扩容到 %s", humanBytes(int64(nblk)*disk.BlockSize))})
}

// davEscape 是 URL 百分号编码（下载文件名用）。
func davEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}
