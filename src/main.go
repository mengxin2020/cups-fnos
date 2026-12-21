package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

const version = "1.0.4"

// gatewayPrefix fnOS 统一网关转发的应用前缀；剥前缀前的原始路径经 context 传给鉴权中间件，
// 用于生成带前缀的登录页跳转地址（否则会被浏览器解析到站点根 /login，打开 fnOS 登录页）
const gatewayPrefix = "/app/cups-print"

// originalPathKey 记录剥网关前缀之前的原始请求路径
type originalPathKey struct{}

type config struct {
	addr      string
	dataDir   string
	uploadDir string
	logPath   string
}

type server struct {
	cfg     config
	auth    *authStore
	mu      sync.Mutex
	history []printRecord
}

// gatewayCtxKey 标记请求来自 fnOS 网关的 Unix socket（可信任网关注入的用户头）
type gatewayCtxKey struct{}

func markGatewayRequest(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), gatewayCtxKey{}, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
}

func main() {
	var (
		mode = flag.String("mode", "serve", "serve or progress")
		addr = flag.String("addr", "", "listen address")
		vdir = flag.String("var", "", "runtime data directory")
	)
	flag.Parse()

	dataDir := *vdir
	if dataDir == "" {
		dataDir = env("TRIM_PKGVAR", filepath.Join(".", "data"))
	}
	if *addr == "" {
		*addr = ":" + env("TRIM_SERVICE_PORT", "1180")
	}

	if *mode == "progress" {
		runProgressServer(*addr, dataDir)
		return
	}
	if *mode != "serve" {
		log.Fatalf("unknown mode: %s", *mode)
	}

	cfg := config{
		addr:      *addr,
		dataDir:   dataDir,
		uploadDir: filepath.Join(dataDir, "uploads"),
		logPath:   filepath.Join(dataDir, "logs", "app.log"),
	}
	if err := os.MkdirAll(cfg.uploadDir, 0o775); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.logPath), 0o775); err != nil {
		log.Fatal(err)
	}

	// 写入真实服务进程 PID，供 cmd/main 的 status/stop 精确管理
	_ = os.WriteFile(filepath.Join(dataDir, "app.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)

	s := &server{cfg: cfg, auth: loadAuthStore(cfg.dataDir)}
	s.loadHistory()

	// 定期清理上传目录中超过 7 天的源文件与转换产物，避免磁盘无限增长
	go func() {
		s.cleanUploads(7*24*time.Hour, true)
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			s.cleanUploads(7*24*time.Hour, true)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/printers", s.handlePrinters)
	mux.HandleFunc("GET /api/printers/discover", s.handleDiscoverPrinters)
	mux.HandleFunc("GET /api/printers/probe", s.handleProbePrinter)
	mux.HandleFunc("POST /api/printers", s.handleAddPrinter)
	mux.HandleFunc("POST /api/printers/{name}/default", s.handleSetDefault)
	mux.HandleFunc("POST /api/printers/{name}/test", s.handleTestPrint)
	mux.HandleFunc("DELETE /api/printers/{name}", s.handleDeletePrinter)
	mux.HandleFunc("GET /api/printers/{name}/supplies", s.handleSupplies)
	mux.HandleFunc("GET /api/cups-jobs", s.handleCUPSJobs)
	mux.HandleFunc("GET /api/jobs", s.handleJobs)
	mux.HandleFunc("DELETE /api/jobs/{id}", s.handleCancelJob)
	mux.HandleFunc("POST /api/print", s.handlePrint)
	mux.HandleFunc("POST /api/print-nas", s.handlePrintNAS)
	mux.HandleFunc("GET /api/nas/list", s.handleNasList)
	mux.HandleFunc("GET /api/history", s.handleHistory)
	mux.HandleFunc("DELETE /api/history", s.handleClearHistory)
	mux.HandleFunc("GET /api/progress", s.handleProgress)
	mux.HandleFunc("GET /api/drivers", s.handleDrivers)
	mux.HandleFunc("POST /api/drivers/install", s.handleDriverInstall)
	mux.HandleFunc("POST /api/drivers/upload", s.handleDriverUpload)
	mux.HandleFunc("GET /api/drivers/task", s.handleDriverTask)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("GET /api/file/{id}", s.handleFile)
	mux.HandleFunc("GET /api/auth", s.handleAuthStatus)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("POST /api/password", s.handleChangePassword)
	mux.HandleFunc("GET /login", s.handleLoginPage)

	webRoot, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatal(err)
	}
	static := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.FileServer(http.FS(webRoot)).ServeHTTP(w, r)
	})
	mux.Handle("GET /", static)

	// fnOS 网关会把 /app/cups-print/... 转发到应用，统一去掉前缀；之后统一做密码鉴权。
	// 鉴权重定向需要原始路径（带前缀），先存入 context 再剥前缀
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origPath := r.URL.Path
		if r.URL.Path == gatewayPrefix {
			r.URL.Path = "/"
		} else if strings.HasPrefix(r.URL.Path, gatewayPrefix+"/") {
			r.URL.Path = strings.TrimPrefix(r.URL.Path, gatewayPrefix)
		}
		ctx := context.WithValue(r.Context(), originalPathKey{}, origPath)
		s.auth.requireAuth(mux).ServeHTTP(w, r.WithContext(ctx))
	})

	// 同时提供网关用的 Unix socket，避免 HTTPS 桌面里直连 HTTP 端口被浏览器拦截
	if appDest := env("TRIM_APPDEST", ""); appDest != "" {
		sockPath := filepath.Join(appDest, "app.sock")
		_ = os.Remove(sockPath)
		if ln, err := net.Listen("unix", sockPath); err == nil {
			_ = os.Chmod(sockPath, 0o666)
			go func() {
				// 经网关 socket 进来的请求才标记为可信（rootsFor 才会信任 X-Trim-Userid）
				if err := http.Serve(ln, markGatewayRequest(handler)); err != nil {
					log.Printf("gateway socket stopped: %v", err)
				}
			}()
			log.Printf("CUPS 打印中心 gateway socket: %s", sockPath)
		} else {
			log.Printf("无法创建 gateway socket %s: %v", sockPath, err)
		}
	}

	srv := &http.Server{
		Addr:              cfg.addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("CUPS 打印中心 %s listening on %s (data=%s)", version, cfg.addr, cfg.dataDir)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	// 三个查询相互独立，并行执行；CUPS 响应慢时最坏耗时由串行叠加降为最慢单项
	var (
		state    cupsStatus
		printers []printerInfo
		jobs     []jobInfo
		wg       sync.WaitGroup
	)
	wg.Add(3)
	go func() { defer wg.Done(); state = cupsState() }()
	go func() { defer wg.Done(); printers, _ = listPrinters() }()
	go func() { defer wg.Done(); jobs, _ = listJobs("not-completed") }()
	wg.Wait()
	history := s.snapshotHistory()
	today := 0
	now := time.Now().Format("2006-01-02")
	for _, rec := range history {
		if strings.HasPrefix(rec.Time, now) {
			today++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"name":         "CUPS 打印中心",
		"version":      version,
		"cupsRunning":  state.Running,
		"cupsVersion":  state.Version,
		"cupsMessage":  state.Message,
		"printerCount": len(printers),
		"jobCount":     len(jobs),
		"todayPrints":  today,
		"serverTime":   time.Now().Format("2006-01-02 15:04:05"),
	})
}

func (s *server) handleLogs(w http.ResponseWriter, r *http.Request) {
	lines := tailFile(s.cfg.logPath, 200)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lines": lines})
}

func tailFile(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	// 日志可能很大，只读取末尾 64KB 足够生成最后 200 行
	const maxRead = 64 << 10
	info, err := f.Stat()
	if err != nil {
		return []string{}
	}
	offset := int64(0)
	if info.Size() > maxRead {
		offset = info.Size() - maxRead
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return []string{}
	}
	buf := make([]byte, maxRead)
	read, _ := io.ReadFull(f, buf)
	if read <= 0 {
		return []string{}
	}
	text := string(buf[:read])
	if offset > 0 {
		// 丢弃开头的半行
		if idx := strings.IndexByte(text, '\n'); idx >= 0 {
			text = text[idx+1:]
		}
	}
	parts := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(parts) > n {
		parts = parts[len(parts)-n:]
	}
	return parts
}

func jsonPath(s *server) string {
	return filepath.Join(s.cfg.dataDir, "install-progress.json")
}

func (s *server) handleProgress(w http.ResponseWriter, r *http.Request) {
	p := readProgress(jsonPath(s))
	if p == nil {
		p = &progress{
			Percent: 100, Stage: "就绪", Message: "CUPS 与打印中心已安装完成。",
			UpdatedAt: time.Now().Format(time.RFC3339), Done: true,
			Lines: []string{"安装进度记录不可用，应用运行正常。"},
		}
	}
	writeJSON(w, http.StatusOK, p)
}
