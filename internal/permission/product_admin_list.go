package permission

import (
	"context"
	"fmt"
	"sort"
)

// productAdminTables 是各产品「管理员」所在的权限表与角色列。
// 注意：EMR 的角色列叫 emr_role_code，其余产品叫 role_code。
var productAdminTables = []struct {
	Product    string
	Table      string
	RoleColumn string
	RoleCode   string
}{
	{ProductEMR, "emr_permission_assignments", "emr_role_code", "emr_admin"},
	{ProductCompliance, "compliance_permission_assignments", "role_code", "compliance_admin"},
	{ProductFollowup, "followup_permission_assignments", "role_code", "followup_admin"},
	{ProductPatientOps, "patient_ops_permission_assignments", "role_code", "patient_ops_admin"},
	{ProductDealExpert, "deal_expert_permission_assignments", "role_code", "deal_admin"},
	{ProductContent, "content_permission_assignments", "role_code", "content_admin"},
}

// ProductAdminRow 是某产品的管理员员工。
type ProductAdminRow struct {
	Product      string `json:"product"`
	EmployeeID   int64  `json:"employee_id"`
	EmployeeName string `json:"employee_name"`
}

// ListProductAdmins 返回该机构各产品当前的管理员员工（六个产品各一张权限表）。
func ListProductAdmins(ctx context.Context, q Queryer, tenantID int64) ([]ProductAdminRow, error) {
	if q == nil {
		return nil, fmt.Errorf("permission: queryer is nil")
	}
	if tenantID <= 0 {
		return nil, fmt.Errorf("permission: tenant_id is required")
	}
	result := make([]ProductAdminRow, 0, 8)
	availableProducts := make(map[string]bool, len(productAdminTables))
	for _, spec := range productAdminTables {
		exists, err := tableExists(ctx, q, spec.Table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		availableProducts[spec.Product] = true
		rows, err := q.Query(ctx, fmt.Sprintf(`
SELECT a.employee_id, COALESCE(e.full_name, e.name, e.username, '')
FROM %s a
LEFT JOIN employees e ON e.id = a.employee_id AND e.tenant_id = a.tenant_id
WHERE a.tenant_id = $1 AND a.enabled AND a.%s = $2
ORDER BY a.employee_id`, spec.Table, spec.RoleColumn), tenantID, spec.RoleCode)
		if err != nil {
			return nil, fmt.Errorf("permission: list %s admins: %w", spec.Product, err)
		}
		for rows.Next() {
			var item ProductAdminRow
			if err := rows.Scan(&item.EmployeeID, &item.EmployeeName); err != nil {
				rows.Close()
				return nil, fmt.Errorf("permission: scan %s admin: %w", spec.Product, err)
			}
			item.Product = spec.Product
			result = append(result, item)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// 机构管理员是六个产品的默认产品管理员。
	// 部分产品的权限表会把 role_code 写成系统角色（例如随访权限改为系统角色码），
	// 仅按产品管理员角色码查询会漏掉默认管理员；这里统一把机构管理员补进每个产品。
	adminIDs, err := ListInstitutionAdminIDs(ctx, q, tenantID)
	if err != nil {
		return nil, err
	}
	if len(adminIDs) > 0 {
		ids := make([]int64, 0, len(adminIDs))
		for id := range adminIDs {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		names := make(map[int64]string, len(ids))
		nameRows, err := q.Query(ctx, `
SELECT e.id,
       COALESCE(
           NULLIF(NULLIF(e.full_name, 'unknown'), ''),
           NULLIF(NULLIF(e.name, 'unknown'), ''),
           NULLIF(e.username, ''),
           ''
       )
FROM employees e
WHERE e.tenant_id = $1
  AND e.id = ANY($2::bigint[])
  AND e.deleted_at IS NULL`, tenantID, ids)
		if err != nil {
			return nil, fmt.Errorf("permission: list default product admin names: %w", err)
		}
		for nameRows.Next() {
			var id int64
			var name string
			if err := nameRows.Scan(&id, &name); err != nil {
				nameRows.Close()
				return nil, fmt.Errorf("permission: scan default product admin name: %w", err)
			}
			names[id] = name
		}
		nameRows.Close()
		if err := nameRows.Err(); err != nil {
			return nil, err
		}

		seen := make(map[string]map[int64]struct{}, len(availableProducts))
		for _, item := range result {
			if seen[item.Product] == nil {
				seen[item.Product] = make(map[int64]struct{})
			}
			seen[item.Product][item.EmployeeID] = struct{}{}
		}
		for _, spec := range productAdminTables {
			if !availableProducts[spec.Product] {
				continue
			}
			if seen[spec.Product] == nil {
				seen[spec.Product] = make(map[int64]struct{})
			}
			for _, id := range ids {
				if _, ok := seen[spec.Product][id]; ok {
					continue
				}
				result = append(result, ProductAdminRow{
					Product:      spec.Product,
					EmployeeID:   id,
					EmployeeName: names[id],
				})
				seen[spec.Product][id] = struct{}{}
			}
		}
	}

	productOrder := make(map[string]int, len(productAdminTables))
	for i, spec := range productAdminTables {
		productOrder[spec.Product] = i
	}
	sort.SliceStable(result, func(i, j int) bool {
		if productOrder[result[i].Product] != productOrder[result[j].Product] {
			return productOrder[result[i].Product] < productOrder[result[j].Product]
		}
		return result[i].EmployeeID < result[j].EmployeeID
	})

	return result, nil
}
