package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type printerInfo struct {
	Name      string `json:"name"`
	URI       string `json:"uri"`
	Model     string `json:"model"`
	Default   bool   `json:"default"`
	State     string `json:"state"`
	Enabled   bool   `json:"enabled"`
	Accepting bool   `json:"accepting"`
	Jobs      int    `json:"jobs"`
}

type discoveredPrinter struct {
	URI           string `json:"uri"`
	Scheme        string `json:"scheme"`
	Host          string `json:"host"`
	Name          string `json:"name"`
	Source        string `json:"source"`
	SuggestedName string `json:"suggestedName,omitempty"`
	DriverModel   string `json:"driverModel,omitempty"`
	MakeModel     string `json:"makeModel,omitempty"`
}

type supplyItem struct {
	Name  string `json:"name"`
	Level int    `json:"level"`
	Type  string `json:"type"`
}

type supplyInfo struct {
	Printer   string       `json:"printer"`
	Supported bool         `json:"supported"`
	Source    string       `json:"source"`
	Message   string       `json:"message"`
	Items     []supplyItem `json:"items"`
}

type jobInfo struct {
	ID     string `json:"id"`
	User   string `json:"user"`
	Size   string `json:"size"`
	Date   string `json:"date"`
	State  string `json:"state"`
	Raw    string `json:"raw"`
	Filter string `json:"filter"`
}

type cupsStatus struct {
	Running bool
	Version string
	Message string
}

type printOptions struct {
	Printer     string
	Copies      int
	Media       string
	Sides       string
	Color       string
	Orientation string
	PageRanges  string
	FitToPage   bool
}

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	text := strings.TrimRight(string(out), "\n")
	if err != nil {
		return text, fmt.Errorf("%s: %w: %s", name, err, text)
	}
	return text, nil
}

func cupsState() cupsStatus {
	out, err := runCmd(5*time.Second, "lpstat", "-r")
	if err != nil {
		return cupsStatus{Running: false, Message: "CUPS 调度服务未运行"}
	}
	st := cupsStatus{Running: true, Message: strings.TrimSpace(out)}
	if v, err := runCmd(5*time.Second, "cups-config", "--version"); err == nil && v != "" {
		st.Version = strings.TrimSpace(v)
	}
	return st
}

func listPrinters() ([]printerInfo, error) {
	out, err := runCmd(8*time.Second, "lpstat", "-p", "-d")
	if err != nil {
		lowerErr := strings.ToLower(err.Error())
		if strings.Contains(lowerErr, "no printers") || strings.Contains(lowerErr, "no destinations added") {
			return []printerInfo{}, nil
		}
		return nil, err
	}
	uris := map[string]string{}
	accepting := map[string]bool{}
	jobsOut := ""
	// 三个辅助查询并行执行，避免串行叠加拖慢状态接口
	var auxWG sync.WaitGroup
	auxWG.Add(3)
	go func() {
		defer auxWG.Done()
		vout, verr := runCmd(8*time.Second, "lpstat", "-v")
		if verr != nil {
			return
		}
		m := map[string]string{}
		for _, line := range strings.Split(vout, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "device for ") {
				continue
			}
			rest := strings.TrimPrefix(line, "device for ")
			idx := strings.Index(rest, ": ")
			if idx > 0 {
				m[strings.TrimSpace(rest[:idx])] = strings.TrimSpace(rest[idx+2:])
			}
		}
		uris = m
	}()
	go func() {
		defer auxWG.Done()
		aout, aerr := runCmd(8*time.Second, "lpstat", "-a")
		if aerr != nil {
			return
		}
		m := map[string]bool{}
		for _, line := range strings.Split(aout, "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				m[f[0]] = strings.HasPrefix(strings.ToLower(f[1]), "accepting")
			}
		}
		accepting = m
	}()
	go func() {
		defer auxWG.Done()
		jout, jerr := runCmd(8*time.Second, "lpstat", "-o")
		if jerr == nil {
			jobsOut = jout
		}
	}()
	auxWG.Wait()
	result := []printerInfo{}
	defaultName := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "system default destination:") {
			defaultName = strings.TrimSpace(strings.TrimPrefix(line, "system default destination:"))
			continue
		}
		if !strings.HasPrefix(line, "printer ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		name := fields[1]
		p := printerInfo{
			Name:      name,
			URI:       uris[name],
			Default:   name == defaultName,
			State:     "就绪",
			Enabled:   true,
			Accepting: true,
		}
		lower := strings.ToLower(line)
		switch {
		case strings.Contains(lower, "disabled"):
			p.Enabled = false
			p.State = "已停用"
		case strings.Contains(lower, "printing"):
			p.State = "打印中"
		case strings.Contains(lower, "idle"):
			p.State = "空闲"
		}
		if val, ok := accepting[name]; ok {
			p.Accepting = val
		}
		result = append(result, p)
	}
	if jobsOut != "" {
		for i := range result {
			for _, line := range strings.Split(jobsOut, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), result[i].Name+"-") {
					result[i].Jobs++
				}
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func listJobs(filter string) ([]jobInfo, error) {
	switch filter {
	case "all", "not-completed", "completed", "canceled", "aborted":
	default:
		filter = "not-completed"
	}
	out, err := runCmd(8*time.Second, "lpstat", "-W", filter, "-o")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "no entries") {
			return []jobInfo{}, nil
		}
		return nil, err
	}
	jobs := []jobInfo{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		state := "排队中"
		if filter == "all" {
			state = "已记录"
		} else if filter == "completed" {
			state = "已完成"
		} else if strings.Contains(strings.ToLower(line), "printing") {
			state = "打印中"
		}
		jobs = append(jobs, jobInfo{
			ID: f[0], User: f[1], Size: f[2],
			Date: strings.Join(f[3:], " "), State: state, Raw: line, Filter: filter,
		})
	}
	return jobs, nil
}

var nonNameChars = regexp.MustCompile(`[^A-Za-z0-9]+`)

const ippProbeTest = `{
  NAME "Get Printer Attributes"
  OPERATION Get-Printer-Attributes
  GROUP operation-attributes-tag
  ATTR charset attributes-charset utf-8
  ATTR naturalLanguage attributes-natural-language en
  ATTR uri printer-uri $uri
  STATUS successful-ok
  EXPECT printer-info
  EXPECT printer-make-and-model
  EXPECT printer-dns-sd-name
  EXPECT printer-device-id
  EXPECT ipp-features-supported
}
`

var ippAttrLine = regexp.MustCompile(`^\s*([a-zA-Z0-9-]+)\s+\([^)]*\)\s*=\s*(.*)$`)
var nameSanitizer = regexp.MustCompile(`[^A-Za-z0-9_]+`)

func safePrinterName(raw string) string {
	name := strings.Trim(nameSanitizer.ReplaceAllString(raw, "_"), "_")
	if name == "" {
		return ""
	}
	if name[0] >= '0' && name[0] <= '9' {
		name = "P_" + name
	}
	if len(name) > 127 {
		name = name[:127]
	}
	return name
}

// probePrinter 读取 IPP 打印机的型号与能力，自动推荐名称和驱动模型
func probePrinter(uri string) (makeModel, suggestedName, driverModel string) {
	if !strings.HasPrefix(strings.ToLower(uri), "ipp://") && !strings.HasPrefix(strings.ToLower(uri), "ipps://") {
		return "", "", ""
	}
	tmp, err := os.CreateTemp("", "cups-ipp-*.test")
	if err != nil {
		return "", "", ""
	}
	name := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(name)
	if err := os.WriteFile(name, []byte(ippProbeTest), 0o600); err != nil {
		return "", "", ""
	}
	out, err := runCmd(10*time.Second, "ipptool", "-tv", uri, name)
	if err != nil {
		return "", "", ""
	}
	attrs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		m := ippAttrLine.FindStringSubmatch(line)
		if len(m) > 2 {
			attrs[m[1]] = strings.TrimSpace(m[2])
		}
	}
	makeModel = attrs["printer-make-and-model"]
	if makeModel == "" {
		makeModel = attrs["printer-info"]
	}
	// 优先用机型本身命名（HUAWEI CV81-WDMSE），不带 DNS-SD 的序列号后缀
	base := makeModel
	if base == "" {
		base = attrs["printer-dns-sd-name"]
	}
	suggestedName = safePrinterName(base)
	// 优先使用已安装的厂家 PPD，其次 lpinfo -m 中的匹配项，最后才用通用驱动
	driverModel = matchManufacturerPPD(makeModel)
	if driverModel == "" {
		driverModel = matchPPD(makeModel)
	}
	if driverModel == "" {
		lowerAll := strings.ToLower(attrs["ipp-features-supported"] + " " + attrs["document-format-supported"] + " " + attrs["printer-device-id"])
		if strings.Contains(lowerAll, "airprint") || strings.Contains(lowerAll, "application/pdf") ||
			strings.Contains(lowerAll, "cmd:pdf") || strings.Contains(lowerAll, "urf") {
			driverModel = "everywhere"
		}
	}
	return makeModel, suggestedName, driverModel
}

// matchManufacturerPPD 在已安装的 PPD 文件里找最匹配厂家的型号文件
func matchManufacturerPPD(makeModel string) string {
	if strings.TrimSpace(makeModel) == "" {
		return ""
	}
	tokens := []string{}
	for _, w := range strings.FieldsFunc(strings.ToUpper(makeModel), func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 3 && w != "PRINTER" {
			tokens = append(tokens, w)
		}
	}
	patterns := []string{
		"/usr/share/cups/model/*.ppd", "/usr/share/cups/model/*.ppd.gz",
		"/usr/share/cups/model/*/*.ppd", "/usr/share/cups/model/*/*.ppd.gz",
	}
	best, bestScore := "", 0
	for _, pattern := range patterns {
		for _, path := range globPaths(pattern) {
			base := strings.ToUpper(filepath.Base(path))
			base = strings.TrimSuffix(base, ".GZ")
			base = strings.TrimSuffix(base, ".PPD")
			score := 0
			for _, tok := range tokens {
				if strings.Contains(base, tok) {
					score++
				}
			}
			if score > bestScore {
				best, bestScore = path, score
			}
		}
	}
	if bestScore == 0 || (len(tokens) > 1 && bestScore < 2) {
		return ""
	}
	return best
}

func globPaths(pattern string) []string {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return []string{}
	}
	return matches
}

// matchPPD 根据机型名称在 lpinfo -m 的 PPD 列表里挑选最相近的模型
func matchPPD(makeModel string) string {
	if strings.TrimSpace(makeModel) == "" {
		return ""
	}
	out, err := runCmd(12*time.Second, "lpinfo", "-m")
	if err != nil {
		return ""
	}
	tokens := []string{}
	for _, w := range strings.FieldsFunc(strings.ToUpper(makeModel), func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 3 && w != "PRINTER" {
			tokens = append(tokens, w)
		}
	}
	best, bestScore := "", 0
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		desc := strings.ToUpper(strings.Join(f[1:], " "))
		score := 0
		for _, tok := range tokens {
			if strings.Contains(desc, tok) {
				score++
			}
		}
		if score > bestScore {
			best, bestScore = f[0], score
		}
	}
	if bestScore == 0 || (len(tokens) > 1 && bestScore < 2) {
		return ""
	}
	return best
}

func (s *server) handleProbePrinter(w http.ResponseWriter, r *http.Request) {
	uri := strings.TrimSpace(r.URL.Query().Get("uri"))
	makeModel, suggestedName, driverModel := probePrinter(uri)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "makeModel": makeModel, "suggestedName": suggestedName, "driverModel": driverModel,
	})
}

func discoverPrinters(subnet string) ([]discoveredPrinter, string) {
	bin := "lpinfo"
	if _, err := exec.LookPath(bin); err != nil {
		if _, statErr := os.Stat("/usr/sbin/lpinfo"); statErr == nil {
			bin = "/usr/sbin/lpinfo"
		}
	}
	out, err := runCmd(20*time.Second, bin, "-v")
	msg := ""
	if err != nil {
		msg = "CUPS 设备列表读取失败：" + err.Error() + "；已改用端口扫描。"
		out = ""
	}
	devices := []discoveredPrinter{}
	seen := map[string]bool{}
	skipSchemes := map[string]bool{
		"file": true, "cups-pdf": true, "cups-brf": true, "beh": true,
		"implicit": true, "unknown": true, "parallel": true, "serial": true,
		"scsi": true, "ieee1284": true,
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 {
			continue
		}
		uri := strings.Join(f[1:], " ")
		u, perr := url.Parse(uri)
		if perr != nil || u.Scheme == "" || skipSchemes[strings.ToLower(u.Scheme)] {
			continue
		}
		if seen[uri] {
			continue
		}
		seen[uri] = true
		host := u.Hostname()
		if host == "" {
			parts := strings.Split(strings.Trim(u.Path, "/"), "/")
			host = parts[len(parts)-1]
		}
		base := strings.ToLower(strings.Trim(nonNameChars.ReplaceAllString(host, "_"), "_"))
		if base == "" {
			base = strings.ToLower(u.Scheme)
		}
		name := strings.ToLower(u.Scheme) + "_" + base
		if len(name) > 127 {
			name = name[:127]
		}
		source := "本地设备"
		if strings.EqualFold(f[0], "network") {
			source = "网络发现"
		}
		devices = append(devices, discoveredPrinter{
			URI: uri, Scheme: strings.ToLower(u.Scheme), Host: host, Name: name, Source: source,
		})
	}
	for _, d := range scanNetworkPrinters(subnet) {
		if !seen[d.URI] {
			seen[d.URI] = true
			devices = append(devices, d)
		}
	}
	// 不同来源可能生成相同名称（例如 lpinfo 与 9100 端口扫描），统一去重
	usedNames := map[string]int{}
	unique := make([]discoveredPrinter, 0, len(devices))
	for _, d := range devices {
		base := d.Name
		usedNames[base]++
		if usedNames[base] > 1 {
			d.Name = fmt.Sprintf("%s_%d", base, usedNames[base])
			if len(d.Name) > 127 {
				d.Name = d.Name[:127]
			}
		}
		unique = append(unique, d)
	}
	type deviceInfo struct{ MakeModel, SuggestedName, DriverModel string }
	hostInfo := map[string]deviceInfo{}
	for i := range unique {
		lower := strings.ToLower(unique[i].URI)
		if strings.HasPrefix(lower, "ipp://") || strings.HasPrefix(lower, "ipps://") {
			mm, sn, dm := probePrinter(unique[i].URI)
			unique[i].MakeModel = mm
			if sn != "" {
				unique[i].SuggestedName = sn
			}
			unique[i].DriverModel = dm
			if sn != "" {
				unique[i].Name = sn
			}
			hostInfo[unique[i].Host] = deviceInfo{MakeModel: mm, SuggestedName: sn, DriverModel: dm}
		}
	}
	// 同一台打印机的其他协议条目也显示机型名
	for i := range unique {
		if info, ok := hostInfo[unique[i].Host]; ok && info.SuggestedName != "" {
			if unique[i].SuggestedName == "" {
				unique[i].SuggestedName = info.SuggestedName
				unique[i].MakeModel = info.MakeModel
				unique[i].DriverModel = info.DriverModel
			}
			unique[i].Name = unique[i].SuggestedName
		}
	}
	return unique, msg
}

var safeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\-]{0,127}$`)

func validatePrinterName(name string) error {
	if !safeName.MatchString(name) {
		return fmt.Errorf("打印机名称只能包含字母、数字、下划线、点和短横线，且不能以数字开头")
	}
	return nil
}

func addPrinter(name, uri, model string) error {
	if err := validatePrinterName(name); err != nil {
		return err
	}
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return fmt.Errorf("请填写打印机连接地址（URI）")
	}
	if !strings.Contains(uri, "://") {
		return fmt.Errorf("URI 格式不正确，例如 ipp://192.168.1.50/ipp/print 或 usb://... ")
	}
	if strings.TrimSpace(model) == "" {
		model = "everywhere"
	}
	modelArgs := []string{"-p", name, "-E", "-v", uri}
	if strings.HasPrefix(model, "/") {
		// 厂家 PPD 文件路径使用 -P，确保按厂商驱动安装
		modelArgs = append(modelArgs, "-P", model)
	} else {
		modelArgs = append(modelArgs, "-m", model)
	}
	if _, err := runCmd(30*time.Second, "lpadmin", modelArgs...); err != nil {
		return err
	}
	if _, err := runCmd(15*time.Second, "cupsenable", name); err != nil {
		return err
	}
	if _, err := runCmd(15*time.Second, "cupsaccept", name); err != nil {
		return err
	}
	return nil
}

func deletePrinter(name string) error {
	if err := validatePrinterName(name); err != nil {
		return err
	}
	_, err := runCmd(20*time.Second, "lpadmin", "-x", name)
	return err
}

func setDefaultPrinter(name string) error {
	if err := validatePrinterName(name); err != nil {
		return err
	}
	_, err := runCmd(15*time.Second, "lpadmin", "-d", name)
	return err
}

func cancelJob(id string) error {
	if !regexp.MustCompile(`^[A-Za-z0-9_.\-]+$`).MatchString(id) {
		return fmt.Errorf("任务编号不合法")
	}
	_, err := runCmd(15*time.Second, "cancel", id)
	if err != nil {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "already completed"):
			return fmt.Errorf("该任务已完成打印，无需取消")
		case strings.Contains(msg, "No such job"), strings.Contains(msg, "Invalid destination"):
			return fmt.Errorf("任务不存在或已从队列移除")
		}
	}
	return err
}

var jobIDPattern = regexp.MustCompile(`request id is\s+(\S+)`)

func submitToCUPS(printer, filePath string, opt printOptions) (string, error) {
	args := []string{"-d", printer}
	if opt.Copies > 1 {
		args = append(args, "-n", strconv.Itoa(opt.Copies))
	}
	if opt.Media != "" {
		args = append(args, "-o", "media="+opt.Media)
	}
	if opt.Sides != "" && opt.Sides != "one-sided" {
		args = append(args, "-o", "sides="+opt.Sides)
	}
	if defaultPrintColor(opt.Color) == "mono" {
		args = append(args, "-o", "print-color-mode=monochrome")
	} else {
		args = append(args, "-o", "print-color-mode=color")
	}
	if opt.Orientation == "landscape" {
		args = append(args, "-o", "orientation-requested=4")
	} else if opt.Orientation == "portrait" {
		args = append(args, "-o", "orientation-requested=3")
	}
	if strings.TrimSpace(opt.PageRanges) != "" {
		if !regexp.MustCompile(`^[0-9,\-]+$`).MatchString(strings.TrimSpace(opt.PageRanges)) {
			return "", fmt.Errorf("页码范围格式不正确，例如 1-3 或 1,4,7")
		}
		args = append(args, "-o", "page-ranges="+strings.TrimSpace(opt.PageRanges))
	}
	if opt.FitToPage {
		args = append(args, "-o", "fit-to-page")
	}
	args = append(args, filePath)
	out, err := runCmd(60*time.Second, "lp", args...)
	if err != nil {
		return "", err
	}
	if m := jobIDPattern.FindStringSubmatch(out); len(m) > 1 {
		return m[1], nil
	}
	return strings.TrimSpace(out), nil
}

func printerURI(name string) string {
	out, err := runCmd(8*time.Second, "lpstat", "-v")
	if err != nil {
		return ""
	}
	prefix := "device for " + name + ": "
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func parseIPPLevel(v string) (int, bool) {
	if strings.HasPrefix(strings.ToLower(v), "0x") {
		n, err := strconv.ParseInt(v[2:], 16, 32)
		return int(n), err == nil
	}
	n, err := strconv.Atoi(v)
	return n, err == nil
}

func splitIPPValues(raw string) []string {
	raw = strings.TrimSpace(raw)
	parts := splitOutsideQuotes(raw)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		// ipptool 会把值写成 "(nameWithoutLanguage) = Black"，这里取等号后的实际值
		if idx := strings.Index(p, ") = "); idx >= 0 {
			p = strings.TrimSpace(p[idx+4:])
		}
		p = strings.Trim(p, `"'`)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitOutsideQuotes 按不在双引号内的逗号切分，避免含逗号的耗材名被错误拆分
func splitOutsideQuotes(s string) []string {
	parts := []string{}
	var sb strings.Builder
	inQuote := false
	for _, r := range s {
		switch {
		case r == '"':
			inQuote = !inQuote
			sb.WriteRune(r)
		case r == ',' && !inQuote:
			parts = append(parts, sb.String())
			sb.Reset()
		default:
			sb.WriteRune(r)
		}
	}
	return append(parts, sb.String())
}

func ipptoolTestFile() (string, func(), error) {
	standard := "/usr/share/cups/ipptool/get-printer-attributes.test"
	if _, err := os.Stat(standard); err == nil {
		return standard, func() {}, nil
	}
	f, err := os.CreateTemp("", "cups-print-ipp-*.test")
	if err != nil {
		return "", func() {}, err
	}
	content := `{
  "Get Printer Attributes"
  {
    OPERATION Get-Printer-Attributes
    GROUP operation-attributes-tag
    ATTR charset attributes-charset utf-8
    ATTR naturalLanguage attributes-natural-language en
    ATTR uri printer-uri $uri
    STATUS successful-ok
    DISPLAY attributes
  }
}
`
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, err
	}
	f.Close()
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

func getPrinterSupplies(name string) supplyInfo {
	info := supplyInfo{Printer: name, Items: []supplyItem{}}
	if err := validatePrinterName(name); err != nil {
		info.Message = err.Error()
		return info
	}
	uri := printerURI(name)
	if uri == "" {
		info.Message = "未获取到打印机设备地址"
		return info
	}
	lower := strings.ToLower(uri)
	if !strings.HasPrefix(lower, "ipp://") && !strings.HasPrefix(lower, "ipps://") && !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		info.Message = "该打印机协议不支持通过 IPP 读取耗材信息（" + uri + "）"
		return info
	}
	if _, err := exec.LookPath("ipptool"); err != nil {
		info.Message = "系统未安装 ipptool，无法读取墨量/碳粉信息。请安装 cups-client 后重试。"
		return info
	}
	testFile, cleanup, err := ipptoolTestFile()
	if err != nil {
		info.Message = "创建 IPP 查询配置失败：" + err.Error()
		return info
	}
	defer cleanup()

	out, err := runCmd(20*time.Second, "ipptool", "-tv", uri, testFile)
	if err != nil {
		info.Message = "IPP 查询失败：" + err.Error()
		return info
	}
	levels := []int{}
	names := []string{}
	types := []string{}
	supplyLevels := []int{}
	supplyNames := []string{}
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		idx := strings.Index(line, " ")
		if idx < 1 {
			continue
		}
		key, val := line[:idx], strings.TrimSpace(line[idx+1:])
		switch key {
		case "marker-levels":
			for _, v := range splitIPPValues(val) {
				if n, ok := parseIPPLevel(v); ok {
					levels = append(levels, n)
				}
			}
		case "marker-names":
			names = splitIPPValues(val)
		case "marker-types":
			types = splitIPPValues(val)
		case "printer-supply-level":
			for _, v := range splitIPPValues(val) {
				if n, ok := parseIPPLevel(v); ok {
					supplyLevels = append(supplyLevels, n)
				}
			}
		case "printer-supply-colorant", "printer-supply-description", "printer-supply-info":
			supplyNames = append(supplyNames, splitIPPValues(val)...)
		case "printer-supply":
			// 华为等机型直接返回 printer-supply（octetString），从中解析 level/name/type
			for _, entry := range splitIPPValues(val) {
				kv := map[string]string{}
				for _, pair := range strings.Split(entry, ";") {
					p := strings.SplitN(strings.TrimSpace(pair), "=", 2)
					if len(p) == 2 {
						kv[strings.ToLower(strings.TrimSpace(p[0]))] = strings.TrimSpace(p[1])
					}
				}
				if n, ok := parseIPPLevel(kv["level"]); ok {
					supplyLevels = append(supplyLevels, n)
				}
				name := kv["colorantname"]
				if name == "" || strings.EqualFold(name, "unknown") {
					name = kv["type"]
				}
				if name == "" || strings.EqualFold(name, "unknown") {
					name = kv["description"]
				}
				// 始终按条目顺序占位，避免未知色材导致名称与余量错位
				supplyNames = append(supplyNames, name)
				types = append(types, kv["type"])
			}
		}
	}
	if len(levels) == 0 && len(supplyLevels) == 0 {
		info.Message = "该打印机或驱动未提供墨量/碳粉数据（IPP marker-levels / printer-supply-level 均不可用）。"
		return info
	}
	if len(levels) == 0 {
		levels = supplyLevels
	}
	if len(names) == 0 {
		names = supplyNames
	}
	info.Supported = true
	info.Source = "IPP"
	for i, level := range levels {
		item := supplyItem{Name: "耗材 " + strconv.Itoa(i+1), Level: level}
		if i < len(names) && names[i] != "" {
			item.Name = names[i]
		}
		if i < len(types) && types[i] != "" {
			item.Type = types[i]
		}
		info.Items = append(info.Items, item)
	}
	return info
}

func (s *server) handleSupplies(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	writeJSON(w, http.StatusOK, getPrinterSupplies(name))
}

func (s *server) handleCUPSJobs(w http.ResponseWriter, r *http.Request) {
	filter := r.URL.Query().Get("filter")
	if filter == "" {
		filter = "all"
	}
	jobs, err := listJobs(filter)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobs": jobs, "filter": filter})
}

func (s *server) handleDiscoverPrinters(w http.ResponseWriter, r *http.Request) {
	devices, msg := discoverPrinters(r.URL.Query().Get("subnet"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "devices": devices, "message": msg})
}

func (s *server) handlePrinters(w http.ResponseWriter, r *http.Request) {
	list, err := listPrinters()
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "printers": list})
}

func (s *server) handleAddPrinter(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		URI   string `json:"uri"`
		Model string `json:"model"`
	}
	if err := jsonDecode(r, &req); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := addPrinter(req.Name, req.URI, req.Model); err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "打印机已添加"})
}

func (s *server) handleDeletePrinter(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := deletePrinter(name); err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleSetDefault(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := setDefaultPrinter(name); err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *server) handleJobs(w http.ResponseWriter, r *http.Request) {
	filter := r.URL.Query().Get("filter")
	jobs, err := listJobs(filter)
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobs": jobs})
}

func (s *server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := cancelJob(id); err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func jsonDecode(r *http.Request, dst any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(dst)
}
