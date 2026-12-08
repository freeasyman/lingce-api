package patientops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// mergeTables 合并时迁移的业务表：表名 -> 客户外键列。
var mergeLabels = map[string]string{
	"patient_conversation_sources":     "沟通截图",
	"patient_operation_tasks":          "客户待办",
	"patient_operation_task_drafts":    "待办草稿",
	"patient_operation_records":        "操作记录",
	"patient_operation_recording_runs": "录音分析记录",
	"customer_follow_ups":              "随访记录",
	"customer_memberships":             "会员权益",
	"customer_interactions":            "互动记录",
	"recordings":                       "录音",
	"emr_records":                      "电子病历",
	"encounters":                       "就诊记录",
	"his_registrations":                "HIS 挂号",
	"his_orders":                       "HIS 订单",
	"his_treatment_orders":             "治疗订单",
	"his_service_requests":             "服务申请",
	"customer_identities":              "平台账号",
	"patient_ops_plan_members":         "经营计划",
}

var mergeTables = map[string]string{
	"patient_conversation_sources":     "customer_id",
	"patient_operation_tasks":          "customer_id",
	"patient_operation_task_drafts":    "customer_id",
	"patient_operation_records":        "customer_id",
	"patient_operation_recording_runs": "customer_id",
	"customer_follow_ups":              "customer_id",
	"customer_memberships":             "customer_id",
	"customer_interactions":            "customer_id",
	"recordings":                       "customer_id",
	"emr_records":                      "customer_id",
	"encounters":                       "patient_id",
	"his_registrations":                "customer_id",
	"his_orders":                       "customer_id",
	"his_treatment_orders":             "customer_id",
	"his_service_requests":             "customer_id",
	"customer_identities":              "customer_id",
	"patient_ops_plan_members":         "customer_id",
}

type mergeMoveItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type mergeMemberProfile struct {
	ID         int64          `json:"id"`
	Name       string         `json:"name"`
	Phone      string         `json:"phone,omitempty"`
	IDCardTail string         `json:"id_card_tail,omitempty"`
	Gender     string         `json:"gender,omitempty"`
	Age        int            `json:"age,omitempty"`
	Source     string         `json:"source,omitempty"`
	Status     string         `json:"status,omitempty"`
	CreatedAt  string         `json:"created_at,omitempty"`
	AssignedTo string         `json:"assigned_to_name,omitempty"`
	Counts     map[string]int `json:"counts"`
}

type mergePreviewResponse struct {
	TargetID  int64                `json:"target_id"`
	SourceIDs []int64              `json:"source_ids"`
	Members   []mergeMemberProfile `json:"members"`
	Moves     []mergeMoveItem      `json:"moves"`
	Counts    map[string]int       `json:"counts"`
	Conflicts map[string]string    `json:"conflicts"`
}

func (h *Handler) previewCustomerMerge(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	var req struct {
		TargetID  int64   `json:"target_id"`
		SourceIDs []int64 `json:"source_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TargetID <= 0 || len(req.SourceIDs) == 0 {
		httputil.WriteBadRequest(w, "target_id 与 source_ids 必填")
		return
	}
	resp, err := h.service.previewCustomerMerge(r.Context(), *claims.TenantID, req.TargetID, req.SourceIDs)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, resp)
}

func (s *Service) previewCustomerMerge(ctx context.Context, tenantID, targetID int64, sourceIDs []int64) (*mergePreviewResponse, error) {
	if err := s.ensureMergeTable(ctx); err != nil {
		return nil, err
	}
	for _, id := range sourceIDs {
		if id == targetID {
			return nil, fmt.Errorf("目标客户不能同时是被合并客户")
		}
	}
	ids := append([]int64{targetID}, sourceIDs...)
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) = $2 FROM customers WHERE tenant_id=$1 AND id = ANY($3) AND deleted_at IS NULL`, tenantID, len(ids), ids).Scan(&ok); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("存在无效或已删除的客户")
	}
	counts := map[string]int{}
	moves := []mergeMoveItem{}
	for table, col := range mergeTables {
		exists, err := s.tableExists(ctx, table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		var count int
		if err := s.pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s = ANY($1)`, table, col), sourceIDs).Scan(&count); err != nil {
			return nil, err
		}
		counts[table] = count
		if count > 0 {
			label := mergeLabels[table]
			if label == "" {
				label = table
			}
			moves = append(moves, mergeMoveItem{Key: table, Label: label, Count: count})
		}
	}
	members := []mergeMemberProfile{}
	for _, id := range ids {
		var countRecordings, countScreenshots, countTasks, countEmr, countEncounters int
		var m mergeMemberProfile
		if err := s.pool.QueryRow(ctx, `
			SELECT c.id, COALESCE(c.name,''), COALESCE(c.phone,''),
			       COALESCE(RIGHT(NULLIF(TRIM(c.extra_data->>'id_card'),''),4),''),
			       COALESCE(c.gender,''), COALESCE(c.age,0),
			       COALESCE(c.source,''), COALESCE(c.status,''),
			       COALESCE(c.assigned_to_name,''),
			       COALESCE(to_char(c.created_at,'YYYY-MM-DD"T"HH24:MI:SS'),''),
			       (SELECT COUNT(*) FROM recordings r WHERE r.customer_id=c.id),
			       (SELECT COUNT(*) FROM patient_conversation_sources s2 WHERE s2.customer_id=c.id),
			       (SELECT COUNT(*) FROM patient_operation_tasks t2 WHERE t2.customer_id=c.id),
			       (SELECT COUNT(*) FROM emr_records e2 WHERE e2.customer_id=c.id),
			       (SELECT COUNT(*) FROM encounters en2 WHERE en2.patient_id=c.id)
			FROM customers c WHERE c.tenant_id=$1 AND c.id=$2`, tenantID, id).Scan(&m.ID, &m.Name, &m.Phone, &m.IDCardTail, &m.Gender, &m.Age, &m.Source, &m.Status, &m.AssignedTo, &m.CreatedAt, &countRecordings, &countScreenshots, &countTasks, &countEmr, &countEncounters); err == nil {
			m.Counts = map[string]int{
				"recordings":  countRecordings,
				"screenshots": countScreenshots,
				"tasks":       countTasks,
				"emr":         countEmr,
				"encounters":  countEncounters,
			}
			members = append(members, m)
		}
	}
	conflicts := map[string]string{}
	var tName, tPhone, tGender string
	var sName, sPhone, sGender string
	_ = s.pool.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(phone,''), COALESCE(gender,'') FROM customers WHERE tenant_id=$1 AND id=$2`, tenantID, targetID).Scan(&tName, &tPhone, &tGender)
	if len(sourceIDs) > 0 {
		_ = s.pool.QueryRow(ctx, `SELECT COALESCE(name,''), COALESCE(phone,''), COALESCE(gender,'') FROM customers WHERE tenant_id=$1 AND id=$2`, tenantID, sourceIDs[0]).Scan(&sName, &sPhone, &sGender)
	}
	if tName != sName {
		conflicts["name"] = "保留「" + tName + "」/ 舍弃「" + sName + "」"
	}
	if tPhone != sPhone {
		conflicts["phone"] = "保留「" + tPhone + "」/ 舍弃「" + sPhone + "」"
	}
	if tGender != sGender {
		conflicts["gender"] = "保留「" + tGender + "」/ 舍弃「" + sGender + "」"
	}
	return &mergePreviewResponse{TargetID: targetID, SourceIDs: sourceIDs, Members: members, Moves: moves, Counts: counts, Conflicts: conflicts}, nil
}

func (h *Handler) executeCustomerMerge(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	var req struct {
		TargetID  int64   `json:"target_id"`
		SourceIDs []int64 `json:"source_ids"`
		Reason    string  `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TargetID <= 0 || len(req.SourceIDs) == 0 {
		httputil.WriteBadRequest(w, "target_id 与 source_ids 必填")
		return
	}
	result, err := h.service.executeCustomerMerge(r.Context(), *claims.TenantID, req.TargetID, req.SourceIDs, strings.TrimSpace(req.Reason), claims.UserID)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, result)
}

func (s *Service) executeCustomerMerge(ctx context.Context, tenantID, targetID int64, sourceIDs []int64, reason string, operatorID int64) (map[string]any, error) {
	if _, err := s.previewCustomerMerge(ctx, tenantID, targetID, sourceIDs); err != nil {
		return nil, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	applied := map[string]map[string][]int64{} // table -> sourceID -> row ids
	totalMoved := 0
	for table, col := range mergeTables {
		exists, err := s.tableExistsTx(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		for _, sourceID := range sourceIDs {
			var rowIDs []int64
			rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE %s = $1`, table, col), sourceID)
			if err != nil {
				return nil, fmt.Errorf("collect %s: %w", table, err)
			}
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, err
				}
				rowIDs = append(rowIDs, id)
			}
			rows.Close()
			if len(rowIDs) == 0 {
				continue
			}
			// 计划成员与身份记录存在唯一约束，冲突行直接删除（目标已有等价记录）。
			if table == "patient_ops_plan_members" {
				if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE id = ANY($1) AND EXISTS (SELECT 1 FROM %s t2 WHERE t2.plan_id = %s.plan_id AND t2.tenant_id = %s.tenant_id AND t2.customer_id = $2)`, table, table, table, table), rowIDs, targetID); err != nil {
					return nil, fmt.Errorf("dedupe %s: %w", table, err)
				}
				_ = tx.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE id = ANY($1)`, table), rowIDs).Scan(&totalMoved)
				var remain []int64
				r2, err := tx.Query(ctx, fmt.Sprintf(`SELECT id FROM %s WHERE id = ANY($1)`, table), rowIDs)
				if err == nil {
					for r2.Next() {
						var id int64
						_ = r2.Scan(&id)
						remain = append(remain, id)
					}
					r2.Close()
				}
				rowIDs = remain
			}
			if len(rowIDs) > 0 {
				if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $1 WHERE id = ANY($2)`, table, col), targetID, rowIDs); err != nil {
					return nil, fmt.Errorf("move %s: %w", table, err)
				}
				totalMoved += len(rowIDs)
			}
			if applied[table] == nil {
				applied[table] = map[string][]int64{}
			}
			applied[table][strconv.FormatInt(sourceID, 10)] = rowIDs
		}
	}

	for _, sourceID := range sourceIDs {
		if _, err := tx.Exec(ctx, `UPDATE customers SET deleted_at=NOW(), updated_at=NOW() WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL`, tenantID, sourceID); err != nil {
			return nil, err
		}
	}

	appliedJSON, _ := json.Marshal(applied)
	var requestID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO customer_merge_requests(tenant_id, target_id, source_ids, operator_id, reason, status, applied, created_at)
		VALUES($1,$2,$3,$4,$5,'merged',$6::jsonb,NOW()) RETURNING id`,
		tenantID, targetID, sourceIDs, operatorID, reason, string(appliedJSON)).Scan(&requestID); err != nil {
		return nil, fmt.Errorf("record merge audit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"request_id": requestID, "moved_rows": totalMoved}, nil
}

type mergeRequestRow struct {
	ID           int64           `json:"id"`
	TargetID     int64           `json:"target_id"`
	SourceIDs    []int64         `json:"source_ids"`
	OperatorID   int64           `json:"operator_id"`
	OperatorName string          `json:"operator_name"`
	TargetName   string          `json:"target_name"`
	SourceNames  []string        `json:"source_names"`
	Moves        []mergeMoveItem `json:"moves"`
	Reason       string          `json:"reason"`
	Status       string          `json:"status"`
	CreatedAt    string          `json:"created_at"`
}

func (h *Handler) listCustomerMergeRequests(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	rows, err := h.service.pool.Query(r.Context(), `
		SELECT r.id, r.target_id, r.source_ids, r.operator_id,
		       COALESCE(NULLIF(op.full_name,''), NULLIF(op.name,''), ''), COALESCE(r.reason,''), COALESCE(r.status,''), r.created_at, r.applied,
		       COALESCE(tc.name,''),
		       ARRAY(SELECT c.name FROM unnest(r.source_ids) sid JOIN customers c ON c.id = sid)
		FROM customer_merge_requests r
		LEFT JOIN employees op ON op.id = r.operator_id
		LEFT JOIN customers tc ON tc.id = r.target_id
		WHERE r.tenant_id=$1 ORDER BY r.id DESC LIMIT 100`, *claims.TenantID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := []mergeRequestRow{}
	for rows.Next() {
		var item mergeRequestRow
		var createdAt time.Time
		var appliedRaw []byte
		if err := rows.Scan(&item.ID, &item.TargetID, &item.SourceIDs, &item.OperatorID, &item.OperatorName, &item.Reason, &item.Status, &createdAt, &appliedRaw, &item.TargetName, &item.SourceNames); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		item.CreatedAt = createdAt.Format(time.RFC3339)
		applied := map[string]map[string][]int64{}
		if err := json.Unmarshal(appliedRaw, &applied); err == nil {
			for table, bySource := range applied {
				count := 0
				for _, rowIDs := range bySource {
					count += len(rowIDs)
				}
				if count > 0 {
					label := mergeLabels[table]
					if label == "" {
						label = table
					}
					item.Moves = append(item.Moves, mergeMoveItem{Key: table, Label: label, Count: count})
				}
			}
		}
		items = append(items, item)
	}
	httputil.WriteSuccess(w, map[string]any{"items": items})
}

func (h *Handler) rollbackCustomerMerge(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "invalid merge request id")
		return
	}
	if err := h.service.rollbackCustomerMerge(r.Context(), *claims.TenantID, id); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"status": "rolled_back"})
}

func (s *Service) rollbackCustomerMerge(ctx context.Context, tenantID, requestID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var targetID int64
	var sourceIDs []int64
	var appliedRaw []byte
	var status string
	if err := tx.QueryRow(ctx, `SELECT target_id, source_ids, applied, COALESCE(status,'') FROM customer_merge_requests WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, tenantID, requestID).Scan(&targetID, &sourceIDs, &appliedRaw, &status); err != nil {
		return fmt.Errorf("合并记录不存在: %w", err)
	}
	if status == "rolled_back" {
		return fmt.Errorf("该合并已经回滚")
	}
	applied := map[string]map[string][]int64{}
	_ = json.Unmarshal(appliedRaw, &applied)
	for table, bySource := range applied {
		col, ok := mergeTables[table]
		if !ok {
			continue
		}
		for srcRaw, rowIDs := range bySource {
			sourceID, _ := strconv.ParseInt(srcRaw, 10, 64)
			if _, err := tx.Exec(ctx, fmt.Sprintf(`UPDATE %s SET %s = $1 WHERE id = ANY($2) AND %s = $3`, table, col, col), sourceID, rowIDs, targetID); err != nil {
				return fmt.Errorf("回滚 %s 失败: %w", table, err)
			}
		}
	}
	for _, sourceID := range sourceIDs {
		if _, err := tx.Exec(ctx, `UPDATE customers SET deleted_at=NULL, updated_at=NOW() WHERE tenant_id=$1 AND id=$2`, tenantID, sourceID); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_merge_requests SET status='rolled_back', rolled_back_at=NOW() WHERE id=$1`, requestID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) ensureMergeTable(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS customer_merge_requests (
			id BIGSERIAL PRIMARY KEY,
			tenant_id BIGINT NOT NULL,
			target_id BIGINT NOT NULL,
			source_ids BIGINT[] NOT NULL,
			operator_id BIGINT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'merged',
			applied JSONB NOT NULL DEFAULT '{}'::jsonb,
			created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			rolled_back_at TIMESTAMPTZ
		);
		CREATE INDEX IF NOT EXISTS idx_customer_merge_requests_tenant ON customer_merge_requests(tenant_id, id DESC);`)
	if err != nil {
		return fmt.Errorf("ensure customer_merge_requests: %w", err)
	}
	return nil
}

func (s *Service) tableExists(ctx context.Context, table string) (bool, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func (s *Service) tableExistsTx(ctx context.Context, tx pgx.Tx, table string) (bool, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}
