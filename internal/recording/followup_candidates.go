package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/followuppermission"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 候选信号：医助在执行页点「+ 新信号」提出（默认红级），进本机构候选池；
// 医生在「需要我处理」里可确认转正 / 降为黄 / 不通过；转正后写入机构层字典（tenant_id = 机构），
// 不影响其它机构，也不改平台内置字典。

type signalCandidateRow struct {
	ID           int64
	TenantID     int64
	Kind         string
	Label        string
	Status       string
	Level        string
	SourceTaskID int64
}

// ReviewSignalCandidate：医生或管理确认候选信号。status = confirmed（红）/ yellow（黄）/ rejected（不通过）。
func (h *Handler) ReviewSignalCandidate(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	candidateID, okID := parsePositiveID(r.PathValue("id"))
	if !okID {
		httputil.WriteBadRequest(w, "invalid candidate id")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	status := strings.TrimSpace(req.Status)
	if status != "confirmed" && status != "yellow" && status != "rejected" {
		httputil.WriteBadRequest(w, "状态只能是 confirmed / yellow / rejected")
		return
	}
	// 权限：机构管理员；或随访权限（作为医生处理 / 管理确认均可）。
	allowed := claims.UserType == auth.UserTypeAdmin
	var doctorScope *doctorFollowupScope
	if !allowed {
		if scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorNeedHandle); err == nil {
			allowed = true
			doctorScope = scope
		}
	}
	if !allowed {
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityPermission); err == nil {
			allowed = true
		}
	}
	if !allowed {
		httputil.WriteForbidden(w, "followup permission denied")
		return
	}

	var candidate signalCandidateRow
	err := h.service.store.pool.QueryRow(r.Context(), `
		SELECT id, tenant_id, COALESCE(NULLIF(kind, ''), 'risk_signal'), label, status, level, COALESCE(source_task_id, 0)
		FROM followup_signal_candidates
		WHERE id = $1 AND tenant_id = $2
	`, candidateID, tenantID).Scan(&candidate.ID, &candidate.TenantID, &candidate.Kind, &candidate.Label, &candidate.Status, &candidate.Level, &candidate.SourceTaskID)
	if err != nil {
		httputil.WriteNotFound(w, "候选信号不存在")
		return
	}
	// 医生范围：只能确认自己患者的候选。
	if doctorScope != nil && !doctorScope.All && candidate.SourceTaskID > 0 {
		if !h.canActOnDoctorTask(r.Context(), doctorScope, tenantID, candidate.SourceTaskID, w) {
			return
		}
	}
	if candidate.Status != "pending" {
		httputil.WriteSuccess(w, map[string]any{"id": candidate.ID, "status": candidate.Status, "level": candidate.Level})
		return
	}

	tx, err := h.service.store.pool.Begin(r.Context())
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer tx.Rollback(r.Context())

	dictKind := "risk_signal"
	if candidate.Kind == "situation" {
		dictKind = "situation"
		if status == "yellow" {
			status = "confirmed"
		}
	}
	level := "red"
	if dictKind == "situation" {
		level = ""
	} else if status == "yellow" {
		level = "yellow"
	}
	if status == "confirmed" || status == "yellow" {
		// 转正：写入机构层字典（tenant_id = 机构），code 用 cand_<候选id>，专科记为「机构自定义」。
		code := fmt.Sprintf("cand_%d", candidate.ID)
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO followup_dictionaries(tenant_id, kind, intent_code, code, label, outcome, level, specialty, sort, active, created_at, updated_at)
			VALUES ($1, $2, '', $3, $4, '', $5, '机构自定义', 900, true, NOW(), NOW())
			ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
			SET label = EXCLUDED.label, level = EXCLUDED.level, specialty = EXCLUDED.specialty, active = true, updated_at = NOW()
		`, tenantID, dictKind, code, candidate.Label, level); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
	} else {
		level = candidate.Level
	}
	if _, err := tx.Exec(r.Context(), `
		UPDATE followup_signal_candidates
		SET status = $2, level = $3, reviewed_by = $4, reviewed_at = NOW(), updated_at = NOW()
		WHERE id = $1
	`, candidate.ID, status, level, claims.UserID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if candidate.SourceTaskID > 0 {
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO followup_task_audits(tenant_id, task_id, action, detail)
			VALUES ($1, $2, 'signal_candidate_reviewed', jsonb_build_object('label', $3::text, 'status', $4::text, 'reviewer_id', $5::bigint))
		`, tenantID, candidate.SourceTaskID, candidate.Label, status, claims.UserID); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": candidate.ID, "status": status, "level": level})
}

// ListSignalCandidates 管理侧候选池（按机构，可按状态筛选）；只读。
func (h *Handler) ListSignalCandidates(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	if claims.UserType != auth.UserTypeAdmin {
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityPermission); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	query := `
		SELECT c.id, COALESCE(NULLIF(c.kind, ''), 'risk_signal'), c.label, c.status, c.level, COALESCE(c.source_task_id, 0),
		       COALESCE(NULLIF(rt.customer_name, ''), ''), COALESCE(rt.doctor_name, ''), c.created_at, c.reviewed_at
		FROM followup_signal_candidates c
		LEFT JOIN recording_tasks rt ON rt.id = c.source_task_id AND rt.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1
	`
	args := []any{tenantID}
	if status != "" {
		query += " AND c.status = $2"
		args = append(args, status)
	}
	query += " ORDER BY c.id DESC LIMIT 200"
	rows, err := h.service.store.pool.Query(r.Context(), query, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var (
			id, sourceTaskID              int64
			label, candidateStatus, level string
			patientName, doctorName       string
			createdAt                     time.Time
			reviewedAt                    *time.Time
		)
		if err := rows.Scan(&id, &label, &candidateStatus, &level, &sourceTaskID, &patientName, &doctorName, &createdAt, &reviewedAt); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		item := map[string]any{
			"id": id, "label": label, "status": candidateStatus, "level": level,
			"source_task_id": sourceTaskID, "patient_name": patientName, "doctor_name": doctorName,
			"created_at": followupTime(createdAt),
		}
		if reviewedAt != nil {
			item["reviewed_at"] = followupTime(*reviewedAt)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items})
}

var _ = context.Background
