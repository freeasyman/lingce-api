package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// OpsContentItem 是运营管理台「获客内容库」的只读列表项。
// 与内容获客产品里的内容库同源，但额外带 tenant_name，便于跨机构查看。
type OpsContentItem struct {
	ID               int64           `json:"id"`
	TenantID         int64           `json:"tenant_id"`
	TenantName       string          `json:"tenant_name"`
	TopicID          *int64          `json:"topic_id,omitempty"`
	TopicTitle       string          `json:"topic_title,omitempty"`
	Form             string          `json:"form"`
	Title            string          `json:"title"`
	Body             string          `json:"body"`
	PublishPackage   json.RawMessage `json:"publish_package"`
	Images           json.RawMessage `json:"images"`
	Status           string          `json:"status"`
	Channel          string          `json:"channel,omitempty"`
	GenerationStatus string          `json:"generation_status,omitempty"`
	DoctorName       string          `json:"doctor_name,omitempty"`
	DepartmentName   string          `json:"department_name,omitempty"`
	InsightID        *int64          `json:"insight_id,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// listOpsContentItems 按运营账号可见的机构范围列出获客先锋内容库。
// 只读；不返回已删除内容，不暴露编辑/删除能力。
func (s *Store) listOpsContentItems(
	ctx context.Context,
	tenantIDs []int64,
	keyword, status, form string,
	page, pageSize int,
) ([]OpsContentItem, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	keyword = strings.TrimSpace(keyword)
	status = strings.TrimSpace(status)
	form = strings.TrimSpace(form)
	items := make([]OpsContentItem, 0)
	if len(tenantIDs) == 0 {
		return items, 0, nil
	}

	var total int64
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*)
		FROM content_items ci
		LEFT JOIN content_topics ct ON ct.id = ci.topic_id AND ct.tenant_id = ci.tenant_id
		WHERE ci.tenant_id = ANY($1::bigint[])
		  AND ci.deleted_at IS NULL
		  AND ($2 = '' OR ci.title ILIKE '%' || $2 || '%' OR COALESCE(ct.title,'') ILIKE '%' || $2 || '%')
		  AND ($3 = '' OR ci.status = $3)
		  AND ($4 = '' OR ci.form = $4)`,
		tenantIDs, keyword, status, form).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count ops content items: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT ci.id, ci.tenant_id, COALESCE(t.name,''), ci.topic_id, COALESCE(ct.title,''),
		       COALESCE(ci.form,'article'), COALESCE(ci.title,''), COALESCE(ci.body,''),
		       COALESCE(ci.publish_package,'{}'::jsonb), COALESCE(ci.images,'{}'::jsonb),
		       COALESCE(ci.status,'draft'), COALESCE(ci.channel,''), COALESCE(ci.generation_status,''),
		       ci.created_at, ci.updated_at,
		       COALESCE(NULLIF(ci.doctor_name,''), NULLIF(e.name,''), ''),
		       COALESCE(NULLIF(ci.department_name,''), NULLIF(ins.medical_department_name,''), NULLIF(e.medical_department_code,''), ''),
		       ci.insight_id
		FROM content_items ci
		JOIN tenants t ON t.id = ci.tenant_id
		LEFT JOIN content_topics ct ON ct.id = ci.topic_id AND ct.tenant_id = ci.tenant_id
		LEFT JOIN LATERAL (SELECT NULLIF(ct.insight_ids->>0,'')::bigint AS iid) x ON true
		LEFT JOIN content_insights ins ON ins.id = COALESCE(x.iid, ci.insight_id)
		LEFT JOIN employees e ON e.id = ins.employee_id
		WHERE ci.tenant_id = ANY($1::bigint[])
		  AND ci.deleted_at IS NULL
		  AND ($2 = '' OR ci.title ILIKE '%' || $2 || '%' OR COALESCE(ct.title,'') ILIKE '%' || $2 || '%')
		  AND ($3 = '' OR ci.status = $3)
		  AND ($4 = '' OR ci.form = $4)
		ORDER BY ci.id DESC
		LIMIT $5 OFFSET $6`,
		tenantIDs, keyword, status, form, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, fmt.Errorf("list ops content items: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var item OpsContentItem
		if err := rows.Scan(
			&item.ID, &item.TenantID, &item.TenantName, &item.TopicID, &item.TopicTitle,
			&item.Form, &item.Title, &item.Body, &item.PublishPackage, &item.Images,
			&item.Status, &item.Channel, &item.GenerationStatus,
			&item.CreatedAt, &item.UpdatedAt,
			&item.DoctorName, &item.DepartmentName, &item.InsightID,
		); err != nil {
			return nil, 0, fmt.Errorf("scan ops content item: %w", err)
		}
		item.DoctorName = maskPhoneNumber(item.DoctorName)
		if label, ok := medicalDepartmentLabels[item.DepartmentName]; ok {
			item.DepartmentName = label
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate ops content items: %w", err)
	}
	return items, total, nil
}
