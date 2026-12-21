package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

var allowedExt = map[string]bool{
	".pdf": true, ".jpg": true, ".jpeg": true, ".png": true,
	".txt": true, ".md": true, ".log": true, ".csv": true,
	".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true, ".odt": true, ".ods": true, ".odp": true,
}

var mediaPoints = map[string][2]float64{
	"A4":     {595, 842},
	"Letter": {612, 792},
	"A5":     {420, 595},
	"B5":     {499, 709},
	"A3":     {842, 1191},
}

func defaultPrintColor(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	if v == "color" {
		return "color"
	}
	return "mono"
}

func uniqueStamp() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return time.Now().Format("20060102-150405.000") + "-" + hex.EncodeToString(b)
}

func (s *server) handlePrint(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 120<<20)
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("上传失败或文件过大（上限 120MB）: %v", err))
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Errorf("没有收到文件: %v", err))
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(header.Filename))
	if !allowedExt[ext] {
		fail(w, http.StatusBadRequest, fmt.Errorf("不支持的文件类型 %s，请上传 PDF、图片、Office 或文本文件", ext))
		return
	}

	printer, err := s.resolvePrinter(r.FormValue("printer"))
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}

	copies, _ := strconv.Atoi(r.FormValue("copies"))
	if copies < 1 || copies > 99 {
		copies = 1
	}
	media := r.FormValue("media")
	if _, ok := mediaPoints[media]; !ok {
		media = "A4"
	}
	opt := printOptions{
		Printer:     printer,
		Copies:      copies,
		Media:       media,
		Sides:       r.FormValue("sides"),
		Color:       defaultPrintColor(r.FormValue("color")),
		Orientation: r.FormValue("orientation"),
		PageRanges:  r.FormValue("pageRanges"),
		FitToPage:   r.FormValue("fitToPage") == "1" || r.FormValue("fitToPage") == "true",
	}

	stamp := uniqueStamp()
	original := filepath.Join(s.cfg.uploadDir, stamp+ext)
	out, err := os.Create(original)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	size, err := io.Copy(out, io.LimitReader(file, 120<<20))
	out.Close()
	if err != nil {
		_ = os.Remove(original)
		fail(w, http.StatusInternalServerError, err)
		return
	}

	s.finalizePrint(w, printer, original, header.Filename, size, opt)
}

// resolvePrinter 校验打印机存在；名称为空时依次取默认打印机、第一台打印机
func (s *server) resolvePrinter(name string) (string, error) {
	printers, err := listPrinters()
	if err != nil || len(printers) == 0 {
		return "", fmt.Errorf("未找到可用打印机，请先在「打印机」页面添加")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		for _, p := range printers {
			if p.Default {
				name = p.Name
				break
			}
		}
	}
	if name == "" {
		name = printers[0].Name
	}
	for _, p := range printers {
		if p.Name == name {
			return name, nil
		}
	}
	return "", fmt.Errorf("打印机 %s 不存在", name)
}

// detectOrientation 按源内容宽高判断打印方向；无法判断时保持纵向
func detectOrientation(path, ext string) string {
	switch ext {
	case ".jpg", ".jpeg", ".png":
		if f, err := os.Open(path); err == nil {
			defer f.Close()
			if cfg, _, err := image.DecodeConfig(f); err == nil && cfg.Width > 0 && cfg.Height > 0 {
				if cfg.Width > cfg.Height {
					return "landscape"
				}
				return "portrait"
			}
		}
	case ".pdf":
		if w, h, ok := pdfFirstPageSize(path); ok && w > 0 && h > 0 {
			if w > h {
				return "landscape"
			}
			return "portrait"
		}
	}
	return "portrait"
}

// pdfFirstPageSize 解析 PDF 第一页的 MediaBox，返回页面宽高
func pdfFirstPageSize(path string) (float64, float64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	n, _ := io.ReadFull(f, buf)
	if n <= 0 {
		return 0, 0, false
	}
	m := pdfMediaBoxRe.FindSubmatch(buf[:n])
	if m == nil {
		return 0, 0, false
	}
	nums := make([]float64, 4)
	for i, s := range m[1:] {
		v, err := strconv.ParseFloat(string(s), 64)
		if err != nil {
			return 0, 0, false
		}
		nums[i] = v
	}
	w, h := nums[2]-nums[0], nums[3]-nums[1]
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

var pdfMediaBoxRe = regexp.MustCompile(`MediaBox\s*\[\s*(-?[\d.]+)\s+(-?[\d.]+)\s+(-?[\d.]+)\s+(-?[\d.]+)\s*\]`)

// finalizePrint 将已落盘的源文件转换为 PDF、提交 CUPS 并写入历史
func (s *server) finalizePrint(w http.ResponseWriter, printer, original, displayName string, size int64, opt printOptions) {
	ext := strings.ToLower(filepath.Ext(original))
	stamp := strings.TrimSuffix(filepath.Base(original), filepath.Ext(original))
	if opt.Orientation == "auto" || strings.TrimSpace(opt.Orientation) == "" {
		opt.Orientation = detectOrientation(original, ext)
	}
	pdfPath, err := convertToPDF(original, ext, opt.Media, s.cfg.uploadDir)
	if err != nil {
		_ = os.Remove(original)
		fail(w, http.StatusUnprocessableEntity, fmt.Errorf("文件转换失败: %v", err))
		return
	}

	jobID, err := submitToCUPS(printer, pdfPath, opt)
	if err != nil {
		_ = os.Remove(original)
		if pdfPath != original {
			_ = os.Remove(pdfPath)
		}
		fail(w, http.StatusBadGateway, fmt.Errorf("提交到 CUPS 失败: %v", err))
		return
	}

	// PDFName 存相对 uploadDir 的路径（Office 转换产物位于 converted/ 子目录），handleFile 据此定位
	pdfRel := filepath.Base(pdfPath)
	if rel, relErr := filepath.Rel(s.cfg.uploadDir, pdfPath); relErr == nil && !strings.HasPrefix(rel, "..") {
		pdfRel = rel
	}
	rec := printRecord{
		ID:       strings.ReplaceAll(stamp, ".", "-"),
		Time:     time.Now().Format("2006-01-02 15:04:05"),
		File:     displayName,
		Printer:  printer,
		Copies:   opt.Copies,
		JobID:    jobID,
		Status:   "已提交",
		Preview:  "api/file/" + strings.ReplaceAll(stamp, ".", "-"),
		Bytes:    size,
		Media:    opt.Media,
		PDFName:  pdfRel,
		Options: map[string]string{
			"sides": opt.Sides, "color": opt.Color, "orientation": opt.Orientation,
			"pageRanges": opt.PageRanges,
		},
	}
	s.addHistory(rec)
	log.Printf("提交打印 %s -> %s (job %s)", displayName, printer, jobID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobID": jobID, "record": rec})
}

// sofficeMu 串行化 LibreOffice 转换：soffice 为单实例模型，并发调用会因 profile 锁失败
var sofficeMu sync.Mutex

func convertToPDF(src, ext, media, workDir string) (string, error) {
	base := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))
	dst := filepath.Join(workDir, base+".pdf")
	switch ext {
	case ".pdf":
		return src, nil
	case ".jpg", ".jpeg", ".png":
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		if ext == ".png" {
			img, err := png.Decode(bytes.NewReader(data))
			if err != nil {
				return "", err
			}
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
				return "", err
			}
			data = buf.Bytes()
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return "", err
		}
		page := mediaPoints[media]
		pdf, err := buildJPEGPDF(data, cfg.Width, cfg.Height, page[0], page[1])
		if err != nil {
			return "", err
		}
		return dst, os.WriteFile(dst, pdf, 0o644)
	case ".txt", ".md", ".log", ".csv":
		data, err := os.ReadFile(src)
		if err != nil {
			return "", err
		}
		page := mediaPoints[media]
		pdf := buildTextPDF(string(data), page[0], page[1], ext)
		return dst, os.WriteFile(dst, pdf, 0o644)
	default:
		if _, err := exec.LookPath("soffice"); err != nil {
			return "", fmt.Errorf("Office 文件需要 LibreOffice（soffice），当前系统未安装；可在安装向导的「额外 apt 包」中填写 libreoffice-writer")
		}
		outdir := filepath.Join(workDir, "converted")
		if err := os.MkdirAll(outdir, 0o775); err != nil {
			return "", err
		}
	sofficeMu.Lock()
	defer sofficeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "soffice", "--headless", "--norestore", "--convert-to", "pdf", "--outdir", outdir, src)
		out, err := cmd.CombinedOutput()
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("Office 转换超时（5 分钟）")
		}
		if err != nil {
			return "", fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
		converted := filepath.Join(outdir, base+".pdf")
		if _, err := os.Stat(converted); err != nil {
			return "", fmt.Errorf("未找到转换结果，请确认文件未损坏")
		}
		return converted, nil
	}
}

func buildPDF(objects [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, 0, len(objects))
	for i, obj := range objects {
		offsets = append(offsets, buf.Len())
		fmt.Fprintf(&buf, "%d 0 obj\n", i+1)
		buf.Write(obj)
		buf.WriteString("\nendobj\n")
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objects)+1)
	buf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&buf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return buf.Bytes()
}

func jpegComponents(data []byte) int {
	for i := 0; i+9 < len(data); {
		if data[i] != 0xFF {
			i++
			continue
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			break
		}
		marker := data[i]
		i++
		if marker == 0xD8 || marker == 0xD9 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			continue
		}
		if i+2 > len(data) {
			break
		}
		segLen := int(data[i])<<8 | int(data[i+1])
		if segLen < 2 {
			break
		}
		if marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
			if i+7 < len(data) {
				return int(data[i+7])
			}
		}
		i += segLen
	}
	return 3
}

func buildJPEGPDF(jpegData []byte, imgW, imgH int, pageW, pageH float64) ([]byte, error) {
	scale := 1.0
	if imgW > 0 && imgH > 0 {
		scale = min(pageW/float64(imgW), pageH/float64(imgH))
	}
	w, h := float64(imgW)*scale, float64(imgH)*scale
	x, y := (pageW-w)/2, (pageH-h)/2

	obj1 := []byte("<< /Type /Catalog /Pages 2 0 R >>")
	obj2 := []byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	obj3 := []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /XObject << /Im0 4 0 R >> >> /Contents 5 0 R >>", pageW, pageH))
	colorspace := "/DeviceRGB"
	decode := ""
	switch jpegComponents(jpegData) {
	case 1:
		colorspace = "/DeviceGray"
	case 4:
		// Adobe CMYK JPEG 的分量是反转的，嵌入 PDF 必须加 Decode 才能正确显示颜色
		colorspace = "/DeviceCMYK"
		decode = " /Decode [1 0 1 0 1 0 1 0]"
	}
	var obj4 bytes.Buffer
	fmt.Fprintf(&obj4, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s%s /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n", imgW, imgH, colorspace, decode, len(jpegData))
	obj4.Write(jpegData)
	obj4.WriteString("\nendstream")
	content := fmt.Sprintf("q\n%.2f 0 0 %.2f %.2f %.2f cm\n/Im0 Do\nQ\n", w, h, x, y)
	obj5 := []byte(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content), content))
	return buildPDF([][]byte{obj1, obj2, obj3, obj4.Bytes(), obj5}), nil
}

func pdfEscape(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "(", "\\(")
	s = strings.ReplaceAll(s, ")", "\\)")
	return s
}

var ansiOnly = regexp.MustCompile(`[\x00-\x08\x0B-\x1F\x7F]`)

func buildTextPDF(text string, pageW, pageH float64, ext string) []byte {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	// 制表符转为空格；注意 \n (0x0A) 必须保留，否则多行文本会被合并成一行
	text = strings.ReplaceAll(text, "\t", "    ")
	text = ansiOnly.ReplaceAllString(text, "")
	if ext == ".md" {
		text = regexp.MustCompile(`(?m)^#{1,6}\s+`).ReplaceAllString(text, "")
	}
	lines := strings.Split(text, "\n")
	const leading = 15
	maxLines := int((pageH - 80) / leading)
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "...（内容过长，仅显示前 "+strconv.Itoa(maxLines)+" 行）")
	}
	var content strings.Builder
	content.WriteString("BT\n/F1 13 Tf\n50 " + fmt.Sprintf("%.0f", pageH-50) + " Td\n16 TL\n")
	// 页眉同样仅支持 Latin-1，保持英文；正文已按 ASCII 过滤
	content.WriteString("(CUPS Print Center - Text File) Tj\nT*\nT*\n")
	content.WriteString("/F1 11 Tf\n")
	for _, line := range lines {
		// 内置 Type1 字体仅支持 Latin-1；非 ASCII 字符以 ? 代替，中文请用 PDF/Office。
		var sb strings.Builder
		for _, r := range line {
			if r > 0 && r < 128 {
				sb.WriteRune(r)
			} else {
				sb.WriteByte('?')
			}
		}
		content.WriteString("(" + pdfEscape(sb.String()) + ") Tj\nT*\n")
	}
	content.WriteString("ET\n")

	obj1 := []byte("<< /Type /Catalog /Pages 2 0 R >>")
	obj2 := []byte("<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	obj3 := []byte(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.2f %.2f] /Resources << /Font << /F1 6 0 R >> >> /Contents 5 0 R >>", pageW, pageH))
	obj5 := []byte(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(content.String()), content.String()))
	obj6 := []byte("<< /Type /Font /Subtype /Type1 /BaseFont /Courier /Encoding /WinAnsiEncoding >>")
	return buildPDF([][]byte{obj1, obj2, obj3, []byte("<< /Length 0 >>\nstream\n\nendstream"), obj5, obj6})
}

func (s *server) handleFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !regexp.MustCompile(`^[0-9A-Za-z\-]+$`).MatchString(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	rec := s.findHistory(id)
	if rec == nil || rec.PDFName == "" {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(s.cfg.uploadDir, rec.PDFName)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", "inline")
	http.ServeFile(w, r, path)
}

func (s *server) handleTestPrint(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	stamp := uniqueStamp()
	pdfName := "test-" + strings.ReplaceAll(stamp, ".", "-") + ".pdf"
	page := mediaPoints["A4"]
	// 内置 Type1 字体仅支持 Latin-1，测试页使用英文确保可读
	pdf := buildTextPDF("*** CUPS Print Center Test Page ***\n\nPrinter: "+name+"\nTime: "+time.Now().Format("2006-01-02 15:04:05")+"\n\nIf you can read this page, the print pipeline is working.", page[0], page[1], ".txt")
	path := filepath.Join(s.cfg.uploadDir, pdfName)
	if err := os.WriteFile(path, pdf, 0o644); err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	defer os.Remove(path)
	jobID, err := submitToCUPS(name, path, printOptions{Printer: name, Copies: 1, Media: "A4"})
	if err != nil {
		fail(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "jobID": jobID})
}
