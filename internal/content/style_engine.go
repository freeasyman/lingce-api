package content

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// 出图样式引擎：候选池（画风 / 版式 / 配色）→ 智能推荐 → 逐图生图提示词。
//
// 设计文档：docs/content-center/出图样式系统-开发定稿-2026-11-30.md
// 系统提示词：recording_analysis_prompts.code = content_style_recommend / content_style_prompts
// 候选池：content_style_templates（tenant_id = 0 平台级，type = style|layout|color）
//
// 三条铁律（与产品定稿一致）：
//  1. 提示词里绝不出现编号（模型写出来的也要在代码里剥掉）；
//  2. 组内风格锁死：一次生成的所有图必须同画风、同配色；
//  3. 海报与朋友圈不带版式；图文卡必须带版式。

const (
	stylePromptCodeRecommend = "content_style_recommend"
	stylePromptCodePrompts   = "content_style_prompts"

	styleCandidateStyle  = "style"
	styleCandidateLayout = "layout"
	styleCandidateColor  = "color"

	styleSizePortrait = "1328x1770"
	// 公众号文章：封面 2.35:1（首图规范），内图 4:3
	articleCoverSize  = "1200x510"
	articleInlineSize = "1024x768"
	styleSizeSquare   = "1024x1024"

	styleCandidateCacheTTL = 5 * time.Minute
	styleRefCacheTTL       = 30 * time.Minute
	styleMaxPrompts        = 12
)

// ---------------------------------------------------------------------------
// 数据结构
// ---------------------------------------------------------------------------

// StyleCandidate 一条样式候选（来自 content_style_templates）。
type StyleCandidate struct {
	ID           int64
	Type         string
	Name         string
	ReferenceURL string
	OSSKey       string
	Code         string
	NameEN       string
	Traits       string
	Prompt       string // 版式候选的完整版式说明
	Motto        string
	NeedRef      bool
	Group        string
	Scenes       int // 版式：这张图要求几个独立场景（>1 为叙事分镜，组图不用）
}

// StyleCatalog 候选池（前端「自己组合」用）。
type StyleCatalog struct {
	Enabled bool               `json:"enabled"`
	Styles  []StyleCatalogItem `json:"styles"`
	Layouts []StyleCatalogItem `json:"layouts"`
	Colors  []StyleCatalogItem `json:"colors"`
}

// StyleCatalogItem 候选池里的一项（给前端渲染图片卡）。
type StyleCatalogItem struct {
	Code     string `json:"code"`
	Name     string `json:"name"`
	NameEN   string `json:"name_en,omitempty"`
	Group    string `json:"group,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	NeedRef  bool   `json:"need_ref,omitempty"`
	Motto    string `json:"motto,omitempty"`
	// SolidBg 这套画风能否做大面积实色底（品牌色"主色档"用）。
	SolidBg bool `json:"solid_bg,omitempty"`
}

// StylePlan 一套样式组合。
type StylePlan struct {
	StyleCode  string `json:"style_code"`
	StyleName  string `json:"style_name"`
	ColorCode  string `json:"color_code"`
	ColorName  string `json:"color_name"`
	LayoutCode string `json:"layout_code,omitempty"`
	LayoutName string `json:"layout_name,omitempty"`
	Reason     string `json:"reason"`
}

// StyleRecommendRequest 推荐请求。
type StyleRecommendRequest struct {
	Form         string          `json:"form"`
	TopicID      int64           `json:"topic_id"`
	Copy         json.RawMessage `json:"copy"`
	Count        int             `json:"count"`
	AvoidStyles  []string        `json:"avoid_styles"`
	AvoidLayouts []string        `json:"avoid_layouts"`
	AvoidColors  []string        `json:"avoid_colors"`
	UserNote     string          `json:"user_note"`
}

// StyleRecommendResult 推荐结果（3 个候选，第一个为推荐）。
type StyleRecommendResult struct {
	Enabled    bool        `json:"enabled"`
	Candidates []StylePlan `json:"candidates"`
}

// StylePromptsRequest 逐图提示词请求。
type StylePromptsRequest struct {
	Form       string          `json:"form"`
	TopicID    int64           `json:"topic_id"`
	Copy       json.RawMessage `json:"copy"`
	StyleCode  string          `json:"style_code"`
	ColorCode  string          `json:"color_code"`
	LayoutCode string          `json:"layout_code"`
	Count      int             `json:"count"`
	// 医生形象要求：right=右侧半身像 left=左侧半身像 corner=右下角头像；空=不放医生
	DoctorPosition string `json:"doctor_position,omitempty"`
}

// StylePromptsResult 逐图提示词结果。
type StylePromptsResult struct {
	Prompts   []string  `json:"prompts"`
	ImageSize string    `json:"image_size"`
	NeedRef   bool      `json:"need_ref"`
	RefURL    string    `json:"ref_url,omitempty"`
	Plan      StylePlan `json:"style_plan"`
}

// ---------------------------------------------------------------------------
// 开关（按机构白名单 + 全局 kill switch）
// ---------------------------------------------------------------------------

// SetStyleDisabledTenants 解析 CONTENT_STYLE_DISABLED_TENANTS（黑名单）：
// 默认全开；某家机构出问题时只关这一家，不影响其他机构。
func (s *Service) SetStyleDisabledTenants(raw string) {
	raw = strings.TrimSpace(raw)
	s.styleTenantMu.Lock()
	defer s.styleTenantMu.Unlock()
	for _, part := range strings.Split(raw, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			s.styleDisabledTenants[id] = true
		}
	}
}

// SetStyleEnabledTenants 解析 CONTENT_STYLE_ENABLED_TENANTS：
//
//	"" / "*"  → 全开（默认，便于开发与联调）
//	"none"    → 全关（kill switch）
//	"4,5"     → 仅这些租户
func (s *Service) SetStyleEnabledTenants(raw string) {
	raw = strings.TrimSpace(raw)
	s.styleTenantMu.Lock()
	defer s.styleTenantMu.Unlock()
	s.styleAllEnabled = false
	s.styleEnabledTenants = map[int64]bool{}
	if s.styleDisabledTenants == nil {
		s.styleDisabledTenants = map[int64]bool{}
	}
	switch {
	case raw == "none":
		// 全关
	case raw == "" || raw == "*":
		s.styleAllEnabled = true
	default:
		for _, part := range strings.Split(raw, ",") {
			if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
				s.styleEnabledTenants[id] = true
			}
		}
	}
}

// styleFeatureEnabled 判断某机构是否已开放出图样式。
func (s *Service) styleFeatureEnabled(tenantID int64) bool {
	s.styleTenantMu.RLock()
	defer s.styleTenantMu.RUnlock()
	if s.styleDisabledTenants[tenantID] {
		return false
	}
	return s.styleAllEnabled || s.styleEnabledTenants[tenantID]
}

// ---------------------------------------------------------------------------
// 候选池
// ---------------------------------------------------------------------------

type styleCatalogCacheEntry struct {
	candidates []StyleCandidate
	expiresAt  time.Time
	version    string
}

var styleCatalogCache sync.Map // key: tenantID -> styleCatalogCacheEntry

// styleCatalogVersion 候选池指纹：表里一改就变，用来让进程内缓存自动失效
// （运营在库里改候选/改名后不需要重启服务）。
func (s *Service) styleCatalogVersion(ctx context.Context, tenantID int64) string {
	var total int64
	var latest string
	err := s.store.pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(max(updated_at)::text, '')
		FROM content_style_templates
		WHERE tenant_id IN (0, $1) AND type IN ('style','layout','color')`, tenantID).Scan(&total, &latest)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%s", total, latest)
}

// loadStyleCandidates 读取候选池（平台级 + 机构自定义），5 分钟进程内缓存，
// 但表数据一改（版本指纹变化）立即失效。
func (s *Service) loadStyleCandidates(ctx context.Context, tenantID int64) ([]StyleCandidate, error) {
	version := s.styleCatalogVersion(ctx, tenantID)
	if v, ok := styleCatalogCache.Load(tenantID); ok {
		if entry, ok := v.(styleCatalogCacheEntry); ok && time.Now().Before(entry.expiresAt) && entry.version == version {
			return entry.candidates, nil
		}
	}
	tpls, err := s.store.listStyleTemplates(ctx, tenantID, "")
	if err != nil {
		return nil, fmt.Errorf("load style candidates: %w", err)
	}
	out := make([]StyleCandidate, 0, len(tpls))
	for _, t := range tpls {
		switch t.Type {
		case styleCandidateStyle, styleCandidateLayout, styleCandidateColor:
		default:
			continue
		}
		cand := StyleCandidate{ID: t.ID, Type: t.Type, Name: t.Name, ReferenceURL: t.ReferenceURL}
		var meta struct {
			Code    string `json:"code"`
			NameEN  string `json:"name_en"`
			Traits  string `json:"traits"`
			Prompt  string `json:"prompt"`
			Motto   string `json:"motto"`
			NeedRef bool   `json:"need_ref"`
			Group   string `json:"group"`
			OSSKey  string `json:"oss_key"`
			Scenes  int    `json:"scenes"`
		}
		if len(t.ExtractedStyle) > 0 {
			_ = json.Unmarshal(t.ExtractedStyle, &meta)
		}
		cand.Code = strings.TrimSpace(meta.Code)
		cand.NameEN = strings.TrimSpace(meta.NameEN)
		cand.Traits = strings.TrimSpace(meta.Traits)
		cand.Prompt = strings.TrimSpace(meta.Prompt)
		cand.Motto = strings.TrimSpace(meta.Motto)
		cand.Group = strings.TrimSpace(meta.Group)
		cand.OSSKey = strings.TrimSpace(meta.OSSKey)
		cand.Scenes = meta.Scenes
		if cand.Code == "" {
			cand.Code = t.Name
		}
		// 垫图判定：显式 need_ref 或 画风特征过短（<30 字）都必须垫图。
		cand.NeedRef = meta.NeedRef || (cand.Type == styleCandidateStyle && len([]rune(cand.Traits)) < 30)
		// 组图候选过滤：scenes>1 的版式要求一张图多个独立场景，
		// 而图文卡/海报/朋友圈是"一卡一场景"，套用会导致其余场景内容被模型自创。
		if cand.Type == styleCandidateLayout && cand.Scenes > 1 {
			continue
		}
		out = append(out, cand)
	}
	styleCatalogCache.Store(tenantID, styleCatalogCacheEntry{candidates: out, expiresAt: time.Now().Add(styleCandidateCacheTTL), version: version})
	return out, nil
}

func splitCandidates(all []StyleCandidate) (styles, layouts, colors []StyleCandidate) {
	for _, c := range all {
		switch c.Type {
		case styleCandidateStyle:
			styles = append(styles, c)
		case styleCandidateLayout:
			layouts = append(layouts, c)
		case styleCandidateColor:
			colors = append(colors, c)
		}
	}
	return
}

// styleImageSize 按形式决定出图尺寸：朋友圈 1:1，其余 3:4。
func styleImageSize(form string) string {
	if normalizeFormCode(form) == "moments" {
		return styleSizeSquare
	}
	return styleSizePortrait
}

// formUsesLayout 只有图文卡（小红书组图）用版式；海报、朋友圈、文章、口播、分镜都不用。
// formUsesLayout 单图形式都用版式（版式池全是 scenes=1 的单图版式）：
// 图文 / 文章（封面+内图）/ 海报 / 朋友圈。
// 分镜固定"速写"线稿、口播无图，不用版式。
func formUsesLayout(form string) bool {
	switch normalizeFormCode(form) {
	case "graphic", "article", "poster", "moments":
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 提示词块渲染
// ---------------------------------------------------------------------------

// renderCandidatesBlock 把候选池渲染成给模型看的清单。
func renderCandidatesBlock(all []StyleCandidate, form string) string {
	styles, layouts, colors := splitCandidates(all)
	var b strings.Builder
	b.WriteString("【画风候选】\n")
	for _, c := range styles {
		ref := "写特征即可"
		if c.NeedRef {
			ref = "必须垫参考图"
		}
		b.WriteString(fmt.Sprintf("- %s（%s）：%s｜垫图：%s\n", c.Code, c.Name, c.Traits, ref))
	}
	if formUsesLayout(form) && len(layouts) > 0 {
		b.WriteString("\n【版式候选】\n")
		for _, c := range layouts {
			b.WriteString(fmt.Sprintf("- %s（%s）：%s\n", c.Code, c.Name, c.Prompt))
		}
	}
	b.WriteString("\n【配色候选】\n")
	for _, c := range colors {
		b.WriteString(fmt.Sprintf("- %s（%s）：%s\n", c.Code, c.Name, c.Motto))
	}
	return b.String()
}

// styleCopyBlock 渲染文稿内容块：优先用调用方传来的 draft JSON，否则读选题简报。
func (s *Service) styleCopyBlock(ctx context.Context, tenantID, topicID int64, copy json.RawMessage) (string, error) {
	if len(copy) > 0 && string(copy) != "null" && string(copy) != "{}" {
		var buf bytes.Buffer
		if err := json.Indent(&buf, copy, "", "  "); err != nil {
			return string(copy), nil
		}
		return buf.String(), nil
	}
	if topicID <= 0 {
		return "", NewBizError("topic_required", "缺少选题或文稿内容")
	}
	brief, err := s.store.fetchTopicBrief(ctx, tenantID, topicID)
	if err != nil {
		return "", err
	}
	if isEmptyBriefJSON(brief) {
		brief = s.manualTopicFallbackBrief(ctx, tenantID, topicID)
	}
	return brief, nil
}

// ---------------------------------------------------------------------------
// 文本模型调用
// ---------------------------------------------------------------------------

// styleLLMCall 用样式提示词模块调用文本模型，返回解析后的 JSON 对象。
func (s *Service) styleLLMCall(ctx context.Context, tenantID int64, code string, vars map[string]string, fallbackSystem, fallbackUser string) (map[string]any, string, error) {
	if s.llmClient == nil {
		return nil, "no_llm", fmt.Errorf("llm gateway is not configured")
	}
	systemPrompt, systemSource := s.resolvePromptByCodeWithSource(ctx, tenantID, code, fallbackSystem)
	userTemplate, userSource := s.resolvePromptUserTemplateWithSource(ctx, code, fallbackUser)
	// 显式记录提示词来源：改规则时若 DB 有覆盖，代码里的兜底不会生效，这里能一眼看出
	slog.Info("style prompt source", "code", code, "tenant", tenantID, "system", systemSource, "user", userSource)
	userPrompt := userTemplate
	for k, v := range vars {
		userPrompt = strings.ReplaceAll(userPrompt, "{{"+k+"}}", v)
	}
	for strings.Contains(userPrompt, "\n\n\n") {
		userPrompt = strings.ReplaceAll(userPrompt, "\n\n\n", "\n\n")
	}

	origin := systemSource + "|" + userSource
	selectedModel, err := s.resolveLLMModelConfig(ctx, tenantID, []string{code, "content_generation", "chat"})
	if err != nil {
		return nil, origin, fmt.Errorf("resolve llm config for style: %w", err)
	}
	llmReq := llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  contentCallerModule("content_style"),
		FunctionType:  selectedModel.FunctionType,
		Provider:      selectedModel.Provider,
		ModelCode:     selectedModel.ModelCode,
		Billing:       newBillingMetadata("content", "content_style", 0, "content_style", code),
		Messages: []llmgateway.Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: strings.TrimSpace(userPrompt)},
		},
	}
	applyModelParamsToLLMRequest(&llmReq, selectedModel.ModelParams)
	if llmReq.Params == nil {
		llmReq.Params = &llmgateway.Params{}
	}
	if llmReq.Params.TimeoutSeconds == 0 {
		llmReq.Params.TimeoutSeconds = 180
	}
	resp, err := s.llmClient.TextInference(ctx, llmReq)
	if err != nil {
		return nil, origin, fmt.Errorf("style inference: %w", err)
	}
	obj, err := extractJSONObject(resp.Content)
	return obj, origin, err
}

const styleRecommendFallbackSystem = `你是医疗新媒体视觉总监。根据文稿内容，在给定候选集里实时推荐最合适的【画风 + 配色（+ 版式）】组合。
严禁维护或套用任何"主题关键词→固定编号"的静态映射；每次都要结合内容的语境、气质与视觉隐喻重新判断。
推荐理由要具体，说明该画风的笔触/质感与该配色的情绪如何传达这条内容。
只返回 JSON，不要解释。`

const styleRecommendFallbackUser = `【形式】{{form}}（graphic=图文卡 / article=公众号文章 / poster=知识海报 / moments=朋友圈 / script=口播稿 / storyboard=分镜）
【图位数量】{{count}}
【文稿内容】
{{copy_block}}
【候选集】
{{candidates}}
【本轮需要排除的】{{avoid}}
【客户偏好】{{user_note}}

【输出要求】只返回一个 JSON：
{"candidates":[{"style":"画风编号","style_name":"画风中文名","color":"配色编号","color_name":"配色中文名","layout":"版式编号或空字符串","layout_name":"版式中文名或空字符串","reason":"一句具象化理由"}]}
要求：
1. candidates 必须返回 3 个不同组合，第一个是最推荐的；
2. graphic（图文卡）/ article（文章）/ poster（海报）/ moments（朋友圈）必须给 layout，且必须来自上面的【版式候选】；
   只有候选集里没有【版式候选】时（分镜/口播）才允许 layout 为空字符串；
3. 编号必须来自上面的候选集，不得自造；不得使用"排除"里的组合。`

const stylePromptsFallbackSystem = `你是医疗新媒体视觉总监兼生图提示词工程师。按给定的画风、配色、版式，为每张图写出可直接送入图片模型的完整提示词。
规则：提示词以「风格名称：」开头；主题色写自然语言名（中文+英文），严禁出现任何编号（如 FE-061、C-01、SC-016）；
按激活政策写核心风格特征或标注使用参考图；图文模式末尾逐字追加图文一体固定后缀；只返回 JSON。`

const stylePromptsFallbackUser = `【形式】{{form}}
【图位数量】{{count}}
【图位约定】article（公众号文章）：第 1 条提示词是封面（2.35:1 横版，标题与主体放在中间安全区，左右留边，避免分享时被裁成 1:1 切掉），其余按章节顺序是内图（4:3）。poster（知识海报）：单张 3:4；图上文字=主标题（最醒目）+副标题（若有）+文稿内容段的每个小标题（heading，逐字保留，按段落顺序排布）；画面主体=把文稿所有内容段的 visual 合并成一个统一场景（可以是"一个主画面+小配图"的分区排布），任何一段的 visual 都不得省略；内容段正文（body）不画进图，只用于理解 visual。graphic/moments：每个图位对应一张卡，图上文字=该卡的 card_title（逐字保留），画面主体=该卡 image_prompt 的画面描述，逐卡一一对应、不得张冠李戴、不得混用其它卡的内容。
【已选画风】{{style}}
【已选配色】{{color}}
【已选版式】{{layout}}
【文稿内容】
{{copy_block}}
{{org_knowledge}}
{{brand_assets}}
{{hard_rules}}

【输出要求】只返回一个 JSON：
{"style":"画风编号","color":"配色编号","layout":"版式编号或空字符串","reason":"一句理由","prompts":["第1张完整提示词","...共 {{count}} 条"]}
要求：
1. prompts 条数严格等于图位数量；
2. 每条都遵守上面的提示词规则；同一批图风格必须一致；
3. 海报与朋友圈不要出现版式说明；图文卡必须包含版式说明；
4. 不要把编号写进任何一条提示词；
5. 文稿里的「画面主体/visual」和「图上文字」必须严格按图位约定保留，不能省略、不能换成你自己的想象；
6. 一张图只画一个场景。画面可以分区（左文右图、上下分区、主图+小配图），但严禁把一张图分成多个独立场景（如四格漫画）、严禁出现「第一格/第二格」这类按格切分的写法；
7. 图上文字只允许来自文稿（title/subtitle/card_title/heading），严禁自行添加文稿里没有的文字（医生姓名、职称、机构名、口号、水印、落款）；机构名、医生名、logo、二维码由系统叠加，不在提示词里生成。`

// ---------------------------------------------------------------------------
// 推荐
// ---------------------------------------------------------------------------

// RecommendStyleCandidates 智能推荐 3 个样式组合。
func (s *Service) RecommendStyleCandidates(ctx context.Context, tenantID int64, req StyleRecommendRequest) (*StyleRecommendResult, error) {
	if !s.styleFeatureEnabled(tenantID) {
		return nil, &BizError{Code: "content_style_disabled", Message: "出图样式功能未对该机构开放", Status: http.StatusForbidden}
	}
	form := normalizeFormCode(req.Form)
	if form == "" {
		return nil, NewBizError("form_required", "缺少内容形式")
	}
	all, err := s.loadStyleCandidates(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, NewBizError("style_catalog_empty", "样式候选集为空，请先初始化候选池")
	}
	copyBlock, err := s.styleCopyBlock(ctx, tenantID, req.TopicID, req.Copy)
	if err != nil {
		return nil, err
	}
	count := req.Count
	if count <= 0 {
		count = 1
	}
	vars := map[string]string{
		"form":       form,
		"count":      strconv.Itoa(count),
		"copy_block": copyBlock,
		"candidates": renderCandidatesBlock(all, form),
		"avoid":      renderAvoidBlock(req.AvoidStyles, req.AvoidLayouts, req.AvoidColors),
		"user_note":  strings.TrimSpace(req.UserNote),
	}
	obj, promptOrigin, err := s.styleLLMCall(ctx, tenantID, stylePromptCodeRecommend, vars, styleRecommendFallbackSystem, styleRecommendFallbackUser)
	if err != nil {
		return nil, err
	}
	plans := parseStylePlans(obj, all, form)
	if len(plans) == 0 {
		return nil, fmt.Errorf("style recommend returned no valid candidate (prompt_source=%s)", promptOrigin)
	}
	// 过滤掉被排除的组合；若全被排除则退回原始结果。
	filtered := filterAvoided(plans, req.AvoidStyles, req.AvoidLayouts, req.AvoidColors)
	if len(filtered) > 0 {
		plans = filtered
	}
	if len(plans) > 3 {
		plans = plans[:3]
	}
	return &StyleRecommendResult{Enabled: true, Candidates: plans}, nil
}

func renderAvoidBlock(styles, layouts, colors []string) string {
	var parts []string
	if len(styles) > 0 {
		parts = append(parts, "画风 "+strings.Join(styles, "、"))
	}
	if len(layouts) > 0 {
		parts = append(parts, "版式 "+strings.Join(layouts, "、"))
	}
	if len(colors) > 0 {
		parts = append(parts, "配色 "+strings.Join(colors, "、"))
	}
	if len(parts) == 0 {
		return "（无）"
	}
	return strings.Join(parts, "；")
}

func filterAvoided(plans []StylePlan, styles, layouts, colors []string) []StylePlan {
	avoidStyle := toSet(styles)
	avoidLayout := toSet(layouts)
	avoidColor := toSet(colors)
	out := make([]StylePlan, 0, len(plans))
	for _, p := range plans {
		if avoidStyle[p.StyleCode] || avoidColor[p.ColorCode] {
			continue
		}
		if p.LayoutCode != "" && avoidLayout[p.LayoutCode] {
			continue
		}
		out = append(out, p)
	}
	return out
}

func toSet(in []string) map[string]bool {
	out := make(map[string]bool, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out[v] = true
		}
	}
	return out
}

// parseStylePlans 解析模型返回的 candidates，并把编号/名称校正到候选池。
func parseStylePlans(obj map[string]any, all []StyleCandidate, form string) []StylePlan {
	rawList, _ := obj["candidates"].([]any)
	if len(rawList) == 0 {
		// 兼容模型只返回单个组合的情况
		if _, ok := obj["style"]; ok {
			rawList = []any{obj}
		}
	}
	styles, layouts, colors := splitCandidates(all)
	out := make([]StylePlan, 0, len(rawList))
	for _, raw := range rawList {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		plan := StylePlan{
			StyleCode:  str(item["style"]),
			StyleName:  str(item["style_name"]),
			ColorCode:  str(item["color"]),
			ColorName:  str(item["color_name"]),
			LayoutCode: str(item["layout"]),
			LayoutName: str(item["layout_name"]),
			Reason:     strings.TrimSpace(str(item["reason"])),
		}
		style := resolveStyleCandidate(styles, plan.StyleCode, plan.StyleName)
		if style == nil {
			continue
		}
		color := resolveColorCandidate(colors, plan.ColorCode, plan.ColorName)
		if color == nil {
			continue
		}
		plan.StyleCode, plan.StyleName = style.Code, style.Name
		plan.ColorCode, plan.ColorName = color.Code, color.Name
		if formUsesLayout(form) {
			layout := resolveLayoutCandidate(layouts, plan.LayoutCode, plan.LayoutName)
			if layout == nil {
				// 版式没解析出来只降级为"自动版式"，不整条丢弃（否则候选被清空 → 500）
				slog.Warn("style plan layout unresolved, fallback to auto",
					"form", form, "layout_raw", plan.LayoutCode, "layout_name", plan.LayoutName)
				plan.LayoutCode, plan.LayoutName = "", ""
			} else {
				plan.LayoutCode, plan.LayoutName = layout.Code, layout.Name
			}
		} else {
			plan.LayoutCode, plan.LayoutName = "", ""
		}
		out = append(out, plan)
	}
	return out
}

func str(v any) string {
	if v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

// resolveStyleCandidate 先按编号、再按中文名、再按英文名匹配。
func resolveStyleCandidate(pool []StyleCandidate, code, name string) *StyleCandidate {
	return resolveCandidate(pool, code, name)
}

func resolveColorCandidate(pool []StyleCandidate, code, name string) *StyleCandidate {
	return resolveCandidate(pool, code, name)
}

func resolveLayoutCandidate(pool []StyleCandidate, code, name string) *StyleCandidate {
	return resolveCandidate(pool, code, name)
}

func resolveCandidate(pool []StyleCandidate, code, name string) *StyleCandidate {
	code = strings.TrimSpace(code)
	name = strings.TrimSpace(name)
	// 模型常写成 "SC-025（漫画型社媒卡）" / "SC-025 (漫画型社媒卡)"：拆成 code + name 再匹配
	if code != "" {
		if i := strings.IndexAny(code, "（("); i > 0 {
			inner := strings.TrimRight(code[i:], "）) ")
			inner = strings.TrimLeft(inner, "（( ")
			if name == "" {
				name = strings.TrimSpace(inner)
			}
			code = strings.TrimSpace(code[:i])
		}
	}
	if code != "" {
		for i := range pool {
			if strings.EqualFold(pool[i].Code, code) {
				return &pool[i]
			}
		}
	}
	if name != "" {
		for i := range pool {
			if pool[i].Name == name || strings.EqualFold(pool[i].NameEN, name) {
				return &pool[i]
			}
		}
		// 名称包含匹配（模型常写"佩恩灰（Payne's Grey）"这类）
		for i := range pool {
			if strings.Contains(name, pool[i].Name) || strings.Contains(pool[i].Name, name) {
				return &pool[i]
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 逐图提示词
// ---------------------------------------------------------------------------

// BuildStylePrompts 按选定样式生成逐图提示词。
func (s *Service) BuildStylePrompts(ctx context.Context, tenantID int64, req StylePromptsRequest) (*StylePromptsResult, error) {
	if !s.styleFeatureEnabled(tenantID) {
		return nil, &BizError{Code: "content_style_disabled", Message: "出图样式功能未对该机构开放", Status: http.StatusForbidden}
	}
	form := normalizeFormCode(req.Form)
	if form == "" {
		return nil, NewBizError("form_required", "缺少内容形式")
	}
	all, err := s.loadStyleCandidates(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	styles, layouts, colors := splitCandidates(all)
	if strings.TrimSpace(req.StyleCode) == "" {
		return nil, NewBizError("style_required", "请先选择一款画风")
	}
	style := resolveStyleCandidate(styles, req.StyleCode, "")
	if style == nil {
		return nil, NewBizError("style_not_found", "所选画风已经不可用，请重新选一款")
	}
	// 主题色 / 排版留空表示"自动，不指定"，不是错误。
	var color *StyleCandidate
	colorLabelText := ""
	brandColorName := ""
	if strings.HasPrefix(strings.TrimSpace(req.ColorCode), "brand:") {
		// 品牌色：从机构 logo 提取 + 明度微调（浅/标准/深）
		name, ok := s.resolveBrandColorName(ctx, tenantID, req.ColorCode)
		if !ok {
			return nil, NewBizError("color_not_found", "品牌色已经不可用，请重新提取")
		}
		brandColorName = name
		colorLabelText = name
	} else if strings.TrimSpace(req.ColorCode) != "" {
		color = resolveColorCandidate(colors, req.ColorCode, "")
		if color == nil {
			return nil, NewBizError("color_not_found", "所选主题色已经不可用，请重新选一个")
		}
	}
	var layout *StyleCandidate
	if formUsesLayout(form) && strings.TrimSpace(req.LayoutCode) != "" {
		layout = resolveLayoutCandidate(layouts, req.LayoutCode, "")
		if layout == nil {
			return nil, NewBizError("layout_not_found", "所选排版已经不可用，请重新选一个")
		}
	}
	copyBlock, err := s.styleCopyBlock(ctx, tenantID, req.TopicID, req.Copy)
	if err != nil {
		return nil, err
	}
	count := req.Count
	if count <= 0 {
		count = 1
	}
	if count > styleMaxPrompts {
		count = styleMaxPrompts
	}
	layoutLabel := "（本形式不使用版式）"
	layoutCode := ""
	layoutName := ""
	if layout != nil {
		layoutCode, layoutName = layout.Code, layout.Name
		layoutLabel = fmt.Sprintf("%s（%s）：%s", layout.Code, layout.Name, layout.Prompt)
	}
	vars := map[string]string{
		"form":       form,
		"count":      strconv.Itoa(count),
		"style":      fmt.Sprintf("%s（%s）｜特征：%s｜垫图：%s", style.Code, style.Name, style.Traits, boolLabel(style.NeedRef, "必须", "不需要")),
		"color":      firstNonEmpty(colorLabelText, colorLabel(color)),
		"layout":     layoutLabel,
		"copy_block": copyBlock,
		// 与文稿生成同源：机构知识库 / 品牌素材 / 合规硬规则
		"org_knowledge": s.knowledgeBlock(ctx, tenantID),
		"brand_assets":  s.brandBlock(ctx, tenantID),
		"hard_rules":    contentHardRules,
	}
	obj, _, err := s.styleLLMCall(ctx, tenantID, stylePromptCodePrompts, vars, stylePromptsFallbackSystem, stylePromptsFallbackUser)
	if err != nil {
		return nil, err
	}
	prompts := collectPrompts(obj, count)
	if len(prompts) == 0 {
		return nil, fmt.Errorf("style prompts returned empty")
	}
	prompts = s.normalizePrompts(prompts, style, form, layout)
	// 叠加躲让区：左上角给机构 logo、右下角给二维码（系统后置叠加），
	// 让模型主动把这两块留干净；同时明确禁止它自己画 logo/二维码占位框。
	if form == "poster" || form == "graphic" || form == "moments" {
		for i := range prompts {
			prompts[i] = prompts[i] + "\n" + overlaySafeAreaBlock()
		}
	}
	// 海报：在提示词末尾追加"图上文字逐字清单"，由代码从文稿直接提取，
	// 和模型自由转述的版本形成双保险，把"编辑文案 → 重出图"的口径锁死。
	if form == "poster" {
		if checklist := posterTextChecklist(req.Copy); checklist != "" {
			for i := range prompts {
				prompts[i] = prompts[i] + "\n" + checklist
			}
		}
	}
	// 品牌色：模型常把主题色改写成自己的说法并丢掉色值，
	// 这里强制把「主题色：…」一句换回我们给出的名称 + hex + 描述。
	if brandColorName != "" {
		// 品牌色走与预设配色完全相同的路径：只把「主题色：…」换成简短中文色名，
		// 不额外追加任何段落（附加约束会挤占模型注意力，导致图上文字乱码）。
		for i := range prompts {
			prompts[i] = enforceColorLabel(prompts[i], colorLabelText)
		}
	}
	// 医生形象版面要求：海报/图文/朋友圈共用；位置三档由前端选
	if form == "poster" || form == "graphic" || form == "moments" {
		if block := doctorPlacementBlock(req.DoctorPosition); block != "" {
			for i := range prompts {
				prompts[i] = prompts[i] + "\n" + block
			}
		}
	}

	needRef := style.NeedRef
	refURL := ""
	if needRef {
		refURL = s.styleRefDataURI(ctx, style)
		if refURL == "" {
			// 拿不到参考图就退化为"写特征"，避免整单失败
			needRef = false
			slog.Warn("style reference unavailable, fallback to traits", "style", style.Code)
		}
	}
	if needRef {
		// 垫图必须带隔离声明，否则模型会把参考图的主体/场景照抄进画面。
		for i := range prompts {
			prompts[i] = ensureRefIsolation(prompts[i])
		}
	}
	plan := StylePlan{
		StyleCode: style.Code, StyleName: style.Name,
		ColorCode: "", ColorName: "自动配色",
		LayoutCode: layoutCode, LayoutName: layoutName,
	}
	if color != nil {
		plan.ColorCode, plan.ColorName = color.Code, color.Name
	}
	if brandColorName != "" {
		plan.ColorCode, plan.ColorName = strings.TrimSpace(req.ColorCode), brandColorName
	}
	return &StylePromptsResult{
		Prompts:   prompts,
		ImageSize: styleImageSize(form),
		NeedRef:   needRef,
		RefURL:    refURL,
		Plan:      plan,
	}, nil
}

// colorLabel 主题色描述；为空表示"自动"，交给模型按画风自选。
func colorLabel(color *StyleCandidate) string {
	if color == nil {
		return "自动（按画风与内容自选主色，不加指定主题色）"
	}
	return fmt.Sprintf("%s（%s）｜%s", color.Code, color.Name, color.Motto)
}

func boolLabel(v bool, yes, no string) string {
	if v {
		return yes
	}
	return no
}

func collectPrompts(obj map[string]any, count int) []string {
	raw, _ := obj["prompts"].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	if len(out) > count {
		out = out[:count]
	}
	return out
}

// normalizePrompts 代码侧兜底：剥编号、补图文后缀、统一风格名。
func (s *Service) normalizePrompts(prompts []string, style *StyleCandidate, form string, layout *StyleCandidate) []string {
	out := make([]string, 0, len(prompts))
	for _, p := range prompts {
		p = stripStyleIDs(p)
		p = ensureStyleHeader(p, style)
		if layout != nil && !strings.Contains(p, layout.Name) {
			p = p + "\n版式：" + layout.Name + "。" + layout.Prompt
		}
		if formUsesGraphicTextSuffix(form) {
			p = ensureGraphicTextSuffix(p)
		}
		out = append(out, strings.TrimSpace(p))
	}
	return out
}

// styleRefIsolation 参考图隔离声明：垫图时逐字注入，防止模型照抄参考图的主体/场景。
// 与 skill 文档「画风激活政策」里的声明保持一致。
const styleRefIsolation = "所附图片仅用于参考画风。只提取参考图的风格特征，例如线条、笔触、媒介、材质、色彩倾向和整体视觉语言；不要使用、复制或延续参考图中的任何主体、人物、动物、服装、道具、动作、姿态、场景、背景、构图、布局、文字或故事。最终画面内容完全以用户提供的主题为准。"

// ensureRefIsolation 垫图时补隔离声明（已有则跳过）。
func ensureRefIsolation(p string) string {
	if strings.Contains(p, "所附图片仅用于参考画风") {
		return p
	}
	return strings.TrimSpace(p) + "\n" + styleRefIsolation
}

// formUsesGraphicTextSuffix 图文模式（图文卡 / 海报 / 朋友圈）都要带固定后缀。
func formUsesGraphicTextSuffix(form string) bool {
	switch normalizeFormCode(form) {
	case "graphic", "poster", "moments":
		return true
	default:
		return false
	}
}

// graphicTextSuffix 与提示词模块里的固定后缀保持逐字一致。
const graphicTextSuffix = "【如果主题直白包含画面元素那就按主题出图，文案由你来升华，但是不要直接描述画面。 如果主题比较概念化，那么文案和主题尽量保持一致，如果文案较长由你提炼，由你先设计画面隐喻（人类和非人类都行）再出图   。    文字参与构图，图文一体】\n【图上文字严格按上面「图上文字」给出的内容逐字绘制，不多写、不改编、不添加编号/水印/落款/额外说明文字】"

func ensureGraphicTextSuffix(p string) string {
	if strings.Contains(p, "文字参与构图，图文一体") {
		return p
	}
	return strings.TrimSpace(p) + "\n" + graphicTextSuffix
}

// styleIDRe 匹配候选编号（FE-061 / SC-016 / SB-070 / IG-032 / EC-012 / C-01 / T-01 等），
// 不匹配颜色值（#0077B6），因为 hex 颜色对生图是有用信息。
var styleIDRe = regexp.MustCompile(`(?:FA|FB|FC|FD|FE|FF|FG|FH|FI|SC|SB|IG|EC|IP|T|C)-\d{1,3}`)

// stripStyleIDs 去掉提示词里的编号，并清理因删除产生的多余标点/空格。
func stripStyleIDs(p string) string {
	if p == "" {
		return p
	}
	p = styleIDRe.ReplaceAllString(p, "")
	p = strings.ReplaceAll(p, "（）", "")
	p = strings.ReplaceAll(p, "()", "")
	p = strings.ReplaceAll(p, "：：", "：")
	p = strings.ReplaceAll(p, "，，", "，")
	lines := strings.Split(p, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(strings.Trim(line, "：,，、 "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func ensureStyleHeader(p string, style *StyleCandidate) string {
	header := "风格名称：" + styleTraitName(style)
	t := strings.TrimSpace(p)
	if !strings.HasPrefix(t, "风格名称：") {
		return header + "。" + t
	}
	// 模型常把整条提示词写成一行（"风格名称：X。主题色：…。画面：…"），
	// 不能按行切，否则会把正文整段丢掉。
	rest := strings.TrimPrefix(t, "风格名称：")
	if idx := strings.IndexAny(rest, "。\n."); idx >= 0 {
		// 注意：idx 是字节下标，中文句号占 3 字节，必须按 rune 宽度跳过。
		_, size := utf8.DecodeRuneInString(rest[idx:])
		rest = rest[idx+size:]
	} else {
		rest = ""
	}
	rest = strings.TrimLeft(strings.TrimSpace(rest), "。.，, ")
	if rest == "" {
		return header
	}
	return header + "。" + rest
}

// styleTraitName 优先用英文名（生图模型对作者/风格英文名更敏感），没有再用中文名。
func styleTraitName(style *StyleCandidate) string {
	if style.NameEN != "" {
		return style.NameEN
	}
	return style.Name
}

// ---------------------------------------------------------------------------
// 参考图（垫图）：base64 直传，不依赖桶策略
// ---------------------------------------------------------------------------

type styleRefCacheEntry struct {
	dataURI   string
	expiresAt time.Time
}

var styleRefCache sync.Map // key: styleCode -> styleRefCacheEntry

// styleRefDataURI 把画风样张转成 base64 data URI（进程内缓存 30 分钟）。
func (s *Service) styleRefDataURI(ctx context.Context, cand *StyleCandidate) string {
	key := cand.Code + "|" + cand.ReferenceURL + "|" + cand.OSSKey
	if v, ok := styleRefCache.Load(key); ok {
		if entry, ok := v.(styleRefCacheEntry); ok && time.Now().Before(entry.expiresAt) {
			return entry.dataURI
		}
	}
	url := s.styleRefURL(ctx, cand)
	if url == "" {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		slog.Warn("style ref fetch failed", "style", cand.Code, "error", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("style ref download non-200", "style", cand.Code, "status", resp.StatusCode, "url", url[:minInt(120, len(url))])
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil || len(data) == 0 {
		return ""
	}
	mime := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(mime, "image/") {
		mime = "image/" + mimeFromExt(cand.ReferenceURL)
	}
	uri := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	styleRefCache.Store(key, styleRefCacheEntry{dataURI: uri, expiresAt: time.Now().Add(styleRefCacheTTL)})
	return uri
}

// styleRefURL 优先用 OSS 对象签名（私有桶可读），否则用存储的公开地址。
func (s *Service) styleRefURL(ctx context.Context, cand *StyleCandidate) string {
	_ = ctx
	if s.ossClient == nil {
		slog.Warn("style ref oss client missing, fallback to reference_url", "style", cand.Code)
	}
	if s.ossClient != nil && cand.OSSKey != "" {
		if signed, err := s.ossClient.GetSignedURL(cand.OSSKey, 3600); err == nil && signed != "" {
			return signed
		}
	}
	return cand.ReferenceURL
}

func mimeFromExt(u string) string {
	switch strings.ToLower(path.Ext(u)) {
	case ".png":
		return "png"
	case ".webp":
		return "webp"
	case ".gif":
		return "gif"
	default:
		return "jpeg"
	}
}

// ---------------------------------------------------------------------------
// 候选池（前端用）
// ---------------------------------------------------------------------------

// newStyleCatalog 保证空候选池也序列化为 []，而不是 Go nil slice 的 null。
func newStyleCatalog(enabled bool) *StyleCatalog {
	return &StyleCatalog{
		Enabled: enabled,
		Styles:  make([]StyleCatalogItem, 0),
		Layouts: make([]StyleCatalogItem, 0),
		Colors:  make([]StyleCatalogItem, 0),
	}
}

// LoadStyleCatalog 返回前端「自己组合」需要的候选池（带展示用图片地址）。
func (s *Service) LoadStyleCatalog(ctx context.Context, tenantID int64) (*StyleCatalog, error) {
	if !s.styleFeatureEnabled(tenantID) {
		return newStyleCatalog(false), nil
	}
	all, err := s.loadStyleCandidates(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	styles, layouts, colors := splitCandidates(all)
	res := newStyleCatalog(true)
	for _, c := range styles {
		res.Styles = append(res.Styles, StyleCatalogItem{Code: c.Code, Name: c.Name, NameEN: c.NameEN, Group: c.Group, ImageURL: s.styleRefURL(ctx, &c), NeedRef: c.NeedRef, SolidBg: styleSupportsSolidBg(c.Name, c.Traits)})
	}
	for _, c := range layouts {
		res.Layouts = append(res.Layouts, StyleCatalogItem{Code: c.Code, Name: c.Name, NameEN: c.NameEN, ImageURL: s.styleRefURL(ctx, &c)})
	}
	for _, c := range colors {
		res.Colors = append(res.Colors, StyleCatalogItem{Code: c.Code, Name: c.Name, NameEN: c.NameEN, ImageURL: s.styleRefURL(ctx, &c), Motto: c.Motto})
	}
	return res, nil
}

// doctorPlacementBlock 医生形象的版面控制提示词（位置三档）。
// 参考图在提示词之外由调用方传；这段只管"放哪、多大、什么姿态"。
func doctorPlacementBlock(position string) string {
	pos := strings.TrimSpace(position)
	if pos == "" || pos == "none" {
		return ""
	}
	// 共通头：按照片重画、禁占位框（与参考图联动）
	head := "画面中放一位医生（严格按照参考照片的五官、发型与气质重画成本画风的插画，不是照片滤镜；不要画成占位框、空圆、剪影或图标）："
	switch pos {
	case "left":
		return head + "医生放在画面左侧 1/3 竖带内，人物总高度占画面高度的 58%~65%，宽度不超过画面宽度的 1/3，头顶到画面上边留 8% 空白，截取位置在大腿中部（不要在脖子、腰、膝盖关节处截断）；医生面朝右、看向右侧的标题与正文区，表情温和可信；穿白大褂；人物与文字互不重叠。"
	case "corner":
		// 右下角：不是"头像框"，而是无框半身像压边出血，和画面融为一体
		return head + "医生以半身像形式放在画面右下角，从画面底边与右边自然延伸出去（肩部与衣摆可以出血到边缘外，底部裁切在胸部以下）：整体高度约占画面高度的 30%，宽度不超过画面宽度的 26%；人物头部完整、头顶留有充足空间；医生略微侧身面朝画面中央，表情温和可信，穿白大褂。严禁画边框、相框、圆形底衬、白底或投影；人物必须与画面底边和右边相接，不允许四周留白成一张小照片；人物与标题/正文区之间至少留 5% 空白，不遮挡文字。"
	default: // right
		return head + "医生放在画面右侧 1/3 竖带内，人物总高度占画面高度的 58%~65%，宽度不超过画面宽度的 1/3，头顶到画面上边留 8% 空白，截取位置在大腿中部（不要在脖子、腰、膝盖关节处截断）；医生面朝左、看向左侧的标题与正文区，表情温和可信；穿白大褂；人物与文字互不重叠。"
	}
}

// overlaySafeAreaBlock 叠加躲让区：告诉模型"这两块会被系统叠 logo / 二维码"，
// 让它主动留干净；同时禁止它自己画这些元素（历史上它会把要求画成占位框）。
func overlaySafeAreaBlock() string {
	return "画面左上角约 15% 宽 × 10% 高的区域，后期会被系统叠加机构 logo；" +
		"注意：不要在画面里画任何 logo、图标、文字或占位框（这些由系统添加）。" +
		"为了让叠加后的 logo 清晰好看，请让这块区域保持简洁：低对比、柔和过渡" +
		"（不得出现明显色块边界），或与背景同色的自然留白，避免复杂纹理、主体人物、文字和强烈明暗交界。" +
		"画面上的文字必须与所在底色反差明显（深底用浅色字、浅底用深色字），确保清晰可读。"
}

// firstNonEmpty 取第一个非空字符串。
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// enforceColorLabel 把提示词里的「主题色：…」统一换回给定的品牌色描述；
// 没有这句时插到「风格名称：…。」之后。
func enforceColorLabel(prompt, label string) string {
	if strings.TrimSpace(label) == "" {
		return prompt
	}
	want := "主题色：" + strings.TrimSpace(label) + "。"
	re := regexp.MustCompile(`主题色：[^。]*。?`)
	if re.MatchString(prompt) {
		return re.ReplaceAllString(prompt, want)
	}
	// 没有主题色句：插在风格名称句后面
	styleRe := regexp.MustCompile(`风格名称：[^。]*。`)
	if loc := styleRe.FindStringIndex(prompt); loc != nil {
		return prompt[:loc[1]] + want + prompt[loc[1]:]
	}
	return want + prompt
}

// brandAreaFromCode 从 brand:<idx>:<shift>:<area> 里取面积档（0 主色 / 1 中等 / 2 点缀）。
func brandAreaFromCode(code string) int {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(code), "brand:"), ":")
	if len(parts) < 3 {
		return 1 // 默认中等：保证有品牌色，但不会把整张图压成深底
	}
	v, err := strconv.Atoi(parts[2])
	if err != nil || v < 0 || v > 2 {
		return 1
	}
	return v
}

// brandFlatColorBlock 品牌色的平涂约束：让色值和 logo 对得上，
// 避免模型把整张图做成水彩晕染/渐变（那样品牌色就"看不准"了）。
func brandFlatColorBlock(area int) string {
	base := "配色表现：主题色以平涂纯色呈现，不要整张图做渐变、水彩晕染或雾化过渡；" +
		"只允许在阴影、体积感和色块交界处出现极轻微的明度变化，保持色块边界清晰、颜色准确。"
	switch area {
	case 0: // 主色：品牌色占画面 40%~60%
		return base + "品牌色是画面的主要颜色，请让它占据画面 40%~60% 的面积" +
			"（大面积底色或主体色块），不要用白色、浅灰把品牌色稀释掉；文字与细节用同色系的深浅变化。" +
			"注意：画面的大面积底色请直接使用这个颜色本身（深色底），不要用白色、米白、浅灰做底；" +
			"风格描述里的\"留白\"\"呼吸感\"只体现在局部构图，不体现在底色上；文字用浅色（白或同色系更浅）压在品牌色底上。"
	case 1: // 中等：25%~35%
		return base + "品牌色占画面 25%~35% 的面积，用在标题区底色、色带或主体块上，" +
			"其余部分可以用浅色留白，不要把品牌色稀释成点缀。"
	default: // 点缀：小面积
		return base + "品牌色只用于小面积细节（图标、线条、局部色块），画面整体以浅色为主。"
	}
}

// styleSupportsSolidBg 判断这套画风能不能撑住"大面积实色底"（品牌色主色档）。
//
// 依据画风名与特征里的关键词：
//   平涂/扁平/平面色块/海报/版画/色块 → 能（这类画风本来就是硬边色块）
//   水彩/粉彩/留白/线稿/白底/水墨/绘本 → 不能（美学依赖浅底与呼吸感）
func styleSupportsSolidBg(name, traits string) bool {
	text := name + " " + traits
	good := []string{"平涂", "扁平", "平面色块", "色块", "海报", "版画", "几何构成", "剪纸"}
	bad := []string{"水彩", "粉彩", "水粉", "留白", "线稿", "线描", "白底", "水墨", "绘本", "淡彩", "速写", "铅笔", "摄影", "肖像"}
	for _, k := range bad {
		if strings.Contains(text, k) {
			return false
		}
	}
	for _, k := range good {
		if strings.Contains(text, k) {
			return true
		}
	}
	return false
}

// posterTextChecklist 从海报文稿直接提取标题/副标题/各段小标题，
// 组成"图上文字逐字清单"。由代码拼、不经模型转述，保证编辑过的文案能原样上画。
func posterTextChecklist(copy json.RawMessage) string {
	if len(copy) == 0 {
		return ""
	}
	var d struct {
		Title    string `json:"title"`
		Subtitle string `json:"subtitle"`
		Sections []struct {
			Heading string `json:"heading"`
		} `json:"sections"`
	}
	if json.Unmarshal(copy, &d) != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("图上文字逐字清单（绘制文字时必须与下面每一条完全一致，一个字、一个标点都不能改，不要复述、不要缩写）：")
	if strings.TrimSpace(d.Title) != "" {
		b.WriteString("\n主标题：" + strings.TrimSpace(d.Title))
	}
	if strings.TrimSpace(d.Subtitle) != "" {
		b.WriteString("\n副标题：" + strings.TrimSpace(d.Subtitle))
	}
	for i, sec := range d.Sections {
		if strings.TrimSpace(sec.Heading) == "" {
			continue
		}
		b.WriteString(fmt.Sprintf("\n小标题%d：%s", i+1, strings.TrimSpace(sec.Heading)))
	}
	if b.Len() == 0 {
		return ""
	}
	return b.String()
}
