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
}

// GenerateAll 一步完成：内容层 → 样式层 → 出图层，全异步。
// 立即返回内容 id；阶段写进 generation_status（writing → running → 空）。
func (s *Service) GenerateAll(ctx context.Context, tenantID int64, req GenerateAllRequest) (int64, error) {
	form := normalizeFormCode(req.Form)
	if req.TopicID <= 0 {
		return 0, NewBizError("topic_id_required", "topic_id 必填")
	}
	// 交付前预检：文稿 1 份 + N 张图，额度不足直接拒绝，不进后台。
	if err := s.ensureContentQuota(ctx, tenantID, contentBillingUnitRecord, 1); err != nil {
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
	fail := func(stage string, err error) {
		slog.Error("generate-all failed", "stage", stage, "error", err, "content_id", contentID)
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
	}

	// 1) 内容层（record 计费已在入口预检；生成后按既有逻辑扣量）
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
	// 只写文案：跳过样式提示词构建与出图，直接把文案 + 样式信息落库
	if req.SkipImages {
		if plan.StyleCode != "" {
			draft["style_plan"] = map[string]any{
				"style_code": plan.StyleCode, "style_name": plan.StyleName,
				"color_code": plan.ColorCode, "color_name": plan.ColorName,
				"layout_code": plan.LayoutCode, "layout_name": plan.LayoutName,
			}
		}
		copyRaw, _ = json.Marshal(draft)
		pp, _ := json.Marshal(draft["publish_package"])
		if err := s.store.updateContentItemV2(ctx, tenantID, contentID, form, draftTitle(draft), string(copyRaw), pp, []byte("[]")); err != nil {
			fail("persist", err)
			return
		}
		slog.Info("generate-all text-only finished (images skipped)", "tenant_id", tenantID, "content_id", contentID)
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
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
	copyRaw, _ = json.Marshal(draft)
	title := draftTitle(draft)
	pp, _ := json.Marshal(draft["publish_package"])
	imgs := make([]string, len(prompts))
	imgRaw, _ := json.Marshal(imgs)
	if err := s.store.updateContentItemV2(ctx, tenantID, contentID, form, title, string(copyRaw), pp, imgRaw); err != nil {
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
