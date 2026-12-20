-- 随访权限的 role_code 改为系统（机构端）角色码，不再用自造的 followup_admin / followup_staff。
-- 先去掉旧的取值约束（原来只允许两个自造角色码）。
ALTER TABLE followup_permission_assignments DROP CONSTRAINT IF EXISTS chk_followup_permission_role_code;

UPDATE followup_permission_assignments fp
SET role_code = COALESCE(
        (SELECT ier.role_code FROM institution_employee_roles ier
         WHERE ier.tenant_id = fp.tenant_id AND ier.employee_id = fp.employee_id AND COALESCE(ier.role_code, '') <> ''
         ORDER BY ier.id LIMIT 1),
        (SELECT CASE WHEN lower(COALESCE(e.role, '')) = '管理员' THEN 'admin' ELSE lower(COALESCE(e.role, '')) END
         FROM employees e WHERE e.tenant_id = fp.tenant_id AND e.id = fp.employee_id),
        fp.role_code
    ),
    updated_at = NOW()
WHERE fp.role_code IN ('followup_admin', 'followup_staff') OR COALESCE(fp.role_code, '') = '';
