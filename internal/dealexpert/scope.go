package dealexpert

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/freeasyman/lingce-api/internal/dealexpertpermission"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/auth"
)

// dealScope 描述一次请求能看到的数据范围。
// 角色只决定「能不能进赢客专家、是不是负责人」，具体可见到哪些员工的数据
// 由 dealexpertpermission 的 data_scope 统一决定：
//   - self  ：employee_id = 当前员工
//   - custom：employee_id IN visible_employee_ids
//   - tenant：本租户全部（仅管理员）
//
// 所有列表/详情/导出都只使用这里解析出的 EmployeeIDs，不在页面层各自判断。
type dealScope struct {
	TenantID         int64
	EmployeeIDs      []int64 // nil 表示全机构；非 nil（含空切片）表示精确可见集合
	DataScope        string
	Manager          bool
	RoleCode         string
	ShareRecordingID *int64 // 非空=只读单条（凭码看结果）
}

// ScopeRule 是「角色 → 能否进入/是否负责人」的纯决策结果，便于单测和验收脚本复用。
type ScopeRule struct {
	Allowed      bool
	AllEmployees bool
	Code         string
	Reason       string
}

// EvaluateDealScope 只根据角色判断能否进入赢客专家以及是否负责人，不依赖数据库和 HTTP。
// dealManagerRoles 是“负责人”角色集合；数据可见范围在 resolveDealScope 里再按 data_scope 收敛。
// 各机构角色命名不完全一致（admin/director/operating_manager/...），在这里统一收敛。
var dealManagerRoles = map[string]bool{
	"admin":                true,
	"director":             true,
	"president":            true,
	"dean":                 true,
	"manager":              true,
	"sales_manager":        true,
	"operating_manager":    true,
	"reception_manager":    true,
	"operating_supervisor": true,
	"marketing_manager":    true,
}

func EvaluateDealScope(roles []string) ScopeRule {
	manager := false
	for _, role := range roles {
		if dealManagerRoles[role] {
			manager = true
			break
		}
	}
	consultant := hasRole(roles, "consultant")
	if manager {
		return ScopeRule{Allowed: true, AllEmployees: true, Code: "manager", Reason: "主管/院长可进入赢客专家"}
	}
	if consultant {
		return ScopeRule{Allowed: true, AllEmployees: false, Code: "consultant", Reason: "咨询师只看自己负责的接待"}
	}
	if len(roles) > 0 {
		return ScopeRule{Allowed: false, Code: "denied", Reason: "当前账号没有赢客专家权限，请联系机构管理员分配角色"}
	}
	return ScopeRule{Allowed: false, Code: "unassigned", Reason: "账号尚未分配机构角色，请联系机构管理员开通赢客专家"}
}

func (s *dealScope) allowsAllEmployees() bool { return s.EmployeeIDs == nil }

func (s *dealScope) allowsEmployee(employeeID int64) bool {
	if s == nil {
		return false
	}
	if s.allowsAllEmployees() {
		return true
	}
	for _, id := range s.EmployeeIDs {
		if id == employeeID {
			return true
		}
	}
	return false
}

func (h *Handler) employeeRoles(ctx context.Context, employeeID int64) []string {
	rows, err := h.pool.Query(ctx, `
		SELECT DISTINCT lower(trim(role_code))
		FROM institution_employee_roles
		WHERE employee_id = $1 AND trim(COALESCE(role_code, '')) <> ''`, employeeID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	roles := make([]string, 0, 3)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return roles
		}
		roles = append(roles, code)
	}
	return roles
}

func hasRole(roles []string, target string) bool {
	for _, role := range roles {
		if role == target {
			return true
		}
	}
	return false
}

func (h *Handler) resolveDealScope(r *http.Request) (*dealScope, *tenantError) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		return nil, &tenantError{status: http.StatusUnauthorized, message: "invalid token"}
	}
	if claims.UserType == auth.UserTypeAdmin {
		scope, err := tenancy.ResolveScope(r.Context(), h.pool, claims, r.URL.Query().Get("tenant_id"))
		if err != nil {
			if strings.Contains(err.Error(), "access") {
				return nil, &tenantError{status: http.StatusForbidden, message: err.Error()}
			}
			return nil, &tenantError{status: http.StatusBadRequest, message: err.Error()}
		}
		if scope == nil || scope.TenantID == nil {
			return nil, &tenantError{status: http.StatusBadRequest, message: "tenant_id is required"}
		}
		return &dealScope{TenantID: *scope.TenantID, RoleCode: "admin", DataScope: dealexpertpermission.DataScopeTenant, Manager: true}, nil
	}

	if claims.TenantID == nil || *claims.TenantID <= 0 {
		return nil, &tenantError{status: http.StatusForbidden, message: "no tenant access"}
	}
	tenantID := *claims.TenantID
	// 凭码看结果（share）：只读单条，不查员工权限。
	if claims.UserType == auth.UserTypeShare {
		if claims.ShareRecordingID == nil || *claims.ShareRecordingID <= 0 {
			return nil, &tenantError{status: http.StatusForbidden, message: "invalid share token"}
		}
		// 链接必须仍在有效期内（删除/过期短链即“撤销”）：每次请求都校验。
		if h.pool != nil {
			var valid bool
			_ = h.pool.QueryRow(r.Context(), `
				SELECT EXISTS (
					SELECT 1 FROM deal_short_links
					WHERE code = $1 AND tenant_id = $2 AND recording_id = $3 AND expires_at > NOW()
				)
			`, claims.ShareCode, tenantID, *claims.ShareRecordingID).Scan(&valid)
			if !valid {
				return nil, &tenantError{status: http.StatusForbidden, message: "分享链接已失效"}
			}
		}
		return &dealScope{
			TenantID:         tenantID,
			EmployeeIDs:      []int64{claims.UserID},
			DataScope:        "self",
			ShareRecordingID: claims.ShareRecordingID,
		}, nil
	}
	// 员工产品权限（deal_expert_permission_assignments）是赢客专家的开通依据。
	// 运营/市场等非机构「咨询师」角色只要产品权限已开通，也应能进入赢客专家。
	assignment, assignErr := h.access.Get(r.Context(), tenantID, claims.UserID)
	if assignErr != nil {
		return nil, &tenantError{status: http.StatusInternalServerError, message: "解析赢客专家权限失败"}
	}
	if assignment != nil {
		if !assignment.Enabled {
			return nil, &tenantError{status: http.StatusForbidden, message: "赢客专家未开通，请联系机构管理员开通"}
		}
		visibility := dealexpertpermission.ResolveVisibility(
			assignment.DataScope,
			assignment.VisibleEmployeeIDs,
			claims.UserID,
			assignment.RoleCode == dealexpertpermission.RoleAdmin,
		)
		return &dealScope{
			TenantID:    tenantID,
			EmployeeIDs: visibility.VisibilityEmployeeIDs(),
			DataScope:   visibility.Scope,
			Manager:     visibility.All,
			RoleCode:    assignment.RoleCode,
		}, nil
	}
	roles := h.employeeRoles(r.Context(), claims.UserID)
	roleCode := ""
	if len(roles) > 0 {
		roleCode = strings.Join(roles, ",")
	}

	visibility, err := h.access.VisibilityFor(r.Context(), tenantID, claims.UserID)
	if err != nil {
		return nil, &tenantError{status: http.StatusInternalServerError, message: "解析数据可见范围失败"}
	}
	rule := EvaluateDealScope(roles)
	// 机构管理员固定全机构（即使机构角色表还没补 admin 角色）。
	if !rule.Allowed && !visibility.All {
		// 随访人员不自动看到销售顾虑与话术；普通员工没有赢客专家权限。
		return nil, &tenantError{status: http.StatusForbidden, message: rule.Reason}
	}
	return &dealScope{
		TenantID:    tenantID,
		EmployeeIDs: visibility.VisibilityEmployeeIDs(),
		DataScope:   visibility.Scope,
		Manager:     rule.AllEmployees || visibility.All,
		RoleCode:    roleCode,
	}, nil
}

func (h *Handler) checkRecordingAccess(ctx context.Context, scope *dealScope, recordingID int64) *tenantError {
	// 只读单条 token：只能看被分享的那一条。
	if scope.ShareRecordingID != nil {
		if recordingID != *scope.ShareRecordingID {
			return &tenantError{status: http.StatusForbidden, message: "该链接只能查看被分享的那一条"}
		}
		return nil
	}
	if scope.allowsAllEmployees() {
		return nil
	}
	consultantID, err := h.service.RecordingConsultant(ctx, scope.TenantID, recordingID)
	if err != nil {
		return &tenantError{status: http.StatusNotFound, message: "recording not found"}
	}
	if !scope.allowsEmployee(consultantID) {
		return &tenantError{status: http.StatusForbidden, message: "无权访问该接待"}
	}
	return nil
}

func (h *Handler) checkEncounterAccess(ctx context.Context, scope *dealScope, encounterID int64) *tenantError {
	if scope.allowsAllEmployees() {
		return nil
	}
	consultantID, err := h.service.EncounterConsultant(ctx, scope.TenantID, encounterID)
	if err != nil {
		return &tenantError{status: http.StatusNotFound, message: "encounter not found"}
	}
	if !scope.allowsEmployee(consultantID) {
		return &tenantError{status: http.StatusForbidden, message: "无权访问该接待"}
	}
	return nil
}

// checkSalesTaskAccess 用于 encounter_id<=0 的历史销售任务：没有可解析的接待时，
// 先按任务关联的录音归属校验；录音已删除/缺失时再回落到任务负责人。
// 管理员/负责人仍直接放行；普通咨询师不能读/改别人的无接待任务。
func (h *Handler) checkSalesTaskAccess(ctx context.Context, scope *dealScope, recordingID int64, ownerEmployeeID *int64) *tenantError {
	if scope.allowsAllEmployees() {
		return nil
	}
	if recordingID > 0 {
		ownerID, err := h.service.RecordingConsultant(ctx, scope.TenantID, recordingID)
		if err == nil {
			if salesTaskAccessAllowed(scope, ownerID, true, ownerEmployeeID) {
				return nil
			}
			return &tenantError{status: http.StatusForbidden, message: "无权访问该跟进任务"}
		}
	}
	if salesTaskAccessAllowed(scope, 0, false, ownerEmployeeID) {
		return nil
	}
	return &tenantError{status: http.StatusForbidden, message: "无权访问该跟进任务"}
}

// salesTaskAccessAllowed 是 checkSalesTaskAccess 的纯决策部分：
// recordingFound=true 时以录音归属为准；false 时回落到任务负责人。
func salesTaskAccessAllowed(scope *dealScope, recordingOwnerID int64, recordingFound bool, ownerEmployeeID *int64) bool {
	if scope.allowsAllEmployees() {
		return true
	}
	if recordingFound {
		return scope.allowsEmployee(recordingOwnerID)
	}
	return ownerEmployeeID != nil && *ownerEmployeeID > 0 && scope.allowsEmployee(*ownerEmployeeID)
}

// checkOutcomeAccess 校验一笔业绩是否落在当前数据可见范围内。
func (h *Handler) checkOutcomeAccess(ctx context.Context, scope *dealScope, outcomeID int64, action string) *tenantError {
	if scope.allowsAllEmployees() {
		return nil
	}
	employeeID, err := h.service.OutcomeEmployee(ctx, scope.TenantID, outcomeID)
	if err != nil {
		if errors.Is(err, ErrOutcomeNotFound) {
			return &tenantError{status: http.StatusNotFound, message: "outcome not found"}
		}
		return &tenantError{status: http.StatusInternalServerError, message: "读取业绩归属失败"}
	}
	if !scope.allowsEmployee(employeeID) {
		return &tenantError{status: http.StatusForbidden, message: "无权" + action + "该业绩"}
	}
	return nil
}
