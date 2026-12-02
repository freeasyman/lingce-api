package institutionreport

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 设计字体：报告 PDF 的正文（普惠体）与标题（思源宋体）。
// 为了不依赖渲染机器"碰巧装了什么字体"，这里在启动时扫描字体目录，
// 生成 @font-face 规则（file:// 直链字体文件），Chrome 渲染时直接嵌入这些文件。
// 找不到字体文件时不生成 @font-face，CSS 回落到系统字体名（与旧行为一致）。

type fontFace struct {
	Family string
	Weight int
	Style  string
	File   string
}

var reportFontFaces []fontFace

func init() {
	reportFontFaces = discoverReportFonts()
}

// discoverReportFonts 扫描字体目录，挑选报告需要的字重。
func discoverReportFonts() []fontFace {
	dirs := fontDirs()
	if len(dirs) == 0 {
		return nil
	}
	// 目标：普惠体 400/500/600/700；思源宋体 400/600/700
	sansWeights := map[int]string{
		400: "55-Regular",
		500: "65-Medium",
		600: "75-SemiBold",
		700: "85-Bold",
	}
	serifWeights := map[int]string{
		400: "Regular",
		600: "SemiBold",
		700: "Bold",
	}

	var faces []fontFace
	files := map[string]string{} // basename(no ext) -> fullpath
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(e.Name()))
			if ext != ".ttf" && ext != ".otf" {
				continue
			}
			key := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			// 优先 TTF（Chrome 以 CID TrueType 嵌入，兼容性更好），OTF 仅作兜底
			if prev, ok := files[key]; ok && strings.HasSuffix(strings.ToLower(prev), ".ttf") {
				continue
			}
			files[key] = filepath.Join(dir, e.Name())
		}
	}

	for weight, suffix := range sansWeights {
		if path := pickFont(files, "AlibabaPuHuiTi-3-"+suffix); path != "" {
			faces = append(faces, fontFace{Family: "LC Sans", Weight: weight, Style: "normal", File: path})
		}
	}
	for weight, suffix := range serifWeights {
		if path := pickFont(files, "SourceHanSerifCN-"+suffix); path != "" {
			faces = append(faces, fontFace{Family: "LC Serif", Weight: weight, Style: "normal", File: path})
		}
	}
	sort.Slice(faces, func(i, j int) bool {
		if faces[i].Family != faces[j].Family {
			return faces[i].Family < faces[j].Family
		}
		return faces[i].Weight < faces[j].Weight
	})
	return faces
}

// pickFont 按前缀匹配文件名（忽略 -1/-2 之类的副本后缀）。
func pickFont(files map[string]string, prefix string) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == prefix || strings.HasPrefix(k, prefix+"-") {
			return files[k]
		}
	}
	return ""
}

func fontDirs() []string {
	var dirs []string
	if v := strings.TrimSpace(os.Getenv("REPORT_FONT_DIRS")); v != "" {
		for _, d := range strings.Split(v, ",") {
			if d = strings.TrimSpace(d); d != "" {
				dirs = append(dirs, d)
			}
		}
	}
	dirs = append(dirs,
		"/opt/lingce/fonts",
		"/usr/share/fonts",
		"/usr/local/share/fonts",
		"/Library/Fonts",
		filepath.Join(os.Getenv("HOME"), "Library/Fonts"),
	)
	return dirs
}

// fontFaceCSS 生成 @font-face 规则；没有可用字体时返回空串。
func fontFaceCSS() string {
	if len(reportFontFaces) == 0 {
		return ""
	}
	var b strings.Builder
	for _, f := range reportFontFaces {
		uri := "file://" + strings.ReplaceAll(f.File, "'", "%27")
		format := "truetype"
		if strings.HasSuffix(strings.ToLower(f.File), ".otf") {
			format = "opentype"
		}
		b.WriteString("@font-face{font-family:'" + f.Family + "';font-weight:" + itoa(f.Weight) +
			";font-style:" + f.Style + ";src:url('" + uri + "') format('" + format + "');}\n")
	}
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// reportSansFamily / reportSerifFamily 供 CSS 使用的字体栈。
func reportSansFamily() string {
	if len(reportFontFaces) > 0 {
		return "'LC Sans','Alibaba PuHuiTi 3.0','PingFang SC',sans-serif"
	}
	return "'Alibaba PuHuiTi 3.0','PingFang SC',sans-serif"
}

func reportSerifFamily() string {
	if len(reportFontFaces) > 0 {
		return "'LC Serif','Source Han Serif CN',serif"
	}
	return "'Source Han Serif CN',serif"
}
