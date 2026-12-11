package complianceguard

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/compliancepermission"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 资质台账 handler：正式接口 Auth + AbilityFindingRead/Review，开发环境另注册 /debug/ 免鉴权别名。
//
// 读写权限暂复用核查事项的 read/review ability；后续有资质专用 ability 再替换。
// 署名：DSH
// 时间：2026-12-11

func (h *Handler) writeQualificationList(w http.ResponseWriter, r *http.Request, tenantID int64) {
	items, err := h.service.ListQualifications(r.Context(), tenantID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"qualifications": items})
}

func (h *Handler) createQualification(w http.ResponseWriter, r *http.Request, tenantID, actorID int64) {
	var req QualificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid JSON body")
		return
	}
	item, err := h.service.CreateQualification(r.Context(), tenantID, actorID, req)
	if err != nil {
		if isQualificationValidationError(err) {
			httputil.WriteBadRequest(w, err.Error())
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, item)
}

func (h *Handler) updateQualification(w http.ResponseWriter, r *http.Request, tenantID, actorID int64, id string) {
	var req QualificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid JSON body")
		return
	}
	item, err := h.service.UpdateQualification(r.Context(), tenantID, actorID, id, req)
	if err != nil {
		switch {
		case errors.Is(err, errQualificationNotFound):
			httputil.WriteNotFound(w, "资质记录不存在或已被删除")
		case isQualificationValidationError(err):
			httputil.WriteBadRequest(w, err.Error())
		default:
			httputil.WriteInternalError(w, err.Error())
		}
		return
	}
	httputil.WriteSuccess(w, item)
}

func (h *Handler) deleteQualification(w http.ResponseWriter, r *http.Request, tenantID, actorID int64, id string) {
	err := h.service.DeleteQualification(r.Context(), tenantID, actorID, id)
	if err != nil {
		if errors.Is(err, errQualificationNotFound) {
			httputil.WriteNotFound(w, "资质记录不存在或已被删除")
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]string{"status": "deleted"})
}

// isQualificationValidationError 把字段校验错误与数据库/系统错误区分开，前者返回 400。
func isQualificationValidationError(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "不能为空") ||
		strings.Contains(message, "不能超过") ||
		strings.Contains(message, "有效期格式")
}

// ListQualifications 处理 GET /api/v1/compliance/qualifications。
func (h *Handler) ListQualifications(w http.ResponseWriter, r *http.Request) {
	_, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingRead)
	if !ok {
		return
	}
	h.writeQualificationList(w, r, tenantID)
}

// CreateQualification 处理 POST /api/v1/compliance/qualifications。
func (h *Handler) CreateQualification(w http.ResponseWriter, r *http.Request) {
	claims, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingReview)
	if !ok {
		return
	}
	h.createQualification(w, r, tenantID, claims.UserID)
}

// UpdateQualification 处理 PATCH /api/v1/compliance/qualifications/{id}。
func (h *Handler) UpdateQualification(w http.ResponseWriter, r *http.Request) {
	claims, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingReview)
	if !ok {
		return
	}
	h.updateQualification(w, r, tenantID, claims.UserID, r.PathValue("id"))
}

// DeleteQualification 处理 DELETE /api/v1/compliance/qualifications/{id}。
func (h *Handler) DeleteQualification(w http.ResponseWriter, r *http.Request) {
	claims, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingReview)
	if !ok {
		return
	}
	h.deleteQualification(w, r, tenantID, claims.UserID, r.PathValue("id"))
}

// ListQualificationsDebug 是开发环境免鉴权只读别名，租户从 ?tenant_id= 读取。
func (h *Handler) ListQualificationsDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugQualificationTenant(w, r)
	if !ok {
		return
	}
	h.writeQualificationList(w, r, tenantID)
}

// CreateQualificationDebug 是开发环境免鉴权新增别名。
func (h *Handler) CreateQualificationDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugQualificationTenant(w, r)
	if !ok {
		return
	}
	h.createQualification(w, r, tenantID, 0)
}

// UpdateQualificationDebug 是开发环境免鉴权更新别名。
func (h *Handler) UpdateQualificationDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugQualificationTenant(w, r)
	if !ok {
		return
	}
	h.updateQualification(w, r, tenantID, 0, r.PathValue("id"))
}

// DeleteQualificationDebug 是开发环境免鉴权删除别名。
func (h *Handler) DeleteQualificationDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugQualificationTenant(w, r)
	if !ok {
		return
	}
	h.deleteQualification(w, r, tenantID, 0, r.PathValue("id"))
}

// debugQualificationTenant 统一处理调试接口的环境校验与 tenant_id 解析。
func (h *Handler) debugQualificationTenant(w http.ResponseWriter, r *http.Request) (int64, bool) {
	if !h.debugRoutesEnabled() {
		httputil.WriteForbidden(w, "调试接口仅开发环境可用")
		return 0, false
	}
	tenantID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("tenant_id")), 10, 64)
	if err != nil || tenantID <= 0 {
		httputil.WriteBadRequest(w, "tenant_id is required")
		return 0, false
	}
	return tenantID, true
}
