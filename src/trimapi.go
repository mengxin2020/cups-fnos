package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fnOS 开放 API：通过 unix socket 实时查询用户授权目录，无需重启应用。
// 需在 config/resource 声明 api-scope: trim.file.userAccess。

const trimAPISocket = "/var/run/trim_open_gateway_apiscope.socket"

// requestUID 从统一网关注入的请求头取当前 fnOS 用户 ID
func requestUID(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get("X-Trim-Userid"))
}

type trimFoldersEntry struct {
	roots  []string
	expiry time.Time
}

var trimFoldersCache = struct {
	sync.Mutex
	m map[string]trimFoldersEntry
}{m: map[string]trimFoldersEntry{}}

func trimAPIRequest(req string, data any) (json.RawMessage, error) {
	token := strings.TrimSpace(os.Getenv("TRIM_API_TOKEN"))
	appName := strings.TrimSpace(os.Getenv("TRIM_APPNAME"))
	if token == "" || appName == "" {
		return nil, fmt.Errorf("缺少开放 API 凭据")
	}
	rid := make([]byte, 8)
	_, _ = rand.Read(rid)
	body, err := json.Marshal(map[string]any{
		"reqId":   hex.EncodeToString(rid),
		"req":     req,
		"appName": appName,
		"data":    data,
	})
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", trimAPISocket)
			},
		},
		Timeout: 10 * time.Second,
	}
	resp, err := client.Post("http://trimapp/api/v1/trimapp", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.Code != 0 {
		return nil, fmt.Errorf("开放 API 返回错误 %d: %s", out.Code, out.Msg)
	}
	return out.Data, nil
}

// parseTrimFolders 兼容多种返回结构：["/path",...] / [{"path":"..."}] / {"folders":[...]}
func parseTrimFolders(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var roots []string
	appendPath := func(v any) {
		switch t := v.(type) {
		case string:
			if t = strings.TrimSpace(t); t != "" {
				roots = append(roots, filepath.Clean(t))
			}
		case map[string]any:
			if p, ok := t["path"].(string); ok && strings.TrimSpace(p) != "" {
				roots = append(roots, filepath.Clean(p))
			}
		}
	}
	var list []any
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, v := range list {
			appendPath(v)
		}
		return roots
	}
	var wrapper map[string]any
	if err := json.Unmarshal(raw, &wrapper); err == nil {
		for _, key := range []string{"folders", "paths", "list", "data"} {
			if inner, ok := wrapper[key].([]any); ok {
				for _, v := range inner {
					appendPath(v)
				}
				return roots
			}
		}
		if p, ok := wrapper["path"].(string); ok && p != "" {
			roots = append(roots, filepath.Clean(p))
		}
	}
	return roots
}

// trimUserAccessibleFolders 实时查询用户授权目录，结果缓存 15 秒；失败返回空
func trimUserAccessibleFolders(uid string) []string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return nil
	}
	trimFoldersCache.Lock()
	if e, ok := trimFoldersCache.m[uid]; ok && time.Now().Before(e.expiry) {
		trimFoldersCache.Unlock()
		return e.roots
	}
	trimFoldersCache.Unlock()

	var data json.RawMessage
	var err error
	if n, convErr := strconv.Atoi(uid); convErr == nil {
		data, err = trimAPIRequest("trim.file.getUserAccessibleFolders", map[string]any{"uid": n})
	} else {
		data, err = trimAPIRequest("trim.file.getUserAccessibleFolders", map[string]any{"uid": uid})
	}
	if err != nil {
		return nil
	}
	roots := parseTrimFolders(data)
	trimFoldersCache.Lock()
	// 防止 uid 无限增长（伪造/枚举请求）
	if len(trimFoldersCache.m) > 256 {
		trimFoldersCache.m = map[string]trimFoldersEntry{}
	}
	trimFoldersCache.m[uid] = trimFoldersEntry{roots: roots, expiry: time.Now().Add(15 * time.Second)}
	trimFoldersCache.Unlock()
	return roots
}

// rootsFor 计算本次请求可浏览的根目录。
// 仅当请求来自 fnOS 网关 Unix socket 时才信任网关注入的 X-Trim-Userid，
// 直连 TCP 端口的请求可伪造该头，一律回退到环境变量授权目录。
func (s *server) rootsFor(r *http.Request) []string {
	if _, ok := r.Context().Value(gatewayCtxKey{}).(bool); ok {
		if roots := trimUserAccessibleFolders(requestUID(r)); len(roots) > 0 {
			return roots
		}
	}
	return nasRoots()
}
