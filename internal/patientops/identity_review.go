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

// IdentityReviewItem 待确认身份事项：截图线索、重复客户组、匿名录音客户。
type IdentityReviewItem struct {
	ID           string                 `json:"id"`
	Kind         string                 `json:"kind"` // screenshot | duplicate | anonymous
	CustomerID   *int64                 `json:"customer_id,omitempty"`
	CustomerIDs  []int64                `json:"customer_ids,omitempty"`
	CustomerName string                 `json:"customer_name"`
	Reason       string                 `json:"reason"`
	Count        int                    `json:"count"`
	CreatedAt    string                 `json:"created_at,omitempty"`
	CanMerge     bool                   `json:"can_merge"`
	Members      []IdentityReviewMember `json:"members,omitempty"`
}

// IdentityReviewMember 疑似重复组里的候选客户。
type IdentityReviewMember struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Phone string `json:"phone,omitempty"`
}

func (h *Handler) listIdentityReviews(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil || *claims.TenantID <= 0 {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if kind != "pending" && kind != "duplicate" {
		kind = "pending"
	}
	items, err := h.service.identityReviews(r.Context(), *claims.TenantID, kind)
	if err != nil {
		slog.Error("patientops: identity reviews", "error", err)
		httputil.WriteInternalError(w, "failed to list identity reviews")
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": len(items)})
}

func (s *Service) identityReviews(ctx context.Context, tenantID int64, kind string) ([]IdentityReviewItem, error) {
	items := make([]IdentityReviewItem, 0, 64)

	if kind == "duplicate" {
		return s.duplicateIdentityReviews(ctx, tenantID)
	}

	// 1. 截图待确认线索。
	rows, err := s.pool.Query(ctx, `
		SELECT s.id, s.customer_id, COALESCE(c.name, s.original_name, ''), s.captured_at,
		       COALESCE(c.extra_data->>'identity_status'='pending_confirm', false)
		FROM patient_conversation_sources s
		LEFT JOIN customers c ON c.id = s.customer_id AND c.tenant_id = s.tenant_id
		WHERE s.tenant_id=$1 AND s.source_type='screenshot' AND s.match_status='pending_confirm'
		ORDER BY s.captured_at DESC, s.id DESC
		LIMIT 200`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list screenshot reviews: %w", err)
	}
	for rows.Next() {
		var item IdentityReviewItem
		item.Kind = "screenshot"
		item.ID = fmt.Sprintf("screenshot-%d", 0)
		var id int64
		var captured time.Time
		if err := rows.Scan(&id, &item.CustomerID, &item.CustomerName, &captured, &item.CanMerge); err != nil {
			rows.Close()
			return nil, err
		}
		item.ID = fmt.Sprintf("screenshot-%d", id)
		item.CreatedAt = captured.Format(time.RFC3339)
		item.Reason = "截图线索待确认身份"
		item.Count = 1
		items = append(items, item)
	}
	rows.Close()

	// 3. 匿名录音建档客户（占位名，身份未确认）。
	anonRows, err := s.pool.Query(ctx, `
		SELECT id, name, created_at
		FROM customers
		WHERE tenant_id=$1 AND deleted_at IS NULL AND name ~ '^\['
		ORDER BY created_at DESC, id DESC
		LIMIT 200`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list anonymous customers: %w", err)
	}
	for anonRows.Next() {
		var id int64
		var name string
		var createdAt time.Time
		if err := anonRows.Scan(&id, &name, &createdAt); err != nil {
			anonRows.Close()
			return nil, err
		}
		items = append(items, IdentityReviewItem{
			ID:           fmt.Sprintf("anonymous-%d", id),
			Kind:         "anonymous",
			CustomerID:   &id,
			CustomerName: name,
			Reason:       "录音自动建档，未确认身份",
			Count:        1,
			CreatedAt:    createdAt.Format(time.RFC3339),
		})
	}
	anonRows.Close()

	return items, nil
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
		mRows, err := s.pool.Query(ctx, `SELECT id, COALESCE(name,''), COALESCE(phone,'') FROM customers WHERE tenant_id=$1 AND id = ANY($2)`, tenantID, idsAll)
		if err != nil {
			return nil, fmt.Errorf("load duplicate members: %w", err)
		}
		for mRows.Next() {
			var m IdentityReviewMember
			if err := mRows.Scan(&m.ID, &m.Name, &m.Phone); err != nil {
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
