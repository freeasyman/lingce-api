package recording

import (
	"context"

	"github.com/freeasyman/lingce-api/pkg/auth"
)

// canListRecordings 判断当前账号能否查看接诊记录列表。
// 放行顺序：平台管理员 → 机构管理员 → emr consultation.read → deal.consultation.read。
func (h *Handler) canListRecordings(ctx context.Context, claims *auth.Claims, tenantID int64, tenantIDs []int64) (bool, error) {
	if claims == nil {
		return false, nil
	}
	if claims.UserType == auth.UserTypeAdmin {
		return true, nil
	}
	target := tenantID
	if target <= 0 && len(tenantIDs) > 0 {
		target = tenantIDs[0]
	}
	if target <= 0 {
		return false, nil
	}
	if h.isTenantRecordingAdmin(ctx, target, claims.UserID) {
		return true, nil
	}
	allowed, err := h.service.store.EmployeeHasEmrAbility(ctx, target, claims.UserID, "consultation.read")
	if err != nil || allowed {
		return allowed, err
	}
	return h.service.store.EmployeeHasDealAbility(ctx, target, claims.UserID, "deal.consultation.read")
}
