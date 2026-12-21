package main

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type driverItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Package   string `json:"package"`
	Desc      string `json:"desc"`
	Installed bool   `json:"installed"`
	Custom    bool   `json:"custom,omitempty"`
}

// 精简驱动目录：只保留常用 apt 驱动，避免预装大量无关驱动
var driverCatalog = []driverItem{
	{ID: "hpijs", Name: "HP 通用驱动", Package: "printer-driver-hpijs", Desc: "适用于多数 HP LaserJet / Deskjet 打印机"},
	{ID: "escpr", Name: "爱普生 ESC/P-R", Package: "printer-driver-escpr", Desc: "适用于 Epson 喷墨打印机"},
	{ID: "escpr2", Name: "爱普生 ESC/P-R 2", Package: "printer-driver-escpr2", Desc: "适用于较新的 Epson 机型"},
	{ID: "gutenprint", Name: "Gutenprint 通用驱动", Package: "printer-driver-gutenprint", Desc: "覆盖大量 Epson / Canon / HP 老机型"},
	{ID: "foo2zjs", Name: "foo2zjs 固件与驱动", Package: "printer-driver-foo2zjs", Desc: "适用于部分 HP / Samsung / Xerox 激光机"},
	{ID: "brlaser", Name: "Brother 激光驱动", Package: "printer-driver-brlaser", Desc: "适用于多数 Brother 激光打印机"},
	{ID: "splix", Name: "Samsung 激光驱动", Package: "printer-driver-splix", Desc: "适用于部分 Samsung/Xerox 机型"},
	{ID: "hplip", Name: "HP 完整驱动套件", Package: "hplip", Desc: "包含 HP 多功能一体机支持"},
	{ID: "cups-pdf", Name: "PDF 虚拟打印机", Package: "printer-driver-cups-pdf", Desc: "将任意文档打印为 PDF 文件"},
	{ID: "openprinting-ppds", Name: "OpenPrinting PPD 库", Package: "openprinting-ppds", Desc: "大量机型的 PPD 描述文件"},
	{ID: "foomatic", Name: "Foomatic PPD 数据库", Package: "foomatic-db-compressed-ppds", Desc: "通用 PPD 数据库"},
	{ID: "all", Name: "全部通用驱动", Package: "printer-driver-all", Desc: "一次性安装 Debian 提供的全部通用驱动"},
}

var allowedDriverPackages = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range driverCatalog {
		m[d.Package] = true
	}
	return m
}()

type driverTask struct {
	Package   string   `json:"package"`
	Name      string   `json:"name"`
	Percent   int      `json:"percent"`
	Stage     string   `json:"stage"`
	Message   string   `json:"message"`
	Running   bool     `json:"running"`
	Done      bool     `json:"done"`
	Error     string   `json:"error,omitempty"`
	Lines     []string `json:"lines"`
	UpdatedAt string   `json:"updatedAt"`
}

var (
	driverTaskMu sync.Mutex
	driverTaskNow *driverTask
)

func driverInstalled(pkg string) bool {
	out, err := runCmd(8*time.Second, "dpkg-query", "-W", "-f=${Status}", pkg)
	if err != nil {
		return false
	}
	return strings.Contains(out, "install ok installed")
}

func installedPrintDriverItems() []driverItem {
	out, err := runCmd(10*time.Second, "dpkg-query", "-W", "-f=${binary:Package}|${Status}|${binary:Summary}\n")
	if err != nil {
		return []driverItem{}
	}
	items := []driverItem{}
	seen := map[string]bool{}
	for _, d := range driverCatalog {
		seen[d.Package] = true
	}
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) < 2 || strings.TrimSpace(parts[1]) != "install ok installed" {
			continue
		}
		pkg := strings.TrimSpace(parts[0])
		lower := strings.ToLower(pkg)
		if pkg == "" || seen[pkg] {
			continue
		}
		isPrintDriver := strings.HasPrefix(lower, "printer-driver-") ||
			strings.HasPrefix(lower, "hplip") || strings.HasPrefix(lower, "cups-pdf") ||
			strings.HasPrefix(lower, "openprinting-ppds") || strings.HasPrefix(lower, "foomatic-db") ||
			strings.HasPrefix(lower, "ipp-usb") || strings.Contains(lower, "pixlab") ||
			(strings.Contains(lower, "printer") && !strings.HasPrefix(lower, "system-config-printer")) ||
			strings.Contains(lower, "print-driver")
		if !isPrintDriver {
			continue
		}
		seen[pkg] = true
		name := pkg
		if strings.Contains(lower, "pixlab") {
			name = "华为 PixLab 系列驱动"
		}
		desc := "已安装的打印驱动"
		if len(parts) > 2 && strings.TrimSpace(parts[2]) != "" {
			desc = strings.TrimSpace(parts[2])
		}
		items = append(items, driverItem{
			ID: "custom-" + pkg, Name: name, Package: pkg, Desc: desc, Installed: true, Custom: true,
		})
	}
	return items
}

func (s *server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	list := make([]driverItem, len(driverCatalog))
	copy(list, driverCatalog)
	for i := range list {
		list[i].Installed = driverInstalled(list[i].Package)
	}
	list = append(list, installedPrintDriverItems()...)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "drivers": list})
}

func setDriverTask(t *driverTask) {
	driverTaskMu.Lock()
	cp := *t
	cp.Lines = append([]string{}, t.Lines...)
	driverTaskNow = &cp
	driverTaskMu.Unlock()
}

// beginDriverTask 原子地占用安装任务槽，避免并发请求同时启动两个 apt 安装。
func beginDriverTask(t *driverTask) bool {
	driverTaskMu.Lock()
	defer driverTaskMu.Unlock()
	if driverTaskNow != nil && driverTaskNow.Running {
		return false
	}
	cp := *t
	cp.Lines = append([]string{}, t.Lines...)
	driverTaskNow = &cp
	return true
}

func currentDriverTask() *driverTask {
	driverTaskMu.Lock()
	defer driverTaskMu.Unlock()
	if driverTaskNow == nil {
		return nil
	}
	cp := *driverTaskNow
	cp.Lines = append([]string{}, driverTaskNow.Lines...)
	return &cp
}

func (s *server) handleDriverInstall(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Package string `json:"package"`
	}
	if err := jsonDecode(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if !allowedDriverPackages[req.Package] {
		fail(w, http.StatusBadRequest, fmt.Errorf("驱动包不在允许列表中"))
		return
	}
	name := req.Package
	for _, d := range driverCatalog {
		if d.Package == req.Package {
			name = d.Name
			break
		}
	}
	t := &driverTask{
		Package: req.Package, Name: name, Percent: 3, Stage: "准备中",
		Message: "正在启动 apt 安装…", Running: true,
		Lines: []string{}, UpdatedAt: time.Now().Format(time.RFC3339),
	}
	if !beginDriverTask(t) {
		fail(w, http.StatusConflict, fmt.Errorf("已有驱动安装任务正在执行，请等待完成"))
		return
	}
	go runDriverCommand(t, "package", t.Package)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "驱动安装已开始"})
}

func (s *server) handleDriverUpload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 200<<20)
	if err := r.ParseMultipartForm(64<<20); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("上传失败或文件过大（上限 200MB）: %v", err))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("没有收到驱动文件: %v", err))
		return
	}
	defer file.Close()
	name := header.Filename
	lower := strings.ToLower(name)
	action := ""
	switch {
	case strings.HasSuffix(lower, ".deb"):
		action = "deb"
	case strings.HasSuffix(lower, ".ppd") || strings.HasSuffix(lower, ".ppd.gz"):
		action = "ppd"
	case strings.HasSuffix(lower, ".zip"):
		action = "zip"
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("仅支持 .ppd / .ppd.gz / .deb / .zip 驱动文件"))
		return
	}
	dir := filepath.Join(s.cfg.dataDir, "uploads", "drivers")
	if err := os.MkdirAll(dir, 0o775); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	safe := regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(filepath.Base(name), "_")
	path := filepath.Join(dir, time.Now().Format("20060102-150405.000")+"-"+safe)
	out, err := os.Create(path)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if _, err := io.Copy(out, io.LimitReader(file, 200<<20)); err != nil {
		out.Close()
		fail(w, http.StatusInternalServerError, err)
		return
	}
	out.Close()

	t := &driverTask{
		Package: name, Name: name, Percent: 5, Stage: "准备中",
		Message: "驱动文件已上传，正在安装…", Running: true,
		Lines: []string{"已保存: " + path}, UpdatedAt: time.Now().Format(time.RFC3339),
	}
	if !beginDriverTask(t) {
		_ = os.Remove(path)
		fail(w, http.StatusConflict, fmt.Errorf("已有驱动安装任务正在执行，请等待完成"))
		return
	}
	if action == "zip" {
		go runDriverZip(t, path, dir)
	} else {
		go runDriverCommand(t, action, path)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "驱动文件已上传，开始安装"})
}

func (s *server) handleDriverTask(w http.ResponseWriter, r *http.Request) {
	t := currentDriverTask()
	if t == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "task": t})
}

func finishDriverTask(t *driverTask, errText string) {
	t.Running = false
	t.Done = errText == ""
	t.Error = errText
	t.Percent = 100
	t.Stage = "完成"
	t.Message = "驱动安装完成"
	if errText != "" {
		t.Percent = 0
		t.Stage = "失败"
		t.Message = errText
	}
	t.UpdatedAt = time.Now().Format(time.RFC3339)
	setDriverTask(t)
}

func runDriverCommandOnce(t *driverTask, action, arg string, finish bool) error {
	update := func(pct int, stage, msg string) {
		t.Percent, t.Stage, t.Message = pct, stage, msg
		t.UpdatedAt = time.Now().Format(time.RFC3339)
		setDriverTask(t)
	}
	handleLine := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		t.Lines = append(t.Lines, line)
		if len(t.Lines) > 40 {
			t.Lines = t.Lines[len(t.Lines)-40:]
		}
		if m := pmstatusRe.FindStringSubmatch(line); len(m) > 2 {
			pct, _ := strconv.Atoi(m[1])
			update(10+pct*85/100, "安装驱动", "正在安装 "+t.Name+"（"+strconv.Itoa(pct)+"%）…")
		} else if strings.HasPrefix(line, "Setting up ") || strings.HasPrefix(line, "Unpacking ") || strings.HasPrefix(line, "PPD 已安装") {
			update(t.Percent, "安装驱动", line)
		}
		setDriverTask(t)
	}

	helper := env("DRIVER_HELPER", filepath.Join(env("TRIM_APPDEST", "."), "bin", "driver-helper"))
	if _, err := os.Stat(helper); err != nil {
		e := fmt.Errorf("未找到驱动安装助手：%s", helper)
		if finish { finishDriverTask(t, e.Error()) }
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sudo", "-n", helper, action, arg)
	setDriverProcessGroup(cmd)

	// 直接写日志文件，避免 apt/dpkg 触发的子进程继承 stdout 管道导致 Wait 永久阻塞
	logFile, err := os.CreateTemp("", "cups-driver-*.log")
	if err != nil {
		e := fmt.Errorf("创建驱动日志失败：%w", err)
		if finish { finishDriverTask(t, e.Error()) }
		return e
	}
	defer os.Remove(logFile.Name())
	defer logFile.Close()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		e := fmt.Errorf("无法调用 sudo，请确认系统已安装 sudo 且已授权应用用户：%w", err)
		if finish { finishDriverTask(t, e.Error()) }
		return e
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	offset := int64(0)
	readNew := func() {
		data, err := os.ReadFile(logFile.Name())
		if err != nil || int64(len(data)) <= offset { return }
		chunk := data[offset:]
		end := bytes.LastIndexByte(chunk, '\n')
		if end < 0 { return }
		complete := chunk[:end+1]
		offset += int64(len(complete))
		for _, line := range strings.Split(strings.TrimRight(string(complete), "\n"), "\n") {
			handleLine(line)
		}
	}

	for {
		select {
		case <-ticker.C:
			readNew()
		case err := <-done:
			readNew()
			if ctx.Err() == context.DeadlineExceeded {
				// select 可能在 ctx.Done 与 done 同时就绪时先选中本分支，仍需杀掉进程组
				killDriverProcessGroup(cmd)
				e := fmt.Errorf("驱动安装超时（30 分钟），已终止安装进程")
				if finish { finishDriverTask(t, e.Error()) }
				return e
			}
			if err != nil {
				e := fmt.Errorf("安装失败：%w", err)
				if finish { finishDriverTask(t, e.Error()) }
				return e
			}
			if finish { finishDriverTask(t, "") }
			return nil
		case <-ctx.Done():
			killDriverProcessGroup(cmd)
			<-done
			readNew()
			e := fmt.Errorf("驱动安装超时（30 分钟），已终止安装进程")
			if finish { finishDriverTask(t, e.Error()) }
			return e
		}
	}
}

var pmstatusRe = regexp.MustCompile(`^pmstatus:[^:]+:([0-9]+):(.*)$`)

func runDriverCommand(t *driverTask, action, arg string) {
	_ = runDriverCommandOnce(t, action, arg, true)
}

type driverFile struct {
	action string
	path   string
	name   string
}

func safeZipTarget(dest, name string) (string, error) {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return "", fmt.Errorf("压缩包包含非法路径：%s", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || filepath.IsAbs(clean) || strings.HasPrefix(clean, string(filepath.Separator)) ||
		strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
		return "", fmt.Errorf("压缩包包含非法路径：%s", name)
	}
	target := filepath.Join(dest, clean)
	rel, err := filepath.Rel(dest, target)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("压缩包包含非法路径：%s", name)
	}
	return target, nil
}

func isOtherArchDeb(name string) bool {
	n := strings.ToLower(name)
	switch runtime.GOARCH {
	case "amd64":
		return strings.Contains(n, "arm64") || strings.Contains(n, "aarch64") || strings.Contains(n, "armhf")
	case "arm64":
		return strings.Contains(n, "amd64") || strings.Contains(n, "x86_64") || strings.Contains(n, "i386")
	default:
		return false
	}
}

func extractDriverZip(zippath, baseDir string) ([]driverFile, func(), error) {
	noCleanup := func() {}
	// 解压到应用数据目录内（uploads/drivers），driver-helper 只允许安装该目录下的文件
	dest, err := os.MkdirTemp(baseDir, "zip-")
	if err != nil { return nil, noCleanup, err }
	cleanup := func() { _ = os.RemoveAll(dest) }
	type zipEntry struct {
		path  string
		depth int
	}
	queue := []zipEntry{{path: zippath, depth: 0}}
	files := []driverFile{}
	total := uint64(0)
	for len(queue) > 0 {
		cur := queue[0].path
		depth := queue[0].depth
		queue = queue[1:]
		if depth > 5 {
			cleanup()
			return nil, noCleanup, fmt.Errorf("压缩包嵌套层级过深（上限 5 层）")
		}
		zr, err := zip.OpenReader(cur)
		if err != nil { cleanup(); return nil, noCleanup, fmt.Errorf("打开压缩包失败 %s: %w", filepath.Base(cur), err) }
		for _, f := range zr.File {
			if f.FileInfo().IsDir() { continue }
			target, err := safeZipTarget(dest, f.Name)
			if err != nil { zr.Close(); cleanup(); return nil, noCleanup, err }
			if f.UncompressedSize64 > 300<<20 || total+f.UncompressedSize64 > 800<<20 {
				zr.Close()
				cleanup()
				return nil, noCleanup, fmt.Errorf("压缩包解压后体积过大")
			}
			total += f.UncompressedSize64
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { zr.Close(); cleanup(); return nil, noCleanup, err }
			rc, err := f.Open()
			if err != nil { zr.Close(); cleanup(); return nil, noCleanup, err }
			out, err := os.Create(target)
			if err != nil { rc.Close(); zr.Close(); cleanup(); return nil, noCleanup, err }
			_, err = io.Copy(out, io.LimitReader(rc, 300<<20))
			out.Close()
			rc.Close()
			if err != nil { zr.Close(); cleanup(); return nil, noCleanup, err }
			lower := strings.ToLower(target)
			switch {
			case strings.HasSuffix(lower, ".deb"):
				if isOtherArchDeb(filepath.Base(target)) { continue }
				files = append(files, driverFile{action: "deb", path: target, name: filepath.Base(target)})
			case strings.HasSuffix(lower, ".ppd") || strings.HasSuffix(lower, ".ppd.gz"):
				files = append(files, driverFile{action: "ppd", path: target, name: filepath.Base(target)})
			case strings.HasSuffix(lower, ".zip"):
				queue = append(queue, zipEntry{path: target, depth: depth + 1})
			}
		}
		zr.Close()
	}
	arch := runtime.GOARCH
	sort.SliceStable(files, func(i, j int) bool {
		iMatch := strings.Contains(strings.ToLower(files[i].name), arch) || (arch == "amd64" && strings.Contains(files[i].name, "x86_64"))
		jMatch := strings.Contains(strings.ToLower(files[j].name), arch) || (arch == "amd64" && strings.Contains(files[j].name, "x86_64"))
		if iMatch != jMatch { return iMatch }
		return files[i].action == "deb" && files[j].action != "deb"
	})
	return files, cleanup, nil
}

func runDriverZip(t *driverTask, path, baseDir string) {
	files, cleanup, err := extractDriverZip(path, baseDir)
	if err != nil {
		finishDriverTask(t, "解压驱动包失败："+err.Error())
		return
	}
	defer cleanup()
	if len(files) == 0 {
		finishDriverTask(t, "压缩包中未找到 .deb 或 .ppd / .ppd.gz 驱动文件")
		return
	}
	t.Lines = append(t.Lines, fmt.Sprintf("解压得到 %d 个驱动文件", len(files)))
	setDriverTask(t)
	for i, f := range files {
		t.Percent = 8 + i*85/len(files)
		t.Stage = "安装驱动"
		t.Message = "正在安装 " + f.name
		setDriverTask(t)
		if err := runDriverCommandOnce(t, f.action, f.path, false); err != nil {
			finishDriverTask(t, err.Error())
			return
		}
	}
	finishDriverTask(t, "")
}
