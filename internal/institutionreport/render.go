package institutionreport

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Renderer 生成 A4 PDF（HTML → Chrome headless）。
type Renderer struct {
	ChromePath string
}

// NewRenderer 创建 Renderer。
func NewRenderer(chromePath string) *Renderer {
	if strings.TrimSpace(chromePath) == "" {
		if p := os.Getenv("CHROME_BIN"); p != "" {
			chromePath = p
		} else if _, err := os.Stat("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"); err == nil {
			chromePath = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		} else {
			chromePath = "google-chrome"
		}
	}
	return &Renderer{ChromePath: chromePath}
}

const renderCSS = `
@page{size:A4;margin:18mm 16mm 20mm;
 @bottom-center{content:"第 " counter(page) " 页 共 __TOTAL__ 页";font-family:'LC Sans','Alibaba PuHuiTi 3.0',sans-serif;font-size:7.6pt;color:#9A95B3}}
@page cover{size:A4;margin:0;counter-increment:page 0;@bottom-center{content:none}}
@page back{size:A4;margin:0;counter-increment:page 0;@bottom-center{content:none}}
:root{--indigo:#4B4284;--deep:#2A2447;--magenta:#BC1F9D;--line:#D8D4E4;--muted:#6E6A87}
html,body{margin:0;padding:0}
*{box-sizing:border-box}
body{font-family:'LC Sans','Alibaba PuHuiTi 3.0','PingFang SC',sans-serif;font-weight:400;font-size:10pt;line-height:1.95;color:#2A2447}
h1{font-family:'LC Serif','Source Han Serif CN',serif;font-weight:700;font-size:17pt;color:#2A2447;margin:8mm 0 5mm;page-break-after:avoid}
h2{font-family:'LC Sans','Alibaba PuHuiTi 3.0',sans-serif;font-weight:600;font-size:13.5pt;color:#5146A5;margin:7mm 0 3mm;padding:1.6mm 0 1.6mm 3.5mm;border-left:3pt solid #BC1F9D;background:#F7F5FC;page-break-after:avoid}
p{margin:0 0 3mm;text-align:justify}
b{font-weight:600}
table{width:100%;border-collapse:collapse;margin:3mm 0;font-size:9pt;page-break-inside:avoid}
th,td{border:0.4pt solid #D8D4E4;padding:1.6mm 2mm;text-align:left;vertical-align:top}
th{background:#F7F5FC;font-weight:600}
.cover{page:cover;width:210mm;height:297mm;position:relative;overflow:hidden;background:#fbfcfa;page-break-after:always}
.cover .title{position:absolute;top:62mm;left:0;width:100%;text-align:center;font-family:'LC Serif','Source Han Serif CN',serif;font-weight:700;font-size:33pt;letter-spacing:.02em}
.cover .org{position:absolute;top:86mm;left:0;width:100%;text-align:center;font-size:11pt;font-weight:600;letter-spacing:.14em}
.cover .sub{position:absolute;top:95mm;left:0;width:100%;text-align:center;color:#6E6A87;font-size:10pt;letter-spacing:.08em}
.cover .rule{position:absolute;top:110mm;left:calc(50% - 15mm);width:30mm;height:2px;background:#BC1F9D}
.cover .meta{position:absolute;top:118mm;left:0;width:100%;text-align:center;font-size:11pt;letter-spacing:.14em}
.cover .adv{position:absolute;top:129mm;left:0;width:100%;text-align:center;color:#6E6A87;font-size:9.5pt;letter-spacing:.06em}
.cover .slab{position:absolute;inset:0;z-index:0}
.cover .slab .fill{position:absolute;inset:0;background:#2A2447;clip-path:polygon(0 100%,0 77%,100% 31%,100% 100%)}
.cover .slab .mag{position:absolute;inset:0;background:#BC1F9D;clip-path:polygon(0 77%,100% 31%,100% 33%,0 79%)}
.cover .slab .ind{position:absolute;inset:0;background:#4B4284;clip-path:polygon(0 82%,100% 36%,100% 100%,0 100%);opacity:.55}
.cover .sign{position:absolute;right:16mm;bottom:17mm;color:#fff;font-family:'LC Serif','Source Han Serif CN',serif;font-weight:600;font-size:13pt;letter-spacing:.1em;z-index:2}
.showcase{page-break-inside:avoid;margin:6mm 0}
.showcase h1{font-family:'LC Serif','Source Han Serif CN',serif;font-weight:700;font-size:17pt;color:#2A2447;margin:8mm 0 5mm}
.showcase-lead{color:#6E6A87;font-size:9.5pt}
.showcase-item{padding:2.5mm 4mm;margin:3mm 0;background:#F7F4FB;border-radius:2mm}
.showcase-tag{font-weight:700;font-size:10.5pt;color:#3A3270}
.showcase-quote{font-size:9.5pt;margin-top:1.2mm;color:#8A85A0}
.showcase-hook{font-size:10pt;font-weight:600;color:#2A2447;margin-top:1.2mm}
.back{page:back;width:210mm;height:297mm;background:#2A2447;color:#fff;position:relative;page-break-before:always}
.back .inner{position:absolute;top:112mm;left:0;width:100%;text-align:center}
.back .name{font-family:'LC Serif','Source Han Serif CN',serif;font-size:20pt;font-weight:700;letter-spacing:.24em;color:#fff}
.back .rule{margin:11mm auto 9mm;width:26mm;height:.7pt;background:#BC1F9D}
.back .aline{font-size:10pt;color:#E6E2F0;letter-spacing:.06em;margin-bottom:3mm}
.back .aline .sep{display:inline-block;width:6mm}
.back .aname2{font-family:'LC Serif','Source Han Serif CN',serif;font-size:16pt;letter-spacing:.2em;color:#fff;margin-bottom:0}
.back .aphone{font-size:11pt;color:#D8D4E8;letter-spacing:.08em;font-variant-numeric:tabular-nums}
.back .disclaimer{position:absolute;bottom:10mm;left:0;width:100%;text-align:center;font-size:8pt;color:#8F89A8;letter-spacing:.04em}
.disclaimer-top{margin:0 20mm 8mm;text-align:center;font-size:8.5pt;color:#8F89A8;letter-spacing:.05em;line-height:1.7}
`

// ShowcaseSet 三个体验段的展台条目。
type ShowcaseSet struct {
	Insights   []InsightCandidate
	Compliance []ComplianceCandidate
	Followup   []FollowupCandidate
}

// Render 渲染报告 PDF。
func (r *Renderer) Render(ctx context.Context, cover Cover, chapters map[string]string, sc ShowcaseSet) ([]byte, error) {
	dir, err := os.MkdirTemp("", "report-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	render := func(html, name string) ([]byte, error) {
		htmlPath := filepath.Join(dir, name+".html")
		pdfPath := filepath.Join(dir, name+".pdf")
		if err := os.WriteFile(htmlPath, []byte(html), 0o644); err != nil {
			return nil, err
		}
		cmd := exec.CommandContext(ctx, r.ChromePath,
			"--headless=new", "--disable-gpu", "--no-pdf-header-footer",
			"--print-to-pdf="+pdfPath, "file://"+htmlPath)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("chrome render: %w %s", err, truncate(stderr.String(), 300))
		}
		return os.ReadFile(pdfPath)
	}

	// 第一遍：页脚总数占位，数出总页数
	pdf, err := render(r.buildHTML(cover, chapters, sc, 0), "pass1")
	if err != nil {
		return nil, err
	}
	total := countPDFPages(pdf)
	bodyPages := total - 2 // 去掉封面与封底
	if bodyPages < 0 {
		bodyPages = 0
	}
	// 第二遍：写入真实的正文页数（封面/封底不参与计数）
	pdf, err = render(r.buildHTML(cover, chapters, sc, bodyPages), "pass2")
	if err != nil {
		return nil, err
	}
	return pdf, nil
}

// countPDFPages 统计 PDF 页数（Chrome 输出结构里每页都有 /Type /Page）。
func countPDFPages(data []byte) int {
	n := 0
	for i := 0; i+10 < len(data); i++ {
		if data[i] == '/' && bytes.HasPrefix(data[i:], []byte("/Type /Page")) {
			// 排除 /Pages
			j := i + len("/Type /Page")
			if j < len(data) && data[j] == 's' {
				continue
			}
			n++
		}
	}
	return n
}

func (r *Renderer) buildHTML(cover Cover, chapters map[string]string, sc ShowcaseSet, totalPages int) string {
	var b strings.Builder
	title := strings.TrimSpace(cover.Title)
	if title == "" {
		title = "你没看见的这几件事"
	}
	orgName := strings.TrimSpace(cover.OrgName)
	subtitle := strings.TrimSpace(cover.Subtitle)
	if subtitle == "" {
		subtitle = "灵策智能医疗 · 体验观察报告"
	}
	dateText := strings.TrimSpace(cover.DateText)
	css := strings.ReplaceAll(renderCSS, "__TOTAL__", fmt.Sprintf("%d", totalPages))
	b.WriteString(`<html><head><meta charset="utf-8"><style>` + fontFaceCSS() + css + `</style></head><body>`)

	// 封面
	b.WriteString(`<div class="cover"><div class="slab"><div class="fill"></div><div class="mag"></div><div class="ind"></div></div>`)
	fmt.Fprintf(&b, `<div class="title">%s</div>`, esc(title))
	fmt.Fprintf(&b, `<div class="org">%s</div><div class="sub">%s</div>`, esc(orgName), esc(subtitle))
	b.WriteString(`<div class="rule"></div>`)
	if dateText != "" {
		fmt.Fprintf(&b, `<div class="meta">%s</div>`, esc(dateText))
	}
	b.WriteString(`<div class="sign">灵策智能医疗</div></div>`)

	// 正文顶部免责声明（固定文案，无引用样式）
	b.WriteString(`<div class="disclaimer-top">本报告由灵策智能系统基于观察期内的沟通录音自动生成，仅供参考，不构成医疗或经营决策建议</div>`)

	// 正文
	heads := map[string]string{
		"basics": "", "finding_1": "一、关键经营发现", "finding_2": "", "finding_3": "",
		"finding_4": "", "finding_5": "", "case_1": "二、真实场景分析", "case_2": "",
		"insight_review":    "三、已具备的经营资产",
		"compliance_review": "", "followup_review": "",
		"holes": "四、发现与应对", "products": "五、行动建议",
		"closing": "六、预期变化",
	}
	for _, ch := range Chapters {
		md := strings.TrimSpace(chapters[ch])
		if md == "" {
			continue
		}
		if h := heads[ch]; h != "" {
			fmt.Fprintf(&b, "<h1>%s</h1>", esc(h))
		}
		b.WriteString(markdownToHTML(md))
		// 展台跟在对应体验段之后（评述在上、展台在下）
		switch ch {
		case "insight_review":
			if len(sc.Insights) > 0 {
				b.WriteString(r.showcaseInsightHTML(sc.Insights))
			} else {
				b.WriteString(r.showcaseEmptyHTML("本期还没有可展示的获客素材"))
			}
		case "compliance_review":
			if len(sc.Compliance) > 0 {
				b.WriteString(r.showcaseComplianceHTML(sc.Compliance))
			} else {
				b.WriteString(r.showcaseEmptyHTML("本期没有合规预警"))
			}
		case "followup_review":
			if len(sc.Followup) > 0 {
				b.WriteString(r.showcaseFollowupHTML(sc.Followup))
			} else {
				b.WriteString(r.showcaseEmptyHTML("医生录音上线后，这里会逐条显示已写好的随访话术"))
			}
		}
	}

	// 封底
	b.WriteString(`<div class="back"><div class="inner">`)
	b.WriteString(`<div class="name">灵策智能医疗</div><div class="rule"></div>`)
	advName := strings.TrimSpace(cover.AdvisorName)
	advPhone := strings.TrimSpace(cover.AdvisorPhone)
	b.WriteString(`<div class="aline">专属顾问</div>`)
	if advName != "" {
		fmt.Fprintf(&b, `<div class="aname2">%s</div>`, esc(advName))
	}
	if advPhone != "" {
		fmt.Fprintf(&b, `<div class="aphone">%s</div>`, esc(advPhone))
	}
	b.WriteString(`</div><div class="disclaimer">本报告由灵策智能系统自动生成，仅供参考，不构成医疗或经营决策建议</div></div></body></html>`)
	return b.String()
}

func esc(s string) string {
	repl := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return repl.Replace(s)
}

// markdownToHTML 极简转换：段落、加粗、表格、引用、列表、小标题。
func markdownToHTML(md string) string {
	var out strings.Builder
	lines := strings.Split(md, "\n")
	i := 0
	for i < len(lines) {
		line := strings.TrimRight(lines[i], " \t")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "" || strings.HasPrefix(trimmed, "<!--"):
			i++
		case strings.HasPrefix(trimmed, "### "):
			fmt.Fprintf(&out, "<h2>%s</h2>", inlineMD(strings.TrimPrefix(trimmed, "### ")))
			i++
		case strings.HasPrefix(trimmed, "## "):
			fmt.Fprintf(&out, "<h1>%s</h1>", inlineMD(strings.TrimPrefix(trimmed, "## ")))
			i++
		case strings.HasPrefix(trimmed, "# "):
			fmt.Fprintf(&out, "<h1>%s</h1>", inlineMD(strings.TrimPrefix(trimmed, "# ")))
			i++
		case strings.HasPrefix(trimmed, "|"):
			var rows [][]string
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "|") {
				cells := strings.Split(strings.Trim(strings.TrimSpace(lines[i]), "|"), "|")
				isSep := true
				for _, c := range cells {
					c = strings.TrimSpace(c)
					if c == "" {
						continue
					}
					if strings.Trim(c, ":- ") != "" {
						isSep = false
					}
				}
				if !isSep {
					rows = append(rows, cells)
				}
				i++
			}
			if len(rows) > 0 {
				out.WriteString("<table>")
				for ri, row := range rows {
					if ri == 0 {
						out.WriteString("<tr>")
						for _, c := range row {
							fmt.Fprintf(&out, "<th>%s</th>", inlineMD(strings.TrimSpace(c)))
						}
						out.WriteString("</tr>")
						continue
					}
					out.WriteString("<tr>")
					for _, c := range row {
						fmt.Fprintf(&out, "<td>%s</td>", inlineMD(strings.TrimSpace(c)))
					}
					out.WriteString("</tr>")
				}
				out.WriteString("</table>")
			}
		case strings.HasPrefix(trimmed, "- "):
			out.WriteString("<ul>")
			for i < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i]), "- ") {
				fmt.Fprintf(&out, "<li>%s</li>", inlineMD(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), "- "))))
				i++
			}
			out.WriteString("</ul>")
		default:
			var para []string
			for i < len(lines) && strings.TrimSpace(lines[i]) != "" &&
				!strings.HasPrefix(strings.TrimSpace(lines[i]), "|") &&
				!strings.HasPrefix(strings.TrimSpace(lines[i]), "- ") &&
				!strings.HasPrefix(strings.TrimSpace(lines[i]), "#") &&
				!strings.HasPrefix(strings.TrimSpace(lines[i]), "<!--") {
				para = append(para, strings.TrimSpace(lines[i]))
				i++
			}
			if len(para) > 0 {
				fmt.Fprintf(&out, "<p>%s</p>", inlineMD(strings.Join(para, "")))
			}
		}
	}
	return out.String()
}

func inlineMD(s string) string {
	s = esc(s)
	var b strings.Builder
	for {
		i := strings.Index(s, "**")
		if i < 0 {
			b.WriteString(s)
			break
		}
		j := strings.Index(s[i+2:], "**")
		if j < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:i])
		b.WriteString("<b>")
		b.WriteString(s[i+2 : i+2+j])
		b.WriteString("</b>")
		s = s[i+2+j+2:]
	}
	return b.String()
}

var _ = time.Now

// showcaseInsightHTML 灵感展台：系统直接排版，逐字保真。
func (r *Renderer) showcaseInsightHTML(insights []InsightCandidate) string {
	var b strings.Builder
	b.WriteString(`<div class="showcase"><h1>灵感展台：从你的对话里挖出的原料</h1>`)
	b.WriteString(`<p class="showcase-lead">以下是被勾选进入报告的那几条：每条都带着一句原话和一条起好的钩子。它们还不是成品——文案和图片尚未制作——但离成品只差最后一步。</p>`)
	for _, c := range insights {
		fmt.Fprintf(&b, `<div class="showcase-item"><div class="showcase-tag">%s｜%s</div>`, esc(c.Type), esc(c.Topic))
		if c.Quote != "" {
			fmt.Fprintf(&b, `<div class="showcase-quote">原话：“%s”</div>`, esc(c.Quote))
		}
		if c.Hook != "" {
			fmt.Fprintf(&b, `<div class="showcase-hook">已写好的%s钩子：“%s”</div>`, esc(c.HookKind), esc(c.Hook))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

// showcaseComplianceHTML 合规展台。
func (r *Renderer) showcaseComplianceHTML(items []ComplianceCandidate) string {
	var b strings.Builder
	b.WriteString(`<div class="showcase"><h1>合规 · 风险识别（展台）</h1>`)
	b.WriteString(`<p class="showcase-lead">以下是被勾选进入报告的预警：每条都带着医生原话。它们还不是处罚依据——核实决定由你们来做——但证据已经被逐句留好了。</p>`)
	for _, c := range items {
		fmt.Fprintf(&b, `<div class="showcase-item"><div class="showcase-tag">%s</div>`, esc(c.RiskLabel))
		if c.Quote != "" {
			fmt.Fprintf(&b, `<div class="showcase-quote">原话：“%s”</div>`, esc(c.Quote))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

// showcaseFollowupHTML 回访展台。
func (r *Renderer) showcaseFollowupHTML(items []FollowupCandidate) string {
	var b strings.Builder
	b.WriteString(`<div class="showcase"><h1>回访 · 随访话术（展台）</h1>`)
	b.WriteString(`<p class="showcase-lead">以下是被勾选进入报告的任务：每条都写好了电话接通后要说的每一句话，连医生的名字和患者的担心都写在里面。目前一通都还没拨。</p>`)
	for _, c := range items {
		fmt.Fprintf(&b, `<div class="showcase-item"><div class="showcase-tag">%s</div>`, esc(c.Title))
		if c.Script != "" {
			fmt.Fprintf(&b, `<div class="showcase-hook">话术：“%s”</div>`, esc(c.Script))
		}
		b.WriteString(`</div>`)
	}
	b.WriteString(`</div>`)
	return b.String()
}

// showcaseEmptyHTML 未激活分支的展台灰字提示。
func (r *Renderer) showcaseEmptyHTML(text string) string {
	return fmt.Sprintf(`<div class="showcase"><p class="showcase-lead" style="text-align:center">%s</p></div>`, esc(text))
}
