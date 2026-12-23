package content

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// ListOpsContentItems 返回运营管理台获客内容库（跨机构只读聚合）。
//
// 机构范围遵循运营账号的可见租户模型：
//   - 不传 tenant_id：返回全部可见机构；
//   - 传 tenant_id：只返回该机构，越权由 tenancy.ResolveScope 拒绝。
func (h *Handler) ListOpsContentItems(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	if claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "admin access required")
		return
	}
	scope, err := tenancy.ResolveScope(r.Context(), h.service.store.pool, claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		message := err.Error()
		if message == "access denied" || message == "no tenant access" {
			httputil.WriteForbidden(w, message)
			return
		}
		httputil.WriteBadRequest(w, message)
		return
	}
	query := r.URL.Query()
	keyword := strings.TrimSpace(query.Get("q"))
	if keyword == "" {
		keyword = strings.TrimSpace(query.Get("keyword"))
	}
	status := strings.TrimSpace(query.Get("status"))
	form := strings.TrimSpace(query.Get("form"))
	page := 1
	if value, parseErr := strconv.Atoi(strings.TrimSpace(query.Get("page"))); parseErr == nil && value > 0 {
		page = value
	}
	pageSize := 20
	if value, parseErr := strconv.Atoi(strings.TrimSpace(query.Get("page_size"))); parseErr == nil && value > 0 {
		pageSize = value
	}
	if pageSize > 100 {
		pageSize = 100
	}
	if len(scope.TenantIDs) == 0 {
		httputil.WritePaginated(w, []OpsContentItem{}, 0, page, pageSize)
		return
	}
	items, total, err := h.service.store.listOpsContentItems(r.Context(), scope.TenantIDs, keyword, status, form, page, pageSize)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WritePaginated(w, items, total, page, pageSize)
}
