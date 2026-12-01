package recording

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// EmployeeConsultationScope 返回员工查看接诊记录时的听写病历数据范围。
// ok=false 表示该员工没有 emr consultation.read 权限。
type EmployeeConsultationScope struct {
	OK            bool
	Scope         string // self / department / tenant
	DepartmentIDs []int64
}

func (s *Store) EmployeeConsultationScope(ctx context.Context, tenantID, employeeID int64) (EmployeeConsultationScope, error) {
	const query = `
		SELECT ep.enabled, COALESCE(ep.scope, ''), COALESCE((
			SELECT array_agg(ed.department_id ORDER BY ed.department_id)
			FROM employee_departments ed
			WHERE ed.tenant_id = ep.tenant_id AND ed.employee_id = ep.employee_id
		), '{}'::bigint[])
		FROM emr_permission_assignments ep
		WHERE ep.tenant_id = $1 AND ep.employee_id = $2 AND ep.enabled = TRUE
		  AND (ep.emr_role_code = 'emr_admin' OR EXISTS (
			SELECT 1 FROM jsonb_array_elements_text(ep.abilities_json) AS t(v) WHERE t.v = 'consultation.read'
		  ))
		LIMIT 1
	`
	var enabled bool
	var scope string
	var departmentIDs []int64
	if err := s.pool.QueryRow(ctx, query, tenantID, employeeID).Scan(&enabled, &scope, &departmentIDs); err != nil {
		if err == pgx.ErrNoRows {
			return EmployeeConsultationScope{}, nil
		}
		return EmployeeConsultationScope{}, fmt.Errorf("load consultation scope: %w", err)
	}
	return EmployeeConsultationScope{OK: enabled, Scope: scope, DepartmentIDs: departmentIDs}, nil
}
