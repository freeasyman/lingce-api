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
	StyleCode      string `json:"style_code,omitempty"`
	ColorCode      string `json:"color_code,omitempty"`
	LayoutCode     string `json:"layout_code,omitempty"`
	ReferenceImage string `json:"reference_image,omitempty"`
	LogoURL        string `json:"logo_url,omitempty"`
	QRURL          string `json:"qr_url,omitempty"`
}

// GenerateAll 一步完成：内容层 → 样式层 → 出图层（后台）。
// 返回内容 id 与最终生效的样式组合。
func (s *Service) GenerateAll(ctx context.Context, tenantID int64, req GenerateAllRequest) (int64, *StylePlan, error) {
	form := normalizeFormCode(req.Form)
	if req.TopicID <= 0 {
		return 0, nil, NewBizError("topic_id_required", "topic_id 必填")
	}

	// 1) 内容层（内部已做 record 计费预检）
	draft, err := s.GenerateContentV2(ctx, tenantID, req.TopicID, form, req.Count, req.WhoPosts)
	if err != nil {
		return 0, nil, err
	}
	copyRaw, _ := json.Marshal(draft)

	// 2) 样式层：指定直接用；否则自动推荐第 1 个。
	//    未开放样式功能的机构走内容层原提示词兜底。
	plan := StylePlan{StyleCode: strings.TrimSpace(req.StyleCode), ColorCode: strings.TrimSpace(req.ColorCode), LayoutCode: strings.TrimSpace(req.LayoutCode)}
	var prompts []string
	var size string
	var refURL string
	if s.styleFeatureEnabled(tenantID) && plan.StyleCode == "" {
		rec, err := s.RecommendStyleCandidates(ctx, tenantID, StyleRecommendRequest{
			Form: form, TopicID: req.TopicID, Copy: copyRaw, Count: 1,
		})
		if err != nil {
			return 0, nil, err
		}
		if len(rec.Candidates) > 0 {
			plan = rec.Candidates[0]
		}
	}
	if plan.StyleCode != "" {
		pr, err := s.BuildStylePrompts(ctx, tenantID, StylePromptsRequest{
			Form: form, TopicID: req.TopicID, Copy: copyRaw,
			StyleCode: plan.StyleCode, ColorCode: plan.ColorCode, LayoutCode: plan.LayoutCode,
			Count: req.Count,
		})
		if err != nil {
			return 0, nil, err
		}
		prompts = pr.Prompts
		size = pr.ImageSize
		if pr.NeedRef {
			refURL = pr.RefURL
		}
	} else {
		// 样式层不可用：内容层 image_prompt 直接出图（旧行为）。
		prompts = draftImagePrompts(draft)
		size = styleImageSize(form)
	}
	if len(prompts) == 0 {
		return 0, nil, NewBizError("prompts_empty", "未产出任何出图提示词")
	}

	// 3) 出图额度预检（只按非空提示词计数）
	if err := s.ensureAsyncImageQuota(ctx, tenantID, asyncImagePromptCount(prompts)); err != nil {
		return 0, nil, err
	}

	// 4) 落库：内容 + 草稿（body=整份 JSON）+ 发布包 + 空图位
	title := draftTitle(draft)
	contentID, _, err := s.store.getOrCreateContentItemByTopic(ctx, tenantID, req.TopicID, title, form)
	if err != nil {
		return 0, nil, err
	}
	pp, _ := json.Marshal(draft["publish_package"])
	imgs := make([]string, len(prompts))
	imgRaw, _ := json.Marshal(imgs)
	if err := s.store.updateContentItemV2(ctx, tenantID, contentID, form, title, string(copyRaw), pp, imgRaw); err != nil {
		return 0, nil, err
	}

	// 5) 后台出图（串行、逐张写回、可被前端停止）
	if req.ReferenceImage != "" {
		refURL = req.ReferenceImage
	}
	tenant := tenantID
	content := contentID
	go func() {
		slog.Info("generate-all images started", "tenant_id", tenant, "content_id", content, "count", len(prompts), "style", plan.StyleCode, "layout", plan.LayoutCode, "color", plan.ColorCode)
		s.generateImagesAsync(context.Background(), tenant, content, prompts, refURL, req.LogoURL, req.QRURL, size)
	}()
	return contentID, &plan, nil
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
	id, plan, err := h.service.GenerateAll(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"content_id": id, "started": true, "style_plan": plan})
}
