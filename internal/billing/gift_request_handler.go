package billing

// 赠量审批流的运营端接口（仅平台运营 admin）。
//
//	POST /api/v1/ops/billing/gift-requests                    提交
//	GET  /api/v1/ops/billing/gift-requests                    列表（tenant_id / status / 分页）
//	GET  /api/v1/ops/billing/gift-requests/{requestId}        单据详情
//	POST /api/v1/ops/billing/gift-requests/{requestId}/approve 审批
//	POST /api/v1/ops/billing/gift-requests/{requestId}/reject  驳回
//	POST /api/v1/ops/billing/gift-requests/{requestId}/grant   发放
//
// 旧的「直接赠送」入口（POST /institutions/{id}/gifts）已删除：赠量只能走审批流。

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

const maxGiftRequestBodyBytes = 1 << 20

// giftRequestRoutes 是赠量审批流的全部路由。
func (h *Handler) giftRequestRoutes() []router.Route {
	ops := func(method, path string, handler http.HandlerFunc) router.Route {
		return router.Route{Method: method, Path: path, Handler: handler, Auth: true, AllowedUserTypes: []string{"admin"}}
	}
	base := "/api/v1/ops/billing/gift-requests"
	return []router.Route{
		ops("POST", base, h.CreateGiftRequest),
		ops("GET", base, h.ListGiftRequests),
		ops("GET", base+"/{requestId}", h.GetGiftRequest),
		ops("POST", base+"/{requestId}/approve", h.ApproveGiftRequest),
		ops("POST", base+"/{requestId}/reject", h.RejectGiftRequest),
		ops("POST", base+"/{requestId}/grant", h.GrantGiftRequest),
	}
}

// decodeGiftRequestBody 解析请求体（空 body 允许，用于 approve/grant）。
func decodeGiftRequestBody(r *http.Request, target any) error {
	if target == nil {
		return nil
	}
	decoder := json.NewDecoder(io.LimitReader(r.Body, maxGiftRequestBodyBytes))
	if err := decoder.Decode(target); err != nil && err != io.EOF {
		return err
	}
	return nil
}

// CreateGiftRequest 提交赠量单据。
func (h *Handler) CreateGiftRequest(w http.ResponseWriter, r *http.Request) {
	adminID, ok := requireAdminActor(w, r)
	if !ok {
		return
	}
	var req GiftRequestCreate
	if err := decodeGiftRequestBody(r, &req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	item, err := h.institutions.CreateGiftRequest(r.Context(), req, adminID)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, item)
}

// ListGiftRequests 查询赠量单据。
func (h *Handler) ListGiftRequests(w http.ResponseWriter, r *http.Request) {
	query := GiftRequestQuery{Status: r.URL.Query().Get("status")}
	if raw := strings.TrimSpace(r.URL.Query().Get("tenant_id")); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value < 0 {
			httputil.WriteBadRequest(w, "tenant_id must be a positive integer")
			return
		}
		query.TenantID = value
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page")); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil {
			query.Page = value
		}
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("page_size")); raw != "" {
		if value, err := strconv.Atoi(raw); err == nil {
			query.PageSize = value
		}
	}
	page, err := h.institutions.ListGiftRequests(r.Context(), query)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteSuccess(w, page)
}

// GetGiftRequest 单据详情。
func (h *Handler) GetGiftRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := requireGiftRequestID(w, r)
	if !ok {
		return
	}
	item, err := h.institutions.store.GetGiftRequest(r.Context(), id)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteSuccess(w, item)
}

// ApproveGiftRequest 审批通过。
func (h *Handler) ApproveGiftRequest(w http.ResponseWriter, r *http.Request) {
	id, adminID, ok := requireGiftRequestActor(w, r)
	if !ok {
		return
	}
	var req GiftRequestDecision
	if err := decodeGiftRequestBody(r, &req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	item, err := h.institutions.ApproveGiftRequest(r.Context(), id, req, adminID)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteSuccess(w, item)
}

// RejectGiftRequest 驳回。
func (h *Handler) RejectGiftRequest(w http.ResponseWriter, r *http.Request) {
	id, adminID, ok := requireGiftRequestActor(w, r)
	if !ok {
		return
	}
	var req GiftRequestDecision
	if err := decodeGiftRequestBody(r, &req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	item, err := h.institutions.RejectGiftRequest(r.Context(), id, req, adminID)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteSuccess(w, item)
}

// GrantGiftRequest 发放（调用加量/赠送的同一段事务逻辑并回填单据）。
func (h *Handler) GrantGiftRequest(w http.ResponseWriter, r *http.Request) {
	id, adminID, ok := requireGiftRequestActor(w, r)
	if !ok {
		return
	}
	institution, item, err := h.institutions.GrantGiftRequest(r.Context(), id, adminID)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"institution": institution, "request": item})
}

// requireGiftRequestID 解析路径里的单据 id。
func requireGiftRequestID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	return requirePathID(w, r, "requestId", "Invalid gift request ID")
}

// requireGiftRequestActor 解析单据 id 与操作人。
func requireGiftRequestActor(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	id, ok := requireGiftRequestID(w, r)
	if !ok {
		return 0, 0, false
	}
	adminID, ok := requireAdminActor(w, r)
	if !ok {
		return 0, 0, false
	}
	return id, adminID, true
}
