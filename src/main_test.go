package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestValidatePrinterName(t *testing.T) {
	valid := []string{"HP_LaserJet", "pdf", "a.b-c_1", strings.Repeat("a", 128)}
	for _, n := range valid {
		if err := validatePrinterName(n); err != nil {
			t.Errorf("valid name %q rejected: %v", n, err)
		}
	}
	invalid := []string{"", "1printer", "a b", "a/b", "../etc", strings.Repeat("a", 129)}
	for _, n := range invalid {
		if err := validatePrinterName(n); err == nil {
			t.Errorf("invalid name %q accepted", n)
		}
	}
}

func TestSafeZipTarget(t *testing.T) {
	dest := t.TempDir()
	good, err := safeZipTarget(dest, "pkg/x86_64/driver.deb")
	if err != nil || !strings.HasSuffix(good, "driver.deb") {
		t.Fatalf("normal path failed: %q %v", good, err)
	}
	bad := []string{"../evil", "../../etc/passwd", "/etc/passwd", `\etc\passwd`, `..\evil`, "a/../../b"}
	for _, name := range bad {
		if _, err := safeZipTarget(dest, name); err == nil {
			t.Errorf("unsafe path %q accepted", name)
		}
	}
}

func TestIsOtherArchDeb(t *testing.T) {
	if runtime.GOARCH == "amd64" {
		if !isOtherArchDeb("driver_arm64.deb") || isOtherArchDeb("driver_amd64.deb") {
			t.Error("amd64 arch filter wrong")
		}
	}
	if runtime.GOARCH == "arm64" {
		if !isOtherArchDeb("driver_amd64.deb") || isOtherArchDeb("driver_arm64.deb") {
			t.Error("arm64 arch filter wrong")
		}
	}
}

func TestSplitIPPValues(t *testing.T) {
	got := splitIPPValues(`"Black", "Cyan" , 50`)
	want := []string{"Black", "Cyan", "50"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

func TestSplitIPPValuesWithTypePrefix(t *testing.T) {
	got := splitIPPValues(`"(nameWithoutLanguage) = Black Cartridge", "(keyword) = toner"`)
	want := []string{"Black Cartridge", "toner"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

// 回归测试：引号内含逗号的耗材名不应被拆分错位
func TestSplitIPPValuesQuotedComma(t *testing.T) {
	got := splitIPPValues(`"Toner, Black", "Cyan", 50`)
	want := []string{"Toner, Black", "Cyan", "50"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

func TestDefaultPrintColor(t *testing.T) {
	for _, tc := range []struct{ in, want string }{{"", "mono"}, {"mono", "mono"}, {"color", "color"}, {"COLOR", "color"}, {"bad", "mono"}} {
		if got := defaultPrintColor(tc.in); got != tc.want {
			t.Errorf("defaultPrintColor(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUniqueStamp(t *testing.T) {
	seen := map[string]bool{}
	re := regexp.MustCompile(`^[0-9]{8}-[0-9]{6}\.[0-9]{3}-[0-9a-f]{8}$`)
	for i := 0; i < 1000; i++ {
		s := uniqueStamp()
		if !re.MatchString(s) {
			t.Fatalf("bad stamp format: %s", s)
		}
		if seen[s] {
			t.Fatalf("duplicate stamp: %s", s)
		}
		seen[s] = true
	}
}

func TestBuildTextPDF(t *testing.T) {
	pdf := buildTextPDF("hello\nworld", 595, 842, ".txt")
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) {
		t.Error("missing PDF header")
	}
	if !bytes.Contains(pdf, []byte("xref")) || !bytes.HasSuffix(bytes.TrimSpace(pdf), []byte("%%EOF")) {
		t.Error("invalid PDF trailer")
	}
	if !bytes.Contains(pdf, []byte("hello")) {
		t.Error("text content missing")
	}
}

// 回归测试：换行符不得被控制字符清理误删（1.0.3 曾把多行文本合并成一行）
func TestBuildTextPDFMultiline(t *testing.T) {
	pdf := buildTextPDF("line1\nline2\nline3", 595, 842, ".txt")
	for _, line := range []string{"(line1) Tj", "(line2) Tj", "(line3) Tj"} {
		if !bytes.Contains(pdf, []byte(line)) {
			t.Errorf("multiline content missing %q; newline may have been stripped", line)
		}
	}
	if bytes.Contains(pdf, []byte("(line1line2)")) {
		t.Error("lines were merged; newline was stripped")
	}
}

func TestParseIPPLevel(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{{"50", 50, true}, {"0x32", 50, true}, {"abc", 0, false}} {
		got, ok := parseIPPLevel(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseIPPLevel(%q) = %d,%v; want %d,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestJPEGComponents(t *testing.T) {
	gray := image.NewGray(image.Rect(0, 0, 4, 4))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, gray, nil); err != nil {
		t.Fatal(err)
	}
	if n := jpegComponents(buf.Bytes()); n != 1 {
		t.Errorf("gray JPEG components = %d, want 1", n)
	}
	rgb := image.NewRGBA(image.Rect(0, 0, 4, 4))
	buf.Reset()
	if err := jpeg.Encode(&buf, rgb, nil); err != nil {
		t.Fatal(err)
	}
	if n := jpegComponents(buf.Bytes()); n != 3 {
		t.Errorf("RGB JPEG components = %d, want 3", n)
	}
}

func TestBuildJPEGPDF(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	pdf, err := buildJPEGPDF(buf.Bytes(), 8, 8, 595, 842)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4")) || !bytes.Contains(pdf, []byte("/DCTDecode")) {
		t.Error("invalid JPEG PDF")
	}
}

func TestBeginDriverTaskAtomic(t *testing.T) {
	driverTaskMu.Lock()
	old := driverTaskNow
	driverTaskNow = nil
	driverTaskMu.Unlock()
	defer func() {
		driverTaskMu.Lock()
		driverTaskNow = old
		driverTaskMu.Unlock()
	}()

	first := &driverTask{Name: "first", Running: true, Lines: []string{}}
	if !beginDriverTask(first) {
		t.Fatal("first task should be accepted")
	}
	second := &driverTask{Name: "second", Running: true, Lines: []string{}}
	if beginDriverTask(second) {
		t.Fatal("second task should be rejected while first is running")
	}
	finishDriverTask(first, "")
	if !beginDriverTask(second) {
		t.Fatal("second task should be accepted after first finished")
	}
	if got := currentDriverTask(); got == nil || got.Name != "second" {
		t.Fatalf("unexpected current task: %+v", got)
	}
	finishDriverTask(second, "")
}

func TestProgressReadAndFallback(t *testing.T) {
	dir := t.TempDir()
	p := progress{Percent: 42, Stage: "安装中", UpdatedAt: time.Now().Format(time.RFC3339)}
	path := filepath.Join(dir, "install-progress.json")
	if data, err := json.Marshal(p); err == nil {
		_ = os.WriteFile(path, data, 0o644)
	}
	got := readProgress(path)
	if got == nil || got.Percent != 42 {
		t.Fatalf("progress read failed: %+v", got)
	}
}

func TestPasswordHashRoundTrip(t *testing.T) {
	h := hashPassword("secret123")
	if h == "" {
		t.Fatal("hash is empty")
	}
	if !verifyPassword(h, "secret123") {
		t.Error("correct password rejected")
	}
	if verifyPassword(h, "wrong") || verifyPassword(h, "") {
		t.Error("wrong password accepted")
	}
	if verifyPassword("garbage", "secret123") {
		t.Error("malformed hash accepted")
	}
}

func TestAuthPublicPaths(t *testing.T) {
	a := &authStore{hash: "x", sessions: map[string]time.Time{}}
	for _, p := range []string{"/login", "/api/login", "/api/auth"} {
		if !a.isPublicPath(p) {
			t.Errorf("%s should be public", p)
		}
	}
	for _, p := range []string{"/", "/api/print", "/api/history", "/app.css", "/index.html"} {
		if a.isPublicPath(p) {
			t.Errorf("%s should be protected", p)
		}
	}
}

// 回归测试：安装向导写入 admin.password 明文中转后，首次启动应哈希保存并删除明文
func TestLoadAuthStoreFromStaging(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "admin.password"), []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := loadAuthStore(dir)
	if a.hash == "" {
		t.Fatal("hash not set from staging file")
	}
	if !verifyPassword(a.hash, "hunter2") {
		t.Error("password does not verify")
	}
	if _, err := os.Stat(filepath.Join(dir, "admin.password")); !os.IsNotExist(err) {
		t.Error("staging plaintext file not removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "auth.json")); err != nil {
		t.Error("auth.json not persisted")
	}
	// 重启场景：无 staging 文件，读 auth.json
	b := loadAuthStore(dir)
	if b.hash != a.hash {
		t.Error("hash not reloaded from auth.json")
	}
	// 无任何配置：不启用鉴权
	c := loadAuthStore(t.TempDir())
	if c.hash != "" {
		t.Error("auth should be disabled without config")
	}
}

// 回归测试：会话数量达到上限后仍可创建新会话（最旧会话被淘汰）
func TestSessionLimit(t *testing.T) {
	a := &authStore{sessions: map[string]time.Time{}}
	for i := 0; i < sessionLimit+10; i++ {
		if a.newSession() == "" {
			t.Fatal("newSession returned empty token")
		}
	}
	a.mu.Lock()
	n := len(a.sessions)
	a.mu.Unlock()
	if n > sessionLimit {
		t.Errorf("sessions overflow: %d > %d", n, sessionLimit)
	}
}

// 回归测试：清空历史（cleanUploads(0,false)）不得删除驱动包；定时清理（true）应删除
func TestCleanUploadsDriversFlag(t *testing.T) {
	s := &server{cfg: config{uploadDir: filepath.Join(t.TempDir(), "uploads")}}
	if err := os.MkdirAll(filepath.Join(s.cfg.uploadDir, "drivers"), 0o755); err != nil {
		t.Fatal(err)
	}
	drv := filepath.Join(s.cfg.uploadDir, "drivers", "hp.deb")
	if err := os.WriteFile(drv, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := s.cleanUploads(0, false); n != 0 {
		t.Errorf("clear-history removed %d files, want 0 (drivers kept)", n)
	}
	if _, err := os.Stat(drv); err != nil {
		t.Error("driver package was removed by clear-history")
	}
	if n := s.cleanUploads(0, true); n < 1 {
		t.Error("timed cleanup should remove driver files")
	}
	if _, err := os.Stat(drv); !os.IsNotExist(err) {
		t.Error("driver package not removed by timed cleanup")
	}
	// 递归清理：zip-* 临时子目录应被清空并删除
	if err := os.MkdirAll(filepath.Join(s.cfg.uploadDir, "drivers", "zip-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.cfg.uploadDir, "drivers", "zip-1", "a.deb"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := s.cleanUploads(0, true); n < 2 {
		t.Errorf("recursive cleanup removed %d, want >=2 (file + empty dir)", n)
	}
	if _, err := os.Stat(filepath.Join(s.cfg.uploadDir, "drivers", "zip-1")); !os.IsNotExist(err) {
		t.Error("empty zip-* subdirectory not removed")
	}
}

// 回归测试：经网关（/app/cups-print）未登录访问时，登录页 302 必须保留网关前缀，
// 否则浏览器会跳到站点根 /login（即 fnOS 系统登录页）；直连端口访问则为 /login
func TestLoginRedirectURL(t *testing.T) {
	// 网关路径：原始路径带前缀
	req := httptest.NewRequest("GET", "/app/cups-print/", nil)
	ctx := context.WithValue(req.Context(), originalPathKey{}, "/app/cups-print/")
	got := loginRedirectURL(req.WithContext(ctx))
	if got != "/app/cups-print/login" {
		t.Errorf("gateway redirect = %q, want /app/cups-print/login", got)
	}
	// 网关子路径同样保留前缀
	ctx = context.WithValue(req.Context(), originalPathKey{}, "/app/cups-print/settings")
	if got = loginRedirectURL(req.WithContext(ctx)); got != "/app/cups-print/login" {
		t.Errorf("gateway subpath redirect = %q, want /app/cups-print/login", got)
	}
	// 直连端口：无 context 值或原始路径无前缀
	req2 := httptest.NewRequest("GET", "/", nil)
	if got = loginRedirectURL(req2); got != "/login" {
		t.Errorf("direct redirect = %q, want /login", got)
	}
	// 集成验证：带 context 的未登录请求，302 Location 应为带前缀地址
	a := &authStore{sessions: map[string]time.Time{}, hash: "x"}
	rr := httptest.NewRecorder()
	a.requireAuth(http.NotFoundHandler()).ServeHTTP(rr, req.WithContext(ctx))
	if loc := rr.Header().Get("Location"); loc != "/app/cups-print/login" {
		t.Errorf("302 Location = %q, want /app/cups-print/login", loc)
	}
}
