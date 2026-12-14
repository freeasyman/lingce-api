package content

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
)

// 公众号文章的视觉能力，对齐 handraw 的两个设计模式：
//
//	§5 封面模式：提炼摘要 → 推算受众 → 系统匹配一套风格+配色 → 隐喻先行、主标题大、小字少 → 2.35:1
//	§6 批量插图模式：编辑级点位决策（2–5 处）→ 全篇单风格单色 → 4:3 → 带锚点，供正文自动回填
const (
	articlePromptCodeCover      = "content_article_cover"
	articlePromptCodeInsertPlan = "content_article_insert_plan"
)

const articleCoverFallbackSystem = `你是医疗新媒体视觉总监。给一篇公众号文章设计一张高点击封面。
只返回 JSON，不要解释。`

const articleCoverFallbackUser = `【文章全文】
{{copy_block}}

【已定画风】{{style}}
【已定主题色】{{color}}

【封面要求】
1. 先提炼：200 字以内的核心论点/主线（summary）
2. 再推算受众：谁会点开这篇、他们此刻的处境与诉求（audience）
3. 再找一个视觉隐喻：把核心论点变成可一眼读懂的图像（metaphor）
4. 最后写一条可直接送进图片模型的中英双语提示词（prompt）：
   - 画幅 2.35:1 横版，画面必须满版：主体与背景铺满整幅，禁止左右留白条、
     禁止色带、禁止加边框、禁止把一张方形照片居中摆在背景上
   - 人物/场景按横向构图展开（半身横置、环境向左右延展），主体占满画面宽度
   - 主标题（用文章标题，不要改写）放在画面中部偏上的文字安全区内：
     文字不要贴边，但背景画面仍是满版；小字很少或没有
   - 不要出现机构 logo、二维码、水印

只返回 JSON：
{"summary":"…","audience":"…","metaphor":"…","prompt":"…"}`

const articleInsertPlanFallbackSystem = `你是医疗新媒体视觉编辑。为一篇公众号文章规划插图点位。
只返回 JSON，不要解释。`

const articleInsertPlanFallbackUser = `【文章结构】
{{copy_block}}

【已定画风】{{style}}
【已定主题色】{{color}}

【规划要求】
1. 不要每段都插图：只挑 2–5 个最能产生视觉共鸣的关键拐点
   （开篇立意、抽象隐喻、概念解析、流程推演、收尾升华）。
2. 全篇锁定同一套画风与主题色，风格统一。
3. 每张 4:3，且标明插到哪一节之后（anchor_index 从 0 开始）。
4. 每张给出：定位（kind）、视觉构思（idea）、中英双语提示词（prompt）。

只返回 JSON：
{"images":[{"anchor_index":0,"kind":"editorial illustration","idea":"…","prompt":"…"}]}`

// ArticleCoverRequest 生成公众号封面（§5）。
type ArticleCoverRequest struct {
	Form      string          `json:"form"`
	Copy      json.RawMessage `json:"copy"`
	StyleCode string          `json:"style_code,omitempty"`
	ColorCode string          `json:"color_code,omitempty"`
}

// ArticleCoverResult 封面结果：摘要、受众、隐喻、提示词、尺寸。
type ArticleCoverResult struct {
	Summary   string    `json:"summary"`
	Audience  string    `json:"audience"`
	Metaphor  string    `json:"metaphor"`
	Prompt    string    `json:"prompt"`
	ImageSize string    `json:"image_size"`
	Plan      StylePlan `json:"style_plan"`
}

// ArticleCover 按 §5 生成封面提示词：系统自动匹配一套风格+配色（可用入参覆盖），
// 隐喻先行、2.35:1、主标题大。前端拿到 prompt 后直接出图。
func (s *Service) ArticleCover(ctx context.Context, tenantID int64, req ArticleCoverRequest) (*ArticleCoverResult, error) {
	form := normalizeFormCode(req.Form)
	if form == "" {
		form = "article"
	}
	all, err := s.loadStyleCandidates(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	styles, _, colors := splitCandidates(all)
	plan := StylePlan{StyleCode: strings.TrimSpace(req.StyleCode), ColorCode: strings.TrimSpace(req.ColorCode)}
	if plan.StyleCode == "" || plan.ColorCode == "" {
		// 系统自动匹配一套（§5：从全库匹配最契合的组合）
		rec, rerr := s.RecommendStyleCandidates(ctx, tenantID, StyleRecommendRequest{Form: form, Copy: req.Copy, Count: 1})
		if rerr != nil {
			slog.Warn("article cover: recommend failed, fallback to first candidate", "error", rerr)
		}
		if len(rec.Candidates) > 0 {
			if plan.StyleCode == "" {
				plan.StyleCode = rec.Candidates[0].StyleCode
			}
			if plan.ColorCode == "" {
				plan.ColorCode = rec.Candidates[0].ColorCode
			}
		}
	}
	style := resolveStyleCandidate(styles, plan.StyleCode, "")
	if style == nil {
		return nil, NewBizError("style_not_found", "没有可用的画风，请先在样式目录里配置")
	}
	color := resolveColorCandidate(colors, plan.ColorCode, "")
	if color == nil && len(colors) > 0 {
		color = &colors[0]
	}
	copyBlock, err := s.styleCopyBlock(ctx, tenantID, 0, req.Copy)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{
		"copy_block": copyBlock,
		"style":      fmt.Sprintf("%s（%s）｜特征：%s", style.Code, style.Name, style.Traits),
		"color":      colorLabel(color),
	}
	obj, _, err := s.styleLLMCall(ctx, tenantID, articlePromptCodeCover, vars, articleCoverFallbackSystem, articleCoverFallbackUser)
	if err != nil {
		return nil, err
	}
	res := &ArticleCoverResult{
		Summary:   strings.TrimSpace(str(obj["summary"])),
		Audience:  strings.TrimSpace(str(obj["audience"])),
		Metaphor:  strings.TrimSpace(str(obj["metaphor"])),
		Prompt:    strings.TrimSpace(str(obj["prompt"])),
		ImageSize: articleCoverSize,
		Plan:      StylePlan{StyleCode: style.Code, StyleName: style.Name, ColorCode: "", ColorName: "自动配色"},
	}
	if color != nil {
		res.Plan.ColorCode, res.Plan.ColorName = color.Code, color.Name
	}
	if res.Prompt == "" {
		return nil, fmt.Errorf("article cover returned empty prompt")
	}
	// 图上文字由服务端兜底注入标题，避免模型漏掉主标题
	if !strings.Contains(res.Prompt, "图上文字") {
		res.Prompt = res.Prompt + "\n图上文字：只写文章主标题，字大、居中，不加副标题和小字。"
	}
	return res, nil
}

// ArticleInlinePlanRequest 规划文章插图点位（§6）。
type ArticleInlinePlanRequest struct {
	Copy      json.RawMessage `json:"copy"`
	StyleCode string          `json:"style_code,omitempty"`
	ColorCode string          `json:"color_code,omitempty"`
	MaxImages int             `json:"max_images,omitempty"`
}

// ArticleInlineImage 一个插图点位。
type ArticleInlineImage struct {
	AnchorIndex int    `json:"anchor_index"`
	Kind        string `json:"kind"`
	Idea        string `json:"idea"`
	Prompt      string `json:"prompt"`
}

// ArticleInlinePlanResult 插图规划结果（含统一风格）。
type ArticleInlinePlanResult struct {
	Images []ArticleInlineImage `json:"images"`
	Plan   StylePlan            `json:"style_plan"`
}

// ArticleInlinePlan 按 §6 规划 2–5 个插图点位，全篇单风格单色、4:3。
func (s *Service) ArticleInlinePlan(ctx context.Context, tenantID int64, req ArticleInlinePlanRequest) (*ArticleInlinePlanResult, error) {
	all, err := s.loadStyleCandidates(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	styles, _, colors := splitCandidates(all)
	plan := StylePlan{StyleCode: strings.TrimSpace(req.StyleCode), ColorCode: strings.TrimSpace(req.ColorCode)}
	if plan.StyleCode == "" || plan.ColorCode == "" {
		rec, rerr := s.RecommendStyleCandidates(ctx, tenantID, StyleRecommendRequest{Form: "article", Copy: req.Copy, Count: 1})
		if rerr != nil {
			slog.Warn("article inline: recommend failed", "error", rerr)
		}
		if len(rec.Candidates) > 0 {
			if plan.StyleCode == "" {
				plan.StyleCode = rec.Candidates[0].StyleCode
			}
			if plan.ColorCode == "" {
				plan.ColorCode = rec.Candidates[0].ColorCode
			}
		}
	}
	style := resolveStyleCandidate(styles, plan.StyleCode, "")
	if style == nil {
		return nil, NewBizError("style_not_found", "没有可用的画风，请先在样式目录里配置")
	}
	color := resolveColorCandidate(colors, plan.ColorCode, "")
	if color == nil && len(colors) > 0 {
		color = &colors[0]
	}
	copyBlock, err := s.styleCopyBlock(ctx, tenantID, 0, req.Copy)
	if err != nil {
		return nil, err
	}
	vars := map[string]string{
		"copy_block": copyBlock,
		"style":      fmt.Sprintf("%s（%s）｜特征：%s", style.Code, style.Name, style.Traits),
		"color":      colorLabel(color),
	}
	obj, _, err := s.styleLLMCall(ctx, tenantID, articlePromptCodeInsertPlan, vars, articleInsertPlanFallbackSystem, articleInsertPlanFallbackUser)
	if err != nil {
		return nil, err
	}
	raw, _ := obj["images"].([]any)
	maxN := req.MaxImages
	if maxN <= 0 || maxN > 5 {
		maxN = 5
	}
	out := make([]ArticleInlineImage, 0, len(raw))
	for _, it := range raw {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		img := ArticleInlineImage{
			AnchorIndex: int(numOf(m["anchor_index"])),
			Kind:        strings.TrimSpace(str(m["kind"])),
			Idea:        strings.TrimSpace(str(m["idea"])),
			Prompt:      strings.TrimSpace(str(m["prompt"])),
		}
		if img.AnchorIndex < 0 {
			img.AnchorIndex = 0
		}
		if img.Prompt == "" {
			continue
		}
		out = append(out, img)
		if len(out) >= maxN {
			break
		}
	}
	if len(out) < 2 {
		return nil, fmt.Errorf("article insert plan returned %d images (need >=2)", len(out))
	}
	res := &ArticleInlinePlanResult{Images: out, Plan: StylePlan{StyleCode: style.Code, StyleName: style.Name, ColorName: "自动配色"}}
	if color != nil {
		res.Plan.ColorCode, res.Plan.ColorName = color.Code, color.Name
	}
	return res, nil
}

// numOf 把 JSON 里的数字（float64/int）转成 int。
func numOf(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	}
	return 0
}
