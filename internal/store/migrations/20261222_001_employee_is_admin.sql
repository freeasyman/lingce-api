-- 机构管理员身份与岗位角色解耦。
--
-- 背景：此前机构管理员只能通过 institution_employee_roles(role_code=admin) 表示，
-- 一个人只能有一个岗位角色，管理员与医生互斥。本迁移给 employees 增加独立的管理员
-- 身份标记 is_admin，允许员工同时拥有管理员身份和一个业务岗位角色（如医生）。
--
-- 兼容口径：is_admin / employees.role=admin / institution_employee_roles.role_code=admin
-- / employees.is_primary 任一命中均视为机构管理员；旧数据全部回填 is_admin=true。

ALTER TABLE employees
    ADD COLUMN IF NOT EXISTS is_admin BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE employees e
SET is_admin = TRUE,
    updated_at = NOW()
WHERE e.deleted_at IS NULL
  AND COALESCE(e.is_admin, FALSE) = FALSE
  AND (
      COALESCE(e.is_primary, FALSE)
      OR lower(trim(COALESCE(e.role, ''))) = 'admin'
      OR EXISTS (
          SELECT 1
          FROM institution_employee_roles ier
          WHERE ier.tenant_id = e.tenant_id
            AND ier.employee_id = e.id
            AND lower(trim(COALESCE(ier.role_code, ''))) IN ('admin', 'institution_admin')
      )
  );

CREATE INDEX IF NOT EXISTS idx_employees_tenant_is_admin
    ON employees (tenant_id, is_admin);
