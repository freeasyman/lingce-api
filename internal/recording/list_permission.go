package recording

import (
	"context"

	"github.com/freeasyman/lingce-api/pkg/auth"
)

// consultationListScope 是列表可见范围：scope 为空表示不额外限制（管理员/赢客专家路径）。
type consultationListScope struct {
	allowed       bool
	scope         string
	departmentIDs []int64
}

// resolveConsultationListScope 判断当前账号能否查看接诊记录，并返回听写病历数据范围。
// 放行顺序：平台管理员 → 机构管理员 → emr consultation.read（带 self/department/tenant 范围）
// → 赢客专家 deal.consultation.read（保持原有租户范围）。
func (h *Handler) resolveConsultationListScope(ctx context.Context, claims *auth.Claims, tenantID int64, tenantIDs []int64) (consultationListScope, error) {
	if claims == nil {
		return consultationListScope{}, nil
	}
	if claims.UserType == auth.UserTypeAdmin {
		return consultationListScope{allowed: true}, nil
	}
	target := tenantID
	if target <= 0 && len(tenantIDs) > 0 {
		target = tenantIDs[0]
	}
	if target <= 0 {
		return consultationListScope{}, nil
	}
	if h.isTenantRecordingAdmin(ctx, target, claims.UserID) {
		return consultationListScope{allowed: true}, nil
	}
	emrScope, err := h.service.store.EmployeeConsultationScope(ctx, target, claims.UserID)
	if err != nil {
		return consultationListScope{}, err
	}
	if emrScope.OK {
		return consultationListScope{allowed: true, scope: emrScope.Scope, departmentIDs: emrScope.DepartmentIDs}, nil
	}
	dealAllowed, err := h.service.store.EmployeeHasDealAbility(ctx, target, claims.UserID, "deal.consultation.read")
	if err != nil || dealAllowed {
		return consultationListScope{allowed: dealAllowed}, err
	}
	return consultationListScope{}, nil
}

// canAccessRecordingDetail 判断能否按 id 访问单条接诊记录（详情/回看/关联病历）。
// 只收紧“纯 EMR 用户”：有 consultation.read、且没有 deal/合规能力的调用方，按 EMR 数据范围校验；
// 其他调用方（合规、赢客专家、机构端等）维持原有校验，避免误伤。
func (h *Handler) canAccessRecordingDetail(ctx context.Context, claims *auth.Claims, recording *RecordingResponse) (bool, error) {
	if claims == nil || recording == nil {
		return false, nil
	}
	if claims.UserType == auth.UserTypeAdmin {
		return true, nil
	}
	tenantID := recording.TenantID
	if h.isTenantRecordingAdmin(ctx, tenantID, claims.UserID) {
		return true, nil
	}
	hasEmr, err := h.service.store.EmployeeHasEmrAbility(ctx, tenantID, claims.UserID, "consultation.read")
	if err != nil || !hasEmr {
		// 没有 EMR 查看能力：不是本次收紧的对象，维持现状。
		return true, err
	}
	dealOK, err := h.service.store.EmployeeHasDealAbility(ctx, tenantID, claims.UserID, "deal.consultation.read")
	if err != nil || dealOK {
		return true, err
	}
	complianceOK, err := h.service.store.EmployeeHasComplianceAssignment(ctx, tenantID, claims.UserID)
	if err != nil || complianceOK {
		return true, err
	}
	scope, err := h.service.store.EmployeeConsultationScope(ctx, tenantID, claims.UserID)
	if err != nil || !scope.OK {
		return true, err
	}
	switch scope.Scope {
	case "self":
		return recording.EmployeeID == claims.UserID, nil
	case "department":
		if len(scope.DepartmentIDs) == 0 {
			return false, nil
		}
		return h.service.store.EmployeeInDepartments(ctx, tenantID, recording.EmployeeID, scope.DepartmentIDs)
	case "tenant":
		return true, nil
	}
	return false, nil
}

// applyConsultationListScope 把听写病历的数据范围套到录音列表过滤条件上。
func applyConsultationListScope(req *RecordingListRequest, claims *auth.Claims, scope consultationListScope) {
	if claims == nil {
		return
	}
	switch scope.scope {
	case "self":
		self := claims.UserID
		req.EmployeeID = &self
	case "department":
		if len(scope.departmentIDs) == 0 {
			// 没有任何科室归属：按“查不到数据”处理，避免退化为全机构可见。
			none := int64(0)
			req.EmployeeID = &none
			return
		}
		req.DepartmentIDs = scope.departmentIDs
	}
}
