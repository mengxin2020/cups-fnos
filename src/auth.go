package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie  = "cupsprint_session"
	sessionMaxAge  = 7 * 24 * time.Hour
	sessionLimit   = 1024          // 会话数量上限，防止内存无限增长
	pbkdf2Iter     = 120000
	pbkdf2KeyLen   = 32
	passwordStaging = "admin.password" // 安装脚本写入的明文中转文件，首次启动哈希后删除
	authFile        = "auth.json"      // 哈希后的密码存储
)

// loginGate 全局登录互斥：同一时刻只允许一个密码验证在执行，
// 使失败延迟真正生效，防止并发请求绕过 600ms 防爆破延迟
var loginGate = make(chan struct{}, 1)

// authStore 保存密码哈希与登录会话。hash 为空表示未启用鉴权（保持旧行为）。
type authStore struct {
	mu       sync.Mutex
	hash     string
	sessions map[string]time.Time
}

func hashPassword(pw string) string {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return ""
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, pbkdf2Iter, pbkdf2KeyLen)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", pbkdf2Iter, hex.EncodeToString(salt), hex.EncodeToString(key))
}

func verifyPassword(stored, pw string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	var iter int
	if _, err := fmt.Sscanf(parts[1], "%d", &iter); err != nil || iter < 1 {
		return false
	}
	salt, err1 := hex.DecodeString(parts[2])
	want, err2 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil {
		return false
	}
	key, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(key, want) == 1
}

// loadAuthStore 初始化鉴权：
//  1. 若数据目录存在 admin.password（安装/配置向导设置的新密码），哈希后保存并删除明文；
//  2. 否则读取已有的 auth.json（升级/重启场景，保持原密码）；
//  3. 两者都不存在则不启用鉴权。
func loadAuthStore(dataDir string) *authStore {
	a := &authStore{sessions: map[string]time.Time{}}
	staging := filepath.Join(dataDir, passwordStaging)
	if data, err := os.ReadFile(staging); err == nil {
		pw := strings.TrimSpace(string(data))
		if pw != "" {
			if h := hashPassword(pw); h != "" {
				// 先持久化哈希，成功后才删除明文中转文件；
				// 写盘失败时保留 staging，重启后可重试，避免鉴权静默失效
				if err := a.persistWith(dataDir, h); err != nil {
					log.Printf("保存密码哈希失败（保留明文中转文件，重启后重试）：%v", err)
				} else {
					_ = os.Remove(staging)
					log.Printf("已启用访问密码鉴权（来自安装/配置向导）")
				}
				a.hash = h
			}
		} else {
			_ = os.Remove(staging) // 空内容直接清掉
		}
		return a
	}
	if data, err := os.ReadFile(filepath.Join(dataDir, authFile)); err == nil {
		var stored struct {
			Hash string `json:"hash"`
		}
		if json.Unmarshal(data, &stored) == nil && stored.Hash != "" {
			a.hash = stored.Hash
			log.Printf("访问密码鉴权已启用（读取已有配置）")
		}
	}
	return a
}

func (a *authStore) persist(dataDir string) error {
	return a.persistWith(dataDir, a.hash)
}

// persistWith 将指定哈希原子写入 auth.json；调用方负责在成功后再更新内存
func (a *authStore) persistWith(dataDir, hash string) error {
	data, _ := json.Marshal(map[string]string{"hash": hash, "updatedAt": time.Now().Format(time.RFC3339)})
	tmp := filepath.Join(dataDir, authFile+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, authFile))
}

// isPublicPath 无需登录即可访问的路径（登录页自身与其接口）
func (a *authStore) isPublicPath(p string) bool {
	switch p {
	case "/login", "/api/login", "/api/auth":
		return true
	}
	return false
}

// loginRedirectURL 依据剥前缀前的原始请求路径计算登录页地址：
// 经 fnOS 网关（/app/cups-print）访问时必须保留前缀，否则相对路径
// "login" 会被浏览器解析到站点根 /login，打开 fnOS 系统登录页
func loginRedirectURL(r *http.Request) string {
	if orig, ok := r.Context().Value(originalPathKey{}).(string); ok && strings.HasPrefix(orig, gatewayPrefix) {
		return gatewayPrefix + "/login"
	}
	return "/login"
}

func (a *authStore) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		disabled := a.hash == ""
		a.mu.Unlock()
		if disabled || a.isPublicPath(r.URL.Path) || a.valid(r) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "未登录或会话已过期"})
			return
		}
		http.Redirect(w, r, loginRedirectURL(r), http.StatusFound)
	})
}

func (a *authStore) valid(r *http.Request) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	exp, ok := a.sessions[c.Value]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(a.sessions, c.Value)
		return false
	}
	return true
}

func (a *authStore) newSession() string {
	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		return ""
	}
	s := hex.EncodeToString(tok)
	now := time.Now()
	a.mu.Lock()
	// 顺带清理过期会话
	for k, v := range a.sessions {
		if now.After(v) {
			delete(a.sessions, k)
		}
	}
	// 会话数量超限时删除最早过期的会话，防止内存无限增长
	if len(a.sessions) >= sessionLimit {
		oldestK, oldestV := "", time.Time{}
		for k, v := range a.sessions {
			if oldestV.IsZero() || v.Before(oldestV) {
				oldestK, oldestV = k, v
			}
		}
		if oldestK != "" {
			delete(a.sessions, oldestK)
		}
	}
	a.sessions[s] = now.Add(sessionMaxAge)
	a.mu.Unlock()
	return s
}

func (a *authStore) dropSession(token string) {
	a.mu.Lock()
	delete(a.sessions, token)
	a.mu.Unlock()
}

func (s *server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	s.auth.mu.Lock()
	disabled := s.auth.hash == ""
	s.auth.mu.Unlock()
	authed := disabled || s.auth.valid(r)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "required": !disabled, "authenticated": authed})
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	s.auth.mu.Lock()
	hash := s.auth.hash
	s.auth.mu.Unlock()
	if hash == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "required": false})
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := jsonDecode(r, &req); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("请求格式错误"))
		return
	}
	// 全局互斥验证：确保失败延迟无法被并发绕过
	loginGate <- struct{}{}
	ok := verifyPassword(hash, req.Password)
	<-loginGate
	if !ok {
		// 简单防爆破：失败固定延迟（配合 loginGate 串行化后真正生效）
		time.Sleep(600 * time.Millisecond)
		fail(w, http.StatusUnauthorized, fmt.Errorf("密码错误"))
		return
	}
	token := s.auth.newSession()
	if token == "" {
		fail(w, http.StatusInternalServerError, fmt.Errorf("生成会话失败"))
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(sessionMaxAge.Seconds()), Secure: r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
		s.auth.dropSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, MaxAge: -1, Secure: r.TLS != nil,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleChangePassword 网页修改访问密码：验证原密码，写入新哈希，并使其他会话全部失效
func (s *server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OldPassword string `json:"oldPassword"`
		NewPassword string `json:"newPassword"`
	}
	if err := jsonDecode(r, &req); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("请求格式错误"))
		return
	}
	s.auth.mu.Lock()
	hash := s.auth.hash
	s.auth.mu.Unlock()
	if hash == "" {
		fail(w, http.StatusBadRequest, fmt.Errorf("当前未启用密码鉴权"))
		return
	}
	// 与登录共用全局互斥：防止持有效会话并发爆破真实密码
	loginGate <- struct{}{}
	ok := verifyPassword(hash, req.OldPassword)
	<-loginGate
	if !ok {
		time.Sleep(400 * time.Millisecond)
		fail(w, http.StatusUnauthorized, fmt.Errorf("原密码错误"))
		return
	}
	np := strings.TrimSpace(req.NewPassword)
	if len(np) < 6 {
		fail(w, http.StatusBadRequest, fmt.Errorf("新密码至少 6 位"))
		return
	}
	newHash := hashPassword(np)
	if newHash == "" {
		fail(w, http.StatusInternalServerError, fmt.Errorf("生成密码哈希失败"))
		return
	}
	curToken := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		curToken = c.Value
	}
	// 先落盘成功再更新内存，避免"写盘失败但内存已换新密码"的不一致状态
	if err := s.auth.persistWith(s.cfg.dataDir, newHash); err != nil {
		fail(w, http.StatusInternalServerError, fmt.Errorf("保存新密码失败：%v", err))
		return
	}
	s.auth.mu.Lock()
	s.auth.hash = newHash
	// 其他会话全部失效，当前会话保持登录
	for k := range s.auth.sessions {
		if k != curToken {
			delete(s.auth.sessions, k)
		}
	}
	s.auth.mu.Unlock()
	log.Printf("访问密码已修改")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(webFS, "web/login.html")
	if err != nil {
		http.Error(w, "login page missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
