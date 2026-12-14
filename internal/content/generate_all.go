package content

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// GenerateAllRequest 一键生成：内容层 → 样式层 → 出图层。
// style_code 为空 = 自动推荐（推荐调用在这一次点击内部静默完成）。
type GenerateAllRequest struct {
	TopicID        int64  `json:"topic_id"`
	Form           string `json:"form"`
	Count          int    `json:"count"`
	WhoPosts       string `json:"who_posts,omitempty"`
	Length         string `json:"length,omitempty"` // 文章篇幅：short|medium|long
	StyleCode      string `json:"style_code,omitempty"`
	ColorCode      string `json:"color_code,omitempty"`
	LayoutCode     string `json:"layout_code,omitempty"`
	ReferenceImage string `json:"reference_image,omitempty"`
	// 医生形象位置：right/left/corner；空=不放医生
	DoctorPosition string `json:"doctor_position,omitempty"`
	LogoURL        string `json:"logo_url,omitempty"`
	QRURL          string `json:"qr_url,omitempty"`
	// SkipImages：只写文案不出图（文章默认如此：配图由用户手动规划后再点出图）
	SkipImages bool `json:"skip_images,omitempty"`
	// RequestID：本次点击的幂等键（前端每次点击生成一个）。
	// 同一 RequestID 的重试不会重复扣费；新一次点击会得到新 ID → 正常再扣。
	RequestID string `json:"request_id,omitempty"`
}

// GenerateAll 一步完成：内容层 → 样式层 → 出图层，全异步。
// 立即返回内容 id；阶段写进 generation_status（writing → running → 空）。
func (s *Service) GenerateAll(ctx context.Context, tenantID int64, req GenerateAllRequest) (int64, error) {
	form := normalizeFormCode(req.Form)
	if req.TopicID <= 0 {
		return 0, NewBizError("topic_id_required", "topic_id 必填")
	}
	// 交付前预检：文稿按 form 对应的单位 1 份（article→record、script→video_script；
	// 图类 form 保存不扣费，跳过文稿预检）+ N 张图（skip_images 时只预检文稿），
	// 额度不足直接拒绝，不进后台。
	if err := s.ensureContentFormGate(ctx, tenantID, form, 1); err != nil {
		return 0, err
	}
	imgCount := req.Count
	if imgCount <= 0 {
		imgCount = 4
	}
	if !req.SkipImages {
		if err := s.ensureAsyncImageQuota(ctx, tenantID, imgCount); err != nil {
			return 0, err
		}
	}
	// 先落内容行拿 id，前端从这一刻就能轮询状态。
	contentID, _, err := s.store.getOrCreateContentItemByTopic(ctx, tenantID, req.TopicID, "", form)
	if err != nil {
		return 0, err
	}
	// 同一内容同时只允许一个生成任务。
	ok, err := s.store.claimContentGeneration(ctx, tenantID, contentID, "writing")
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, NewBizError("generation_in_progress", "该内容正在生成中，请稍后再试")
	}
	go s.runGenerateAll(context.Background(), tenantID, contentID, req, form)
	return contentID, nil
}

// runGenerateAll 后台执行：写文案 → 定样式 → 落库 → 出图。
func (s *Service) runGenerateAll(ctx context.Context, tenantID, contentID int64, req GenerateAllRequest, form string) {
	// 整篇任务（写文案最长 2×180s + 逐张出图）期间每分钟刷新一次 updated_at，
	// 避免被"残留状态清理"的时间窗误伤。
	stopHeartbeat := s.startGenerationHeartbeat(ctx, tenantID, contentID, "writing", -1)
	defer stopHeartbeat()

	fail := func(stage string, err error) {
		slog.Error("generate-all failed", "stage", stage, "error", err, "content_id", contentID)
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
	}

	// 1) 内容层（文稿计费已在入口按 form 预检；落库成功后按 form 扣 1）
	draft, err := s.GenerateContentV2(ctx, tenantID, req.TopicID, form, req.Count, req.WhoPosts, req.Length)
	if err != nil {
		fail("content", err)
		return
	}
	copyRaw, _ := json.Marshal(draft)

	// 2) 样式层：指定直接用；否则自动推荐第一个
	plan := StylePlan{StyleCode: strings.TrimSpace(req.StyleCode), ColorCode: strings.TrimSpace(req.ColorCode), LayoutCode: strings.TrimSpace(req.LayoutCode)}
	var prompts []string
	var size string
	var refURL string
	if s.styleFeatureEnabled(tenantID) && plan.StyleCode == "" {
		rec, err := s.RecommendStyleCandidates(ctx, tenantID, StyleRecommendRequest{Form: form, TopicID: req.TopicID, Copy: copyRaw, Count: 1})
		if err != nil {
			fail("recommend", err)
			return
		}
		if len(rec.Candidates) > 0 {
			plan = rec.Candidates[0]
		}
	}
	// 只写文案（文章默认）：跳过样式提示词构建与出图，文案 + 样式信息直接落库并扣费。
	// 配图仍走「设计并生成封面」「配图规划 → 出图」入口（生图成功时按张扣 shot）。
	if req.SkipImages {
		if plan.StyleCode != "" {
			draft["style_plan"] = map[string]any{
				"style_code": plan.StyleCode, "style_name": plan.StyleName,
				"color_code": plan.ColorCode, "color_name": plan.ColorName,
				"layout_code": plan.LayoutCode, "layout_name": plan.LayoutName,
			}
		}
		// 只重写文案：保留已有封面/内图（之前这里传空数组，会把用户已生成的图清掉）
		keepImages := []string{}
		if rec, rerr := s.store.getContentItemV2(ctx, tenantID, contentID); rerr == nil && rec != nil {
			if raw := strings.TrimSpace(string(rec.Images)); raw != "" && raw != "null" {
				_ = json.Unmarshal(rec.Images, &keepImages)
			}
		}
		if err := s.persistGeneratedDraft(ctx, tenantID, contentID, form, draft, keepImages, generationKeyOrDefault(req.RequestID)); err != nil {
			fail("persist", err)
			return
		}
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
		slog.Info("generate-all text-only finished (images skipped)", "tenant_id", tenantID, "content_id", contentID)
		return
	}
	if plan.StyleCode != "" {
		promptCount := req.Count
		if form == "article" {
			// 文章：1 张封面 + 每节 1 张内图
			promptCount = req.Count + 1
		}
		pr, err := s.BuildStylePrompts(ctx, tenantID, StylePromptsRequest{
			Form: form, TopicID: req.TopicID, Copy: copyRaw,
			StyleCode: plan.StyleCode, ColorCode: plan.ColorCode, LayoutCode: plan.LayoutCode,
			Count: promptCount, DoctorPosition: req.DoctorPosition,
		})
		if err != nil {
			fail("prompts", err)
			return
		}
		prompts = pr.Prompts
		size = pr.ImageSize
		if pr.NeedRef {
			refURL = pr.RefURL
		}
	} else {
		prompts = draftImagePrompts(draft)
		size = styleImageSize(form)
	}
	if len(prompts) == 0 {
		fail("prompts", NewBizError("prompts_empty", "未产出任何出图提示词"))
		return
	}

	// 3) 落库（含 style_plan，前端据此显示"已生成 N 张卡 · 风格 · 主题色"）
	if plan.StyleCode != "" {
		draft["style_plan"] = map[string]any{
			"style_code": plan.StyleCode, "style_name": plan.StyleName,
			"color_code": plan.ColorCode, "color_name": plan.ColorName,
			"layout_code": plan.LayoutCode, "layout_name": plan.LayoutName,
		}
	}
	imgs := make([]string, len(prompts))
	// 落库成功后按 form 扣文稿费（article→record 1、script/storyboard→video_script 1；
	// 图类 form 不扣，唯一扣点是生图成功按张扣 shot）。幂等键按每次生成计：
	// content:article:<id>:<genKey>:deliver（genKey 取请求级 request_id，无键时退化时间戳），
	// 同一 genKey 重放不重复扣、重新生成再扣。
	if err := s.persistGeneratedDraft(ctx, tenantID, contentID, form, draft, imgs, generationKeyOrDefault(req.RequestID)); err != nil {
		fail("persist", err)
		return
	}

	// 4) 出图（generateImagesAsync 内部把状态置 running，结束后清空）
	if req.ReferenceImage != "" {
		refURL = req.ReferenceImage
	}
	var sizes []string
	if form == "article" {
		sizes = make([]string, len(prompts))
		for i := range sizes {
			if i == 0 {
				sizes[i] = articleCoverSize
			} else {
				sizes[i] = articleInlineSize
			}
		}
	}
	slog.Info("generate-all images started", "tenant_id", tenantID, "content_id", contentID, "count", len(prompts), "style", plan.StyleCode)
	s.generateImagesAsyncWithSizes(ctx, tenantID, contentID, prompts, refURL, req.LogoURL, req.QRURL, size, sizes, "running")
}

// persistGeneratedDraft 是 generate-all 的唯一交付出口：先把最终文案/样式/图位落库，
// 落库成功后再按 form 扣文稿费（chargeArticle：article→record、script/storyboard→
// video_script、图类 form 不扣）。落库失败不扣费；幂等键按 genKey 计
// （content:article:<id>:<genKey>:deliver）：同一 genKey 重试由计费层去重，
// 新一次生成（新 genKey）必须再扣。
func (s *Service) persistGeneratedDraft(ctx context.Context, tenantID, contentID int64, form string, draft map[string]any, images []string, genKey string) error {
	copyRaw, _ := json.Marshal(draft)
	pp, _ := json.Marshal(draft["publish_package"])
	imgRaw, _ := json.Marshal(images)
	if err := s.store.updateContentItemV2(ctx, tenantID, contentID, form, draftTitle(draft), string(copyRaw), pp, imgRaw); err != nil {
		return err
	}
	s.chargeArticle(ctx, tenantID, contentID, form, genKey)
	return nil
}

func draftTitle(d map[string]any) string {
	if t, ok := d["title"].(string); ok && strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t)
	}
	return "未命名内容"
}

// GenerateAllHandler 一键生成端点。
func (h *Handler) GenerateAllHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req GenerateAllRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	id, err := h.service.GenerateAll(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"content_id": id, "started": true})
}
