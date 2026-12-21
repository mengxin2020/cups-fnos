package main

import (
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

type printRecord struct {
	ID       string            `json:"id"`
	Time     string            `json:"time"`
	File     string            `json:"file"`
	Printer  string            `json:"printer"`
	Copies   int               `json:"copies"`
	JobID    string            `json:"jobID"`
	Status   string            `json:"status"`
	Preview  string            `json:"preview"`
	Bytes    int64             `json:"bytes"`
	Media    string            `json:"media"`
	PDFName  string            `json:"pdfName"`
	Options  map[string]string `json:"options"`
}

func (s *server) historyPath() string {
	return filepath.Join(s.cfg.dataDir, "print-history.json")
}

func (s *server) loadHistory() {
	data, err := os.ReadFile(s.historyPath())
	if err != nil {
		s.history = []printRecord{}
		return
	}
	var list []printRecord
	if err := json.Unmarshal(data, &list); err != nil {
		s.history = []printRecord{}
		return
	}
	s.history = list
}

func (s *server) saveHistoryLocked() {
	data, err := json.MarshalIndent(s.history, "", "  ")
	if err != nil {
		return
	}
	tmp := s.historyPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, s.historyPath())
	}
}

func (s *server) addHistory(rec printRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = append([]printRecord{rec}, s.history...)
	if len(s.history) > 500 {
		s.history = s.history[:500]
	}
	s.saveHistoryLocked()
}

func (s *server) snapshotHistory() []printRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]printRecord, len(s.history))
	copy(out, s.history)
	return out
}

func (s *server) findHistory(id string) *printRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		if s.history[i].ID == id {
			rec := s.history[i]
			return &rec
		}
	}
	return nil
}

func (s *server) handleHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "records": s.snapshotHistory()})
}

func (s *server) handleClearHistory(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.history = []printRecord{}
	s.saveHistoryLocked()
	s.mu.Unlock()
	removed := s.cleanUploads(0, false)
	log.Printf("已清空打印记录，清理上传文件 %d 个", removed)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removedFiles": removed})
}

// cleanUploads 清理上传目录：maxAge<=0 删除全部文件，
// 否则仅删除修改时间早于 maxAge 的文件，返回删除数量。
// includeDrivers=false 时跳过 drivers 子目录（驱动包不属于打印数据，
// 且清空历史时不应删除可能正在安装中的驱动文件）；定时清理传 true。
func (s *server) cleanUploads(maxAge time.Duration, includeDrivers bool) int {
	entries, err := os.ReadDir(s.cfg.uploadDir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, e := range entries {
		path := filepath.Join(s.cfg.uploadDir, e.Name())
		if e.IsDir() {
			// converted 是 convertToPDF 的输出目录，drivers 存放上传的驱动包，
			// 其中的文件（含 zip-* 临时解压子目录）同样按过期策略清理
			if e.Name() == "converted" || (includeDrivers && e.Name() == "drivers") {
				removed += s.cleanDirFiles(path, cutoff, maxAge)
			}
			continue
		}
		if maxAge > 0 {
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
		}
		if os.Remove(path) == nil {
			removed++
		}
	}
	return removed
}

// cleanDirFiles 递归清理目录下的过期文件并删除清空的子目录（不删目录本身），规则与 cleanUploads 一致
func (s *server) cleanDirFiles(dir string, cutoff time.Time, maxAge time.Duration) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if e.IsDir() {
			// 递归处理子目录（如驱动 zip 解压的临时目录），清理后若为空则一并删除
			removed += s.cleanDirFiles(path, cutoff, maxAge)
			if sub, err := os.ReadDir(path); err == nil && len(sub) == 0 {
				if os.Remove(path) == nil {
					removed++
				}
			}
			continue
		}
		if maxAge > 0 {
			info, err := e.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
		}
		if os.Remove(path) == nil {
			removed++
		}
	}
	return removed
}

type progress struct {
	Percent   int      `json:"percent"`
	Stage     string   `json:"stage"`
	Message   string   `json:"message"`
	UpdatedAt string   `json:"updatedAt"`
	Done      bool     `json:"done"`
	Error     string   `json:"error,omitempty"`
	Lines     []string `json:"lines"`
}

func readProgress(path string) *progress {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var p progress
	if err := json.Unmarshal(data, &p); err != nil {
		return nil
	}
	return &p
}

func runProgressServer(addr, varDir string) {
	path := filepath.Join(varDir, "install-progress.json")
	mux := http.NewServeMux()
	webRoot, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	mux.HandleFunc("GET /progress.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		p := readProgress(path)
		if p == nil {
			p = &progress{Percent: 0, Stage: "准备中", Message: "正在初始化安装进度…", UpdatedAt: time.Now().Format(time.RFC3339)}
		}
		_ = json.NewEncoder(w).Encode(p)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(webRoot, "progress.html")
		if err != nil {
			http.Error(w, "progress page missing", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(data)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		panic(err)
	}
}
