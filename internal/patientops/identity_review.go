package patientops

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// IdentityReviewItem 身份未实名事项或疑似重复组。
type IdentityReviewItem struct {
	ID           string                 `json:"id"`
	Kind         string                 `json:"kind"` // unverified | duplicate
	CustomerID   *int64                 `json:"customer_id,omitempty"`
	CustomerIDs  []int64                `json:"customer_ids,omitempty"`
	CustomerName string                 `json:"customer_name"`
	Reason       string                 `json:"reason"`
	Count        int                    `json:"count"`
	CreatedAt    string                 `json:"created_at,omitempty"`
	Missing      []string               `json:"missing,omitempty"`   // 姓名 | 手机号 | 身份证号
	DupField     string                 `json:"dup_field,omitempty"` // name | phone
	Members      []IdentityReviewMember `json:"members,omitempty"`
}

// IdentityReviewMember 疑似重复组里的候选客户。
type IdentityReviewMember struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Phone      string `json:"phone,omitempty"`
	IDCardTail string `json:"id_card_tail,omitempty"` // 身份证后4位，脱敏展示
	Source     string `json:"source,omitempty"`
	Status     string `json:"status,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	AssignedTo string `json:"assigned_to_name,omitempty"`
}

func (h *Handler) listIdentityReviews(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil || *claims.TenantID <= 0 {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "unverified" && kind != "duplicate" {
		kind = "unverified"
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 500 {
		pageSize = 50
	}
	items, total, err := h.service.identityReviews(r.Context(), *claims.TenantID, kind, page, pageSize)
	if err != nil {
		slog.Error("patientops: identity reviews", "error", err)
		httputil.WriteInternalError(w, "failed to list identity reviews")
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": total, "page": page, "page_size": pageSize})
}

func (s *Service) identityReviews(ctx context.Context, tenantID int64, kind string, page, pageSize int) ([]IdentityReviewItem, int, error) {
	if kind == "duplicate" {
		items, err := s.duplicateIdentityReviews(ctx, tenantID)
		return items, len(items), err
	}

	// 身份未实名：姓名（非占位）+ 手机号 + 身份证号，三者缺任一即未实名。
	// 判定基于客户事实，不看截图/录音的流转状态：即使截图已确认，客户仍可能是占位或缺实名要素。
	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM customers
		WHERE tenant_id=$1 AND deleted_at IS NULL AND (
			name IS NULL OR BTRIM(name)='' OR name ~ '^\[' OR
			phone IS NULL OR BTRIM(phone)='' OR
			COALESCE(NULLIF(TRIM(extra_data->>'id_card'),''),'')=''
		)`, tenantID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count unverified customers: %w", err)
	}

	items := make([]IdentityReviewItem, 0, pageSize)
	rows, err := s.pool.Query(ctx, `
		SELECT id, COALESCE(name,''), COALESCE(phone,''),
		       COALESCE(NULLIF(TRIM(extra_data->>'id_card'),''),''),
		       (name IS NULL OR BTRIM(name)='' OR name ~ '^\[')::int,
		       (phone IS NULL OR BTRIM(phone)='')::int,
		       created_at
		FROM customers
		WHERE tenant_id=$1 AND deleted_at IS NULL AND (
			name IS NULL OR BTRIM(name)='' OR name ~ '^\[' OR
			phone IS NULL OR BTRIM(phone)='' OR
			COALESCE(NULLIF(TRIM(extra_data->>'id_card'),''),'')=''
		)
		ORDER BY ((name IS NULL OR BTRIM(name)='' OR name ~ '^\[')::int +
		          (phone IS NULL OR BTRIM(phone)='')::int +
		          (COALESCE(NULLIF(TRIM(extra_data->>'id_card'),''),'')='')::int) DESC,
		         created_at DESC, id DESC
		LIMIT $2 OFFSET $3`, tenantID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, fmt.Errorf("list unverified customers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name, phone, idCard string
		var missingName, missingPhone int
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &phone, &idCard, &missingName, &missingPhone, &createdAt); err != nil {
			return nil, 0, err
		}
		missing := make([]string, 0, 3)
		if missingName == 1 {
			missing = append(missing, "姓名")
		}
		if missingPhone == 1 {
			missing = append(missing, "手机号")
		}
		if idCard == "" {
			missing = append(missing, "身份证号")
		}
		items = append(items, IdentityReviewItem{
			ID:           fmt.Sprintf("unverified-%d", id),
			Kind:         "unverified",
			CustomerID:   &id,
			CustomerName: name,
			Reason:       "缺" + strings.Join(missing, " · 缺"),
			Count:        1,
			CreatedAt:    createdAt.Format(time.RFC3339),
			Missing:      missing,
		})
	}
	return items, total, rows.Err()
}

// duplicateIdentityReviews 疑似重复：同手机号/同姓名出现多个活客户。
func (s *Service) duplicateIdentityReviews(ctx context.Context, tenantID int64) ([]IdentityReviewItem, error) {
	items := make([]IdentityReviewItem, 0, 32)
	type dup struct {
		key   string
		label string
		ids   []int64
	}
	groups := map[string]*dup{}
	dupRows, err := s.pool.Query(ctx, `
		SELECT 'phone' AS kind, phone AS key, array_agg(id ORDER BY id) AS ids, count(*) AS cnt
		FROM customers
		WHERE tenant_id=$1 AND deleted_at IS NULL AND phone IS NOT NULL AND BTRIM(phone)<>''
		GROUP BY phone HAVING count(*) > 1
		UNION ALL
		SELECT 'name', name, array_agg(id ORDER BY id), count(*)
		FROM customers
		WHERE tenant_id=$1 AND deleted_at IS NULL AND name IS NOT NULL AND BTRIM(name)<>''
		  AND name !~ '^\['
		GROUP BY name HAVING count(*) > 1`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list duplicate customers: %w", err)
	}
	for dupRows.Next() {
		var kind, key string
		var ids []int64
		var cnt int
		if err := dupRows.Scan(&kind, &key, &ids, &cnt); err != nil {
			dupRows.Close()
			return nil, err
		}
		groupKey := kind + ":" + strings.ToLower(strings.TrimSpace(key))
		existing := groups[groupKey]
		if existing == nil {
			existing = &dup{key: key, label: kind, ids: ids}
			groups[groupKey] = existing
		} else {
			seen := map[int64]bool{}
			for _, id := range existing.ids {
				seen[id] = true
			}
			for _, id := range ids {
				if !seen[id] {
					existing.ids = append(existing.ids, id)
				}
			}
		}
	}
	dupRows.Close()
	idsAll := make([]int64, 0, 64)
	for _, group := range groups {
		idsAll = append(idsAll, group.ids...)
	}
	members := map[int64]IdentityReviewMember{}
	if len(idsAll) > 0 {
		mRows, err := s.pool.Query(ctx, `
			SELECT c.id, COALESCE(c.name,''), COALESCE(c.phone,''),
			       COALESCE(RIGHT(NULLIF(TRIM(c.extra_data->>'id_card'),''),4),''),
			       COALESCE(c.source,''), COALESCE(c.status,''),
			       COALESCE(c.assigned_to_name,''),
			       COALESCE(to_char(c.created_at,'YYYY-MM-DD"T"HH24:MI:SS'),'')
			FROM customers c
			WHERE c.tenant_id=$1 AND c.id = ANY($2)`, tenantID, idsAll)
		if err != nil {
			return nil, fmt.Errorf("load duplicate members: %w", err)
		}
		for mRows.Next() {
			var m IdentityReviewMember
			if err := mRows.Scan(&m.ID, &m.Name, &m.Phone, &m.IDCardTail, &m.Source, &m.Status, &m.AssignedTo, &m.CreatedAt); err != nil {
				mRows.Close()
				return nil, err
			}
			members[m.ID] = m
		}
		mRows.Close()
	}
	for _, group := range groups {
		if len(group.ids) < 2 {
			continue
		}
		reason := "同姓名"
		if group.label == "phone" {
			reason = "同手机号"
		}
		item := IdentityReviewItem{
			ID:           fmt.Sprintf("dup-%s-%s", group.label, strings.ToLower(strings.TrimSpace(group.key))),
			Kind:         "duplicate",
			CustomerIDs:  group.ids,
			CustomerName: group.key,
			Reason:       reason + "，共 " + strconv.Itoa(len(group.ids)) + " 个客户",
			Count:        len(group.ids),
			DupField:     group.label,
			Members:      make([]IdentityReviewMember, 0, len(group.ids)),
		}
		for _, id := range group.ids {
			if m, ok := members[id]; ok {
				item.Members = append(item.Members, m)
			}
		}
		items = append(items, item)
	}
	return items, nil
}
