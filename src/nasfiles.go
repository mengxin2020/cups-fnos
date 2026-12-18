package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// nasRoots 返回允许浏览的 NAS 根目录：
// 优先使用 fnOS 注入的用户授权目录（TRIM_DATA_ACCESSIBLE_PATHS，冒号分隔），
// 其次 NAS_BROWSE_ROOTS 环境变量（逗号分隔），最后回退 /vol1。
func nasRoots() []string {
	roots := []string{}
	if accessible := strings.TrimSpace(os.Getenv("TRIM_DATA_ACCESSIBLE_PATHS")); accessible != "" {
		for _, r := range strings.Split(accessible, ":") {
			if r = strings.TrimSpace(r); r != "" {
				roots = append(roots, filepath.Clean(r))
			}
		}
	}
	if len(roots) == 0 {
		if env := strings.TrimSpace(os.Getenv("NAS_BROWSE_ROOTS")); env != "" {
			for _, r := range strings.Split(env, ",") {
				if r = strings.TrimSpace(r); r != "" {
					roots = append(roots, filepath.Clean(r))
				}
			}
		}
	}
	if len(roots) == 0 {
		roots = []string{"/vol1"}
	}
	return roots
}

// nasResolve 校验路径位于允许的根目录内（解析符号链接后再校验），返回真实绝对路径
func nasResolve(path string) (string, error) {
	return nasResolveIn(nasRoots(), path)
}

func nasResolveIn(roots []string, path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("路径为空")
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("路径不存在或不可访问")
	}
	for _, root := range roots {
		rroot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if real == rroot || strings.HasPrefix(real, rroot+string(os.PathSeparator)) {
			return real, nil
		}
	}
	return "", fmt.Errorf("路径不在允许浏览的目录内")
}

func (s *server) handleNasList(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("path"))
	roots := s.rootsFor(r)
	if q == "" {
		q = roots[0]
	}
	real, err := nasResolveIn(roots, q)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	entries, err := os.ReadDir(real)
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("无法读取目录，请在应用设置的「可访问文件」中授权文件夹后重试（%v）", err))
		return
	}
	type nasEntry struct {
		Name string `json:"name"`
		Path string `json:"path"`
		IsDir bool  `json:"isDir"`
		Size int64  `json:"size"`
	}
	list := []nasEntry{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		full := filepath.Join(real, name)
		if e.IsDir() {
			list = append(list, nasEntry{Name: name, Path: full, IsDir: true})
			continue
		}
		if !allowedExt[strings.ToLower(filepath.Ext(name))] {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, nasEntry{Name: name, Path: full, Size: info.Size()})
		}
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].IsDir != list[j].IsDir {
			return list[i].IsDir
		}
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	parent := ""
	if p := filepath.Dir(real); p != real {
		if _, err := nasResolveIn(roots, p); err == nil {
			parent = p
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": real, "parent": parent, "entries": list})
}

func (s *server) handlePrintNAS(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path        string `json:"path"`
		Printer     string `json:"printer"`
		Copies      int    `json:"copies"`
		Media       string `json:"media"`
		Sides       string `json:"sides"`
		Color       string `json:"color"`
		Orientation string `json:"orientation"`
		PageRanges  string `json:"pageRanges"`
		FitToPage   bool   `json:"fitToPage"`
	}
	if err := jsonDecode(r, &req); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("请求格式错误: %v", err))
		return
	}
	real, err := nasResolveIn(s.rootsFor(r), req.Path)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	ext := strings.ToLower(filepath.Ext(real))
	if !allowedExt[ext] {
		fail(w, http.StatusBadRequest, fmt.Errorf("不支持的文件类型 %s", ext))
		return
	}
	st, err := os.Stat(real)
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("无法读取文件，请确认已在应用设置「可访问文件」中授权（%v）", err))
		return
	}
	if st.IsDir() {
		fail(w, http.StatusBadRequest, fmt.Errorf("请选择文件而不是文件夹"))
		return
	}
	if st.Size() > 120<<20 {
		fail(w, http.StatusBadRequest, fmt.Errorf("文件超过 120MB，请先压缩或转 PDF"))
		return
	}
	printer, err := s.resolvePrinter(req.Printer)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if _, ok := mediaPoints[req.Media]; !ok {
		req.Media = "A4"
	}
	if req.Copies < 1 || req.Copies > 99 {
		req.Copies = 1
	}
	// 复制到上传目录，统一走同一套转换与提交流程
	stamp := uniqueStamp()
	local := filepath.Join(s.cfg.uploadDir, stamp+ext)
	src, err := os.Open(real)
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("无法读取文件，请确认已在应用设置「可访问文件」中授权（%v）", err))
		return
	}
	dst, err := os.Create(local)
	if err != nil {
		src.Close()
		fail(w, http.StatusInternalServerError, err)
		return
	}
	_, copyErr := io.Copy(dst, io.LimitReader(src, 120<<20))
	src.Close()
	dst.Close()
	if copyErr != nil {
		_ = os.Remove(local)
		fail(w, http.StatusInternalServerError, fmt.Errorf("读取 NAS 文件失败: %v", copyErr))
		return
	}
	opt := printOptions{
		Printer: printer, Copies: req.Copies, Media: req.Media, Sides: req.Sides,
		Color: defaultPrintColor(req.Color), Orientation: req.Orientation,
		PageRanges: req.PageRanges, FitToPage: req.FitToPage,
	}
	s.finalizePrint(w, printer, local, filepath.Base(real), st.Size(), opt)
}
