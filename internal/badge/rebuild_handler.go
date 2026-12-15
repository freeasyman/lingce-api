package badge

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/permission"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// isBadgeAssignmentManager 判断当前用户是否可做「绑定/换绑」：
// 平台管理员（灵策运营）可跨机构；机构管理员只能管本机构工牌。
func (h *Handler) isBadgeAssignmentManager(ctx context.Context, claims *auth.Claims) bool {
	if claims == nil {
		return false
	}
	if claims.UserType == auth.UserTypeAdmin {
		return true
	}
	if claims.TenantID == nil || *claims.TenantID <= 0 {
		return false
	}
	isAdmin, err := permission.IsInstitutionAdmin(ctx, h.service.store.pool, *claims.TenantID, claims.UserID)
	return err == nil && isAdmin
}

func (h *Handler) RebuildRefreshAllBadgeStatus(w http.ResponseWriter, r *http.Request) {
	resp, err := h.service.V2RefreshAllRealtimeStatus(r.Context())
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

// RebuildGetBadgeLiveStatus 按需读取供应商实时状态（电量/在线），并回写快照。
func (h *Handler) RebuildGetBadgeLiveStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "Invalid badge ID")
		return
	}
	// 机构员工只能读本机构设备，避免用 id 越权查别家工牌。
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	if claims.UserType != auth.UserTypeAdmin {
		device, _, lookupErr := h.service.store.V2GetDeviceByID(r.Context(), id)
		if lookupErr != nil {
			httputil.WriteNotFound(w, "工牌不存在")
			return
		}
		if claims.TenantID == nil || device.TenantID == nil || *claims.TenantID != *device.TenantID {
			httputil.WriteForbidden(w, "无权查看该工牌")
			return
		}
	}
	resp, err := h.service.V2GetLiveStatus(r.Context(), id)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (h *Handler) RebuildListBadgeDevices(w http.ResponseWriter, r *http.Request) {
	req := h.parseRebuildListRequest(r)
	items, total, err := h.service.RebuildListBadgeDevices(r.Context(), req)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WritePaginated(w, items, int64(total), req.Page, req.PageSize)
}

func (h *Handler) RebuildListPendingAcceptanceDevices(w http.ResponseWriter, r *http.Request) {
	req := h.parseRebuildListRequest(r)
	items, total, err := h.service.RebuildListPendingAcceptanceDevices(r.Context(), req)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WritePaginated(w, items, int64(total), req.Page, req.PageSize)
}

func (h *Handler) RebuildListMonitoringDevices(w http.ResponseWriter, r *http.Request) {
	req := h.parseRebuildListRequest(r)
	items, total, err := h.service.RebuildListMonitoringDevices(r.Context(), req)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WritePaginated(w, items, int64(total), req.Page, req.PageSize)
}

func (h *Handler) RebuildGetBadgeDevice(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	item, err := h.service.RebuildGetBadgeDeviceByID(r.Context(), id)
	if err != nil {
		httputil.WriteNotFound(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, item)
}

func (h *Handler) RebuildGetBadgeDeviceHealth(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	item, err := h.service.RebuildGetBadgeDeviceByID(r.Context(), id)
	if err != nil {
		httputil.WriteNotFound(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]interface{}{
		"device_id":            item.ID,
		"device_no":            item.DeviceNo,
		"health_level":         item.HealthLevel,
		"battery_level":        item.BatteryLevel,
		"last_online_at":       item.LastOnlineAt,
		"last_health_check_at": item.LastHealthCheckAt,
		"health_check_result":  item.HealthCheckResult,
	})
}

func (h *Handler) RebuildListBadgeDeviceLogs(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	items, err := h.service.RebuildListBadgeDeviceLogs(r.Context(), id)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, items)
}

func (h *Handler) RebuildListBadgeAssignmentLogs(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	items, err := h.service.RebuildListBadgeAssignmentLogs(r.Context(), id)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, items)
}

func (h *Handler) RebuildImportBadgeDevices(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can import badge devices")
		return
	}
	var req RebuildBadgeImportRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid body")
		return
	}
	resp, err := h.service.RebuildImportBadgeDevices(r.Context(), req, claims.UserID, "")
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (h *Handler) RebuildAcceptBadgeDevice(w http.ResponseWriter, r *http.Request) {
	h.rebuildRunStatusAction(w, r, h.service.RebuildAcceptBadgeDevice)
}

func (h *Handler) RebuildRunAcceptanceCheck(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can operate badge devices")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	resp, err := h.service.RebuildRunAcceptanceCheck(r.Context(), id, claims.UserID, "")
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (h *Handler) RebuildRejectAcceptance(w http.ResponseWriter, r *http.Request) {
	h.rebuildRunStatusAction(w, r, h.service.RebuildRejectAcceptance)
}

func (h *Handler) RebuildReclaimBadgeDevice(w http.ResponseWriter, r *http.Request) {
	h.rebuildRunStatusAction(w, r, h.service.RebuildReclaimBadgeDevice)
}

func (h *Handler) RebuildRestockBadgeDevice(w http.ResponseWriter, r *http.Request) {
	h.rebuildRunStatusAction(w, r, h.service.RebuildRestockBadgeDevice)
}

func (h *Handler) RebuildRetireBadgeDevice(w http.ResponseWriter, r *http.Request) {
	h.rebuildRunStatusAction(w, r, h.service.RebuildRetireBadgeDevice)
}

func (h *Handler) RebuildAssignBadgeDevice(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if !h.isBadgeAssignmentManager(r.Context(), claims) {
		httputil.WriteForbidden(w, "only admin or institution admin can assign badge devices")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	var req RebuildBadgeAssignRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid body")
		return
	}
	// 机构管理员只能把工牌分配到本机构，强制 tenant_id 收敛到自己机构。
	var scopeTenantID *int64
	if claims.UserType != auth.UserTypeAdmin && claims.TenantID != nil {
		req.TenantID = *claims.TenantID
		scopeTenantID = claims.TenantID
	}
	if err := h.service.RebuildAssignBadgeDevice(r.Context(), id, req, claims.UserID, "", scopeTenantID); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]string{"message": "ok"})
}

func (h *Handler) parseRebuildListRequest(r *http.Request) RebuildBadgeDeviceListRequest {
	claims := middleware.GetUserClaims(r.Context())
	req := RebuildBadgeDeviceListRequest{}
	if claims != nil && claims.UserType != auth.UserTypeAdmin && claims.TenantID != nil && *claims.TenantID > 0 {
		req.TenantID = claims.TenantID
	}
	if v := r.URL.Query().Get("tenant_id"); v != "" && (claims == nil || claims.UserType == auth.UserTypeAdmin) {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			req.TenantID = &parsed
		}
	}
	if v := r.URL.Query().Get("employee_id"); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			req.EmployeeID = &parsed
		}
	}
	if v := strings.TrimSpace(r.URL.Query().Get("employee_keyword")); v != "" {
		req.EmployeeKey = &v
	}
	if v := r.URL.Query().Get("badge_status"); v != "" {
		req.BadgeStatus = &v
	}
	if v := r.URL.Query().Get("position"); v != "" {
		req.Position = &v
	}
	if v := r.URL.Query().Get("availability"); v != "" {
		req.Availability = &v
	}
	if v := r.URL.Query().Get("health_level"); v != "" {
		req.HealthLevel = &v
	}
	if v := r.URL.Query().Get("device_no"); v != "" {
		req.DeviceNo = &v
	}
	if v := strings.TrimSpace(r.URL.Query().Get("device_type")); v != "" {
		req.DeviceType = &v
	}
	req.Page, _ = strconv.Atoi(r.URL.Query().Get("page"))
	req.PageSize, _ = strconv.Atoi(r.URL.Query().Get("page_size"))
	return req
}

func (h *Handler) RebuildBatchSetAvailability(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can operate badge devices")
		return
	}
	var req RebuildBadgeBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid body")
		return
	}
	updated, skipped, err := h.service.RebuildBatchSetAvailability(r.Context(), req, claims.UserID)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]interface{}{
		"updated": updated,
		"skipped": skipped,
	})
}

func (h *Handler) RebuildChangeBadgePlacement(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can operate badge devices")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	var req RebuildBadgePlacementRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid body")
		return
	}
	resp, err := h.service.RebuildChangeBadgePlacement(r.Context(), id, req, claims.UserID, "")
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (h *Handler) RebuildSwapBadgeDevice(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if !h.isBadgeAssignmentManager(r.Context(), claims) {
		httputil.WriteForbidden(w, "only admin or institution admin can operate badge devices")
		return
	}
	oldID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	var req RebuildBadgeSwapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid body")
		return
	}
	var scopeTenantID *int64
	if claims.UserType != auth.UserTypeAdmin {
		scopeTenantID = claims.TenantID
	}
	resp, err := h.service.RebuildSwapBadgeDevices(r.Context(), oldID, req, claims.UserID, "", scopeTenantID)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (h *Handler) rebuildRunStatusAction(w http.ResponseWriter, r *http.Request, fn func(context.Context, int64, string, int64, string) error) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can operate badge devices")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid id")
		return
	}
	var req RebuildBadgeDeviceActionRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httputil.WriteBadRequest(w, "invalid body")
			return
		}
	}
	if err := fn(r.Context(), id, req.Reason, claims.UserID, ""); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]string{"message": "ok"})
}
