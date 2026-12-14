package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"net/http"
)

// RegenerateScriptSegment：只重写口播稿的某一段（口播分段编辑用）。
// 计费口径与整篇一致：1 条视频脚本；幂等键来自 request_id。
func (s *Service) RegenerateScriptSegment(ctx context.Context, tenantID, contentID int64, index int, requestID string) (map[string]any, error) {
	if contentID <= 0 {
		return nil, NewBizError("content_id_required", "content_id 必填")
	}
	if err := s.ensureContentFormGate(ctx, tenantID, "script", 1); err != nil {
		return nil, err
	}
	item, err := s.store.getContentItemV2(ctx, tenantID, contentID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, NewBizError("content_not_found", "要修改的内容不存在")
	}
	var draft map[string]any
	if raw := strings.TrimSpace(string(item.Body)); raw != "" {
		if err := json.Unmarshal([]byte(item.Body), &draft); err != nil {
			return nil, NewBizError("invalid_content", "这条内容不是口播稿格式")
		}
	}
	segs, _ := draft["segments"].([]any)
	if index < 0 || index >= len(segs) {
		return nil, NewBizError("segment_index_invalid", "要重写的段落不存在")
	}

	selectedModel, err := s.resolveLLMModelConfig(ctx, tenantID, []string{"content_generation", "chat"})
	if err != nil {
		return nil, err
	}
	sys := `你是资深医疗短视频文案。只重写给定的这一段口播，其它段落不动。
输出严格 JSON：{"words":"口播词","subtitle":"字幕（可含**加粗**）","phase":"钩/破/证/转/合/CTA 之一"}
要求：口播词口语化、可直接念；与上下文衔接；不出现"最/第一/根治/包治"等绝对化用语。`
	user := fmt.Sprintf("整篇标题：%s\n前一段：%s\n要重写的第 %d 段：%s\n后一段：%s\n\n请只重写第 %d 段。",
		strings.TrimSpace(fmt.Sprint(draft["title"])),
		segText(segs, index-1),
		index+1,
		segText(segs, index),
		segText(segs, index+1),
		index+1)

	req := llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  contentCallerModule("script_segment"),
		FunctionType:  selectedModel.FunctionType,
		Provider:      selectedModel.Provider,
		ModelCode:     selectedModel.ModelCode,
		Messages: []llmgateway.Message{
			{Role: "system", Content: sys},
			{Role: "user", Content: user},
		},
	}
	applyModelParamsToLLMRequest(&req, selectedModel.ModelParams)
	resp, err := s.llmClient.TextInference(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("regenerate segment: %w", err)
	}
	out, perr := parseContentResult(resp.Content)
	if perr != nil {
		return nil, perr
	}

	cur, _ := segs[index].(map[string]any)
	if cur == nil {
		cur = map[string]any{}
	}
	if v, ok := out["words"].(string); ok && strings.TrimSpace(v) != "" {
		cur["words"] = strings.TrimSpace(v)
	}
	if v, ok := out["subtitle"].(string); ok && strings.TrimSpace(v) != "" {
		cur["subtitle"] = strings.TrimSpace(v)
	}
	if v, ok := out["phase"].(string); ok && strings.TrimSpace(v) != "" {
		cur["phase"] = strings.TrimSpace(v)
	}
	segs[index] = cur
	draft["segments"] = segs

	bodyRaw, _ := json.Marshal(draft)
	pkgRaw, _ := json.Marshal(draft["publish_package"])
	title := draftTitle(draft)
	if err := s.store.updateContentItemV2(ctx, tenantID, contentID, "script", title, string(bodyRaw), pkgRaw, item.Images); err != nil {
		return nil, err
	}
	s.chargeArticle(ctx, tenantID, contentID, "script", generationKeyOrDefault(requestID))
	return cur, nil
}

func segText(segs []any, i int) string {
	if i < 0 || i >= len(segs) {
		return "（无）"
	}
	m, _ := segs[i].(map[string]any)
	if m == nil {
		return "（无）"
	}
	return fmt.Sprintf("[%v] %v", m["phase"], m["words"])
}

// RegenerateScriptSegmentHandler POST /content-items/{id}/actions/regenerate-segment
func (h *Handler) RegenerateScriptSegmentHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	var req struct {
		Index     int    `json:"index"`
		RequestID string `json:"request_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	ctx := withGenerationKey(r.Context(), req.RequestID)
	seg, err := h.service.RegenerateScriptSegment(ctx, tenantID, id, req.Index, req.RequestID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"segment": seg})
}
