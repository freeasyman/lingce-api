package content

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/freeasyman/lingce-api/internal/router"
)

func (h *Handler) registerImageAssetRoutes(mux *http.ServeMux, deps router.RouteDeps) {
	routes := []router.Route{
		{Method: "GET", Path: "/api/v1/content-items/{id}/image-assets", Handler: h.ListContentImageAssets, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/{id}/image-assets/{assetId}/restore", Handler: h.RestoreImageAsset, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "DELETE", Path: "/api/v1/content-items/{id}/image-assets/{assetId}", Handler: h.DeleteImageAsset, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-images/library", Handler: h.ListImageLibrary, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
	}
	router.Register(mux, routes, deps)
}

// ListContentImageAssets 某篇内容的全部历史图（含"当前在用"标记）。
func (h *Handler) ListContentImageAssets(w http.ResponseWriter, r *http.Request) {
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
	items, err := h.service.ListContentImageAssets(r.Context(), tenantID, id)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": len(items)})
}

// RestoreImageAsset 把历史图设回当前内容。
func (h *Handler) RestoreImageAsset(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err1 := strconv.ParseInt(r.PathValue("id"), 10, 64)
	assetID, err2 := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	if err1 != nil || err2 != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	res, err := h.service.RestoreImageAsset(r.Context(), tenantID, id, assetID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, res)
}

// DeleteImageAsset 客户主动删除一张历史图（软删）。
func (h *Handler) DeleteImageAsset(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err1 := strconv.ParseInt(r.PathValue("id"), 10, 64)
	assetID, err2 := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	if err1 != nil || err2 != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	if err := h.service.DeleteImageAsset(r.Context(), tenantID, id, assetID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"deleted": true})
}

// ListImageLibrary 机构级图片库（跨内容）。
func (h *Handler) ListImageLibrary(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	res, err := h.service.ListTenantImageAssets(r.Context(), tenantID, q.Get("form"), q.Get("keyword"), limit, offset)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, res)
}

// 保证 encoding/json 与 router 被使用（路由表结构变化时的编译保护）
var _ = json.Marshal
