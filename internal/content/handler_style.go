package content

import (
	"encoding/json"
	"net/http"

	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 出图样式接口：候选池 / 智能推荐 / 逐图提示词。
//
//	GET  /api/v1/content-style/catalog            候选池（前端「自己组合」用）
//	POST /api/v1/content-style/actions/recommend  智能推荐 3 个组合
//	POST /api/v1/content-style/actions/prompts    按选定样式生成逐图提示词

// GetStyleCatalog 返回候选池（画风 / 版式 / 配色），带展示图片地址。
func (h *Handler) GetStyleCatalog(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	catalog, err := h.service.LoadStyleCatalog(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, catalog)
}

// RecommendStyle 智能推荐样式组合。
func (h *Handler) RecommendStyle(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req StyleRecommendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	result, err := h.service.RecommendStyleCandidates(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, result)
}

// BuildStylePrompts 按选定样式生成逐图生图提示词。
func (h *Handler) BuildStylePrompts(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req StylePromptsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	result, err := h.service.BuildStylePrompts(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, result)
}

func (h *Handler) registerStyleRoutes(mux *http.ServeMux, deps router.RouteDeps) {
	routes := []router.Route{
		{Method: "GET", Path: "/api/v1/content-style/catalog", Handler: h.GetStyleCatalog, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-style/actions/recommend", Handler: h.RecommendStyle, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-style/actions/prompts", Handler: h.BuildStylePrompts, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-style/brand-palette", Handler: h.BrandPaletteHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-style/actions/article-cover", Handler: h.ArticleCoverHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-style/actions/article-inline-plan", Handler: h.ArticleInlinePlanHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
	}
	router.Register(mux, routes, deps)
}

// ArticleCoverHandler 生成公众号封面提示词（handraw §5：摘要→受众→隐喻→2.35:1 封面）。
func (h *Handler) ArticleCoverHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req ArticleCoverRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	res, err := h.service.ArticleCover(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, res)
}

// ArticleInlinePlanHandler 规划文章插图点位（handraw §6：编辑级点位 + 全篇单风格 + 4:3）。
func (h *Handler) ArticleInlinePlanHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req ArticleInlinePlanRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	res, err := h.service.ArticleInlinePlan(r.Context(), tenantID, req)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, res)
}

// BrandPaletteHandler 从机构 logo 提取品牌色（机构级缓存，logo 变了才重算）。
//
// GET /api/v1/content-style/brand-palette
func (h *Handler) BrandPaletteHandler(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	p := h.service.orgBrandPalette(r.Context(), tenantID)
	if p == nil {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{"colors": []BrandColor{}})
		return
	}
	httputil.WriteJSON(w, http.StatusOK, map[string]any{"colors": p.Colors})
}
