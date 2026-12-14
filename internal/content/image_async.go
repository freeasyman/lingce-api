package content

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// generateImageAsync 后台生成单张内容图片（知识内容海报等单图形式）。
// 生成后写回 content.images（替换为这一张），并清空 generation_status。
// 复用分镜异步的 generation_status 机制：浏览器退出不中断。
func (s *Service) generateImageAsync(ctx context.Context, tenantID, contentID int64, prompt, referenceImage, logoURL, qrURL, size string, slot int) {
	// 单图重出：状态用 redoing + 图位，刷新后前端能精确显示"正在重出第 N 张"。
	// （slot < 0 表示调用方没指定图位，退回 running/-1 的批量语义）
	stage, shot := "running", -1
	if slot >= 0 {
		stage, shot = "redoing", slot
	}
	_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, stage, shot)
	stopHeartbeat := s.startGenerationHeartbeat(ctx, tenantID, contentID, stage, shot)
	defer func() {
		stopHeartbeat()
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
	}()

	meta := &ImageAssetMeta{
		ContentID: contentID, Kind: "image", Prompt: prompt,
		ImageSize: normalizeImageSize(size), BatchID: batchIDFor(contentID, "single"),
	}
	var urls []string
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		imgCtx, cancel := context.WithTimeout(ctx, imageGenerateTimeout)
		urls, err = s.GenerateCardImageWithMeta(imgCtx, tenantID, meta, prompt, referenceImage, logoURL, qrURL, 1, size)
		cancel()
		if err == nil {
			break
		}
		slog.Warn("async image: generate failed, retrying", "error", err, "content_id", contentID, "attempt", attempt+1)
	}
	if err != nil {
		slog.Error("async image: generate", "error", err, "content_id", contentID)
		return
	}
	rec, err := s.store.getContentItemV2(ctx, tenantID, contentID)
	if err != nil {
		slog.Error("async image: load content", "error", err, "content_id", contentID)
		return
	}
	var imgs []string
	if len(rec.Images) > 0 {
		_ = json.Unmarshal(rec.Images, &imgs)
	}
	if slot >= 0 {
		// 单卡重出：只更新第 slot 张，其它卡图保持不动
		for len(imgs) <= slot {
			imgs = append(imgs, "")
		}
		if len(urls) > 0 {
			imgs[slot] = urls[0]
		}
	} else {
		// 无槽位（如老的单图形式）：整组替换为这一张
		imgs = []string{}
		if len(urls) > 0 {
			imgs = []string{urls[0]}
		}
	}
	newImgs, _ := json.Marshal(imgs)
	if err := s.store.updateContentItemV2(ctx, tenantID, contentID, "", rec.Title, rec.Body, rec.PublishPackage, newImgs); err != nil {
		slog.Error("async image: save", "error", err, "content_id", contentID)
		return
	}
	// 计费在生图唯一出口（GenerateCardImageWithMeta）完成：每张新图成功即扣 shot 1
	// （图文笔记的卡片图同样按张扣）。
}

// imageGenerateTimeout 单张生图的硬超时。provider 正常 40–120 秒，慢的时候 150 秒以上，
// 网关侧上限是 300 秒；这里取 200 秒，既不误杀慢但成功的请求，也不会无限等。
const imageGenerateTimeout = 300 * time.Second

// GenerateImageAsync 触发后台生成单张内容图片，立即返回，不阻塞请求。
func (h *Handler) GenerateImageAsync(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		ContentID      int64  `json:"content_id"`
		Prompt         string `json:"prompt"`
		ReferenceImage string `json:"reference_image"`
		LogoURL        string `json:"logo_url"`
		QRURL          string `json:"qr_url"`
		Size           string `json:"size"`
		Slot           int    `json:"slot"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ContentID <= 0 || strings.TrimSpace(req.Prompt) == "" {
		httputil.WriteBadRequest(w, "content_id and prompt are required")
		return
	}
	// 同一内容同时只允许一个生成任务。
	if ok, err := h.service.store.claimContentGeneration(r.Context(), tenantID, req.ContentID, "redoing"); err != nil || !ok {
		if err != nil {
			writeContentError(w, err)
		} else {
			httputil.WriteJSON(w, http.StatusConflict, map[string]any{"error": "该内容正在生成中，请稍后再试", "code": "generation_in_progress"})
		}
		return
	}
	// 记录本次重出的图位（generation_shot_index）：刷新后前端能精确显示
	// 「正在重出第 N 张（其它图不动）」，而不是把它当成整篇批量在跑。
	if req.Slot >= 0 {
		_ = h.service.store.setContentGenerationStatus(r.Context(), tenantID, req.ContentID, "redoing", req.Slot)
	}
	// 图片生成入口的交付前预检：单图 shot 1 张。额度不足拒绝开始生成。
	if err := h.service.ensureAsyncImageQuota(r.Context(), tenantID, 1); err != nil {
		_ = h.service.store.setContentGenerationStatus(r.Context(), tenantID, req.ContentID, "", -1)
		writeContentError(w, err)
		return
	}
	go func() {
		slog.Info("async image started", "tenant_id", tenantID, "content_id", req.ContentID, "prompt", req.Prompt)
		h.service.generateImageAsync(context.Background(), tenantID, req.ContentID, req.Prompt, req.ReferenceImage, req.LogoURL, req.QRURL, req.Size, req.Slot)
	}()
	httputil.WriteSuccess(w, map[string]any{"started": true})
}

// generateImagesAsync 后台按顺序生成多张图（朋友圈配图等），逐张写回 content.images。
// 复用分镜异步的 generation_status 机制：浏览器退出不中断。
func (s *Service) generateImagesAsync(ctx context.Context, tenantID, contentID int64, prompts []string, referenceImage, logoURL, qrURL, size, stage string) {
	s.generateImagesAsyncWithSizes(ctx, tenantID, contentID, prompts, referenceImage, logoURL, qrURL, size, nil, stage)
}

// generateImagesAsyncWithSizes 与 generateImagesAsync 相同，但允许逐图指定尺寸
// （文章：第 0 张是封面 1200x510≈2.35:1，其余内图 1024x768；其它形式传 nil 即统一尺寸）。
func (s *Service) generateImagesAsyncWithSizes(ctx context.Context, tenantID, contentID int64, prompts []string, referenceImage, logoURL, qrURL, size string, sizes []string, stage string) {
	if stage == "" {
		stage = "running"
	}
	_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, stage, -1)
	stopHeartbeat := s.startGenerationHeartbeat(ctx, tenantID, contentID, stage, -1)
	defer func() {
		stopHeartbeat()
		_ = s.store.setContentGenerationStatus(ctx, tenantID, contentID, "", -1)
	}()

	rec, err := s.store.getContentItemV2(ctx, tenantID, contentID)
	if err != nil {
		slog.Error("async images: load content", "error", err, "content_id", contentID)
		return
	}
	// 出图前先把图位清成 N 个空位：进度从 0/N 开始，且不会残留上一轮的图。
	imgs := make([]string, len(prompts))
	if raw, _ := json.Marshal(imgs); len(raw) > 0 {
		if err := s.store.updateContentItemV2(ctx, tenantID, contentID, "", rec.Title, rec.Body, rec.PublishPackage, raw); err != nil {
			slog.Error("async images: reset slots", "error", err, "content_id", contentID)
		}
	}
	failed := 0
	for i, prompt := range prompts {
		// 注入锁死（服务端兜底）：提示词里的图上文字强制换成该卡当前字段值。
		cardTitle, cardBody := draftCardFields(rec.Body, i)
		prompt = syncPromptText(prompt, cardTitle, cardBody)
		// 空白 prompt 不会产出图片，也从未计入预检；跳过它保持图位下标不变。
		if strings.TrimSpace(prompt) == "" {
			continue
		}
		curSize := size
		if i < len(sizes) && strings.TrimSpace(sizes[i]) != "" {
			curSize = sizes[i]
		}
		meta := &ImageAssetMeta{
			ContentID: contentID, Form: formOfContent(rec.Form), Kind: imageKindForForm(rec.Form),
			Prompt: prompt, ImageSize: normalizeImageSize(curSize), BatchID: batchIDFor(contentID, stage), SlotStart: i,
		}
		var urls []string
		var err error
		for attempt := 0; attempt < 2; attempt++ {
			imgCtx, cancel := context.WithTimeout(ctx, imageGenerateTimeout)
			urls, err = s.GenerateCardImageWithMeta(imgCtx, tenantID, meta, prompt, referenceImage, logoURL, qrURL, 1, curSize)
			cancel()
			if err == nil {
				break
			}
			slog.Warn("async images: generate failed, retrying", "error", err, "index", i, "content_id", contentID, "attempt", attempt+1)
		}
		if err != nil {
			failed++
			slog.Error("async images: generate", "error", err, "index", i, "content_id", contentID)
			continue
		}
		if len(urls) > 0 {
			imgs[i] = urls[0]
		}
		newImgs, _ := json.Marshal(imgs)
		if err := s.store.updateContentItemV2(ctx, tenantID, contentID, "", rec.Title, rec.Body, rec.PublishPackage, newImgs); err != nil {
			slog.Error("async images: save", "error", err, "index", i)
		}
		time.Sleep(3 * time.Second)
	}
	if failed > 0 {
		slog.Warn("async images: finished with failures", "content_id", contentID, "failed", failed, "total", len(prompts))
	}
}

// asyncImagePromptCount 返回一次多图异步请求实际要生成的图位数。
// 空白 prompt 不会产出图片，也不计入预检；生成循环使用同一口径跳过。
// 预检与生成必须共用这个函数，避免按 1 张预检却真实生成 N 张（低余额欠扣）。
func asyncImagePromptCount(prompts []string) int {
	count := 0
	for _, prompt := range prompts {
		if strings.TrimSpace(prompt) != "" {
			count++
		}
	}
	return count
}

// GenerateImagesAsync 触发后台生成多张图，立即返回，不阻塞请求。
func (h *Handler) GenerateImagesAsync(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		ContentID      int64    `json:"content_id"`
		Prompts        []string `json:"prompts"`
		ReferenceImage string   `json:"reference_image"`
		LogoURL        string   `json:"logo_url"`
		QRURL          string   `json:"qr_url"`
		Size           string   `json:"size"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ContentID <= 0 || len(req.Prompts) == 0 {
		httputil.WriteBadRequest(w, "content_id and prompts are required")
		return
	}
	imageCount := asyncImagePromptCount(req.Prompts)
	if imageCount == 0 {
		httputil.WriteBadRequest(w, "content_id and prompts are required")
		return
	}
	// 同一内容同时只允许一个生成任务。
	if ok, err := h.service.store.claimContentGeneration(r.Context(), tenantID, req.ContentID, "redoing"); err != nil || !ok {
		if err != nil {
			writeContentError(w, err)
		} else {
			httputil.WriteJSON(w, http.StatusConflict, map[string]any{"error": "该内容正在生成中，请稍后再试", "code": "generation_in_progress"})
		}
		return
	}
	// 图片生成入口的交付前预检：按本次实际要生成的图位数（prompts 数量）检查 shot。
	// 余额不足整单拒绝，避免只生成一部分图、留下半成品内容。
	if err := h.service.ensureAsyncImageQuota(r.Context(), tenantID, imageCount); err != nil {
		_ = h.service.store.setContentGenerationStatus(r.Context(), tenantID, req.ContentID, "", -1)
		writeContentError(w, err)
		return
	}
	go func() {
		slog.Info("async images started", "tenant_id", tenantID, "content_id", req.ContentID, "count", imageCount)
		h.service.generateImagesAsync(context.Background(), tenantID, req.ContentID, req.Prompts, req.ReferenceImage, req.LogoURL, req.QRURL, req.Size, "redoing")
	}()
	httputil.WriteSuccess(w, map[string]any{"started": true, "images": imageCount})
}
