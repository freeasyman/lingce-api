package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/followuppermission"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// TaskContact 是一次联系记录（followup_task_contacts 一行）。
type TaskContact struct {
	ID               int64    `json:"id"`
	Round            int      `json:"round"`
	Label            string   `json:"label"`
	ExecutionResult  string   `json:"execution_result"`
	Signals          []string `json:"signals"`
	CandidateSignals []string `json:"candidate_signals,omitempty"`
	IssueTags        []string `json:"issue_tags"`
	KeyFacts         string   `json:"key_facts"`
	Reason           string   `json:"reason"`
	Note             string   `json:"note"`
	ResultCode       string   `json:"result_code"`
	ReasonCode       string   `json:"reason_code"`
	Outcome          string   `json:"outcome"`
	Channel          string   `json:"channel"`
	ContactedAt      string   `json:"contacted_at"`
	CreatedBy        int64    `json:"created_by"`
	CreatedByName    string   `json:"created_by_name,omitempty"`
}

// TaskEscalation 是一轮升级医生（followup_task_escalations 一行）。
type TaskEscalation struct {
	ID             int64   `json:"id"`
	Round          int     `json:"round"`
	Severity       string  `json:"severity"`
	ReportText     string  `json:"report_text"`
	IssueSummary   string  `json:"issue_summary"`
	ReportedBy     int64   `json:"reported_by"`
	ReportedByName string  `json:"reported_by_name,omitempty"`
	ReportedAt     string  `json:"reported_at"`
	ViewedAt       *string `json:"viewed_at,omitempty"`
	ViewedBy       *int64  `json:"viewed_by,omitempty"`
	Reply          *string `json:"reply,omitempty"`
	ReplyKind      *string `json:"reply_kind,omitempty"`
	RepliedAt      *string `json:"replied_at,omitempty"`
	ClosedAt       *string `json:"closed_at,omitempty"`
}

var followupContactLabels = map[string]string{
	"smooth":      "顺利",
	"issue":       "有情况",
	"unreachable": "没联系上",
	"recontacted": "已再联系",
	"rescheduled": "已改期",
	"closed":      "已办结",
}

func followupTime(t time.Time) string {
	return t.Format(time.RFC3339)
}

func followupTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	value := t.Format(time.RFC3339)
	return &value
}

// followupDueTimePtr：due_at 是医院本地墙钟时间（列无时区），按北京时间输出，避免前端按 UTC 偏移 8 小时。
func followupDueTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	value := hospitalLocalDueTime(*t).Format("2006-01-02T15:04:05+08:00")
	return &value
}

// enrichFollowupTask 给任务详情补上每次联系与每轮升级（列表不加载，避免拖慢列表）。
func (s *Service) enrichFollowupTask(ctx context.Context, task *TaskResponse) error {
	if task == nil {
		return nil
	}
	contacts, err := s.loadTaskContacts(ctx, task.TenantID, task.ID)
	if err != nil {
		return err
	}
	escalations, err := s.loadTaskEscalations(ctx, task.TenantID, task.ID)
	if err != nil {
		return err
	}
	candidates, err := s.loadTaskCandidates(ctx, task.TenantID, task.ID)
	if err != nil {
		return err
	}
	task.Contacts = contacts
	task.Escalations = escalations
	task.Candidates = candidates
	return nil
}

// loadTaskCandidates 本任务「+ 新信号 / + 新情况」提出的候选（含医生确认状态）。
func (s *Service) loadTaskCandidates(ctx context.Context, tenantID, taskID int64) ([]SignalCandidateItem, error) {
	rows, err := s.store.pool.Query(ctx, `
		SELECT id, COALESCE(NULLIF(kind, ''), 'risk_signal'), label, status, level, COALESCE(source_task_id, 0), created_at, reviewed_at
		FROM followup_signal_candidates
		WHERE tenant_id = $1 AND source_task_id = $2
		ORDER BY id
	`, tenantID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []SignalCandidateItem{}
	for rows.Next() {
		var item SignalCandidateItem
		var createdAt time.Time
		var reviewedAt *time.Time
		if err := rows.Scan(&item.ID, &item.Kind, &item.Label, &item.Status, &item.Level, &item.SourceTaskID, &createdAt, &reviewedAt); err != nil {
			return nil, err
		}
		item.CreatedAt = followupTime(createdAt)
		item.ReviewedAt = followupTimePtr(reviewedAt)
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) loadTaskContacts(ctx context.Context, tenantID, taskID int64) ([]TaskContact, error) {
	rows, err := s.store.pool.Query(ctx, `
		SELECT c.id, c.round, c.label, c.execution_result, c.signals, c.candidate_signals, c.issue_tags, c.key_facts, c.reason, c.note,
		       c.result_code, c.reason_code, c.outcome, c.channel, c.contacted_at, c.created_by,
		       COALESCE(NULLIF(e.full_name, ''), COALESCE(e.name, ''), '')
		FROM followup_task_contacts c
		LEFT JOIN employees e ON e.id = c.created_by AND e.tenant_id = c.tenant_id
		WHERE c.tenant_id = $1 AND c.task_id = $2
		ORDER BY c.round ASC
	`, tenantID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaskContact{}
	for rows.Next() {
		var item TaskContact
		var signalsJSON, candidatesJSON, tagsJSON []byte
		var contactedAt time.Time
		if err := rows.Scan(&item.ID, &item.Round, &item.Label, &item.ExecutionResult, &signalsJSON, &candidatesJSON, &tagsJSON,
			&item.KeyFacts, &item.Reason, &item.Note, &item.ResultCode, &item.ReasonCode, &item.Outcome,
			&item.Channel, &contactedAt, &item.CreatedBy, &item.CreatedByName); err != nil {
			return nil, err
		}
		item.Signals = []string{}
		item.IssueTags = []string{}
		_ = json.Unmarshal(signalsJSON, &item.Signals)
		_ = json.Unmarshal(candidatesJSON, &item.CandidateSignals)
		_ = json.Unmarshal(tagsJSON, &item.IssueTags)
		if item.Signals == nil {
			item.Signals = []string{}
		}
		if item.IssueTags == nil {
			item.IssueTags = []string{}
		}
		if !strings.EqualFold(item.Label, "") {
			if text, ok := followupContactLabels[item.Label]; ok {
				item.Label = text
			}
		}
		item.ContactedAt = followupTime(contactedAt)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Service) loadTaskEscalations(ctx context.Context, tenantID, taskID int64) ([]TaskEscalation, error) {
	rows, err := s.store.pool.Query(ctx, `
		SELECT e.id, e.round, e.severity, e.report_text, e.issue_summary, e.reported_by,
		       COALESCE(NULLIF(be.full_name, ''), COALESCE(be.name, ''), ''),
		       e.reported_at, e.viewed_at, e.viewed_by, e.reply, e.reply_kind, e.replied_at, e.closed_at
		FROM followup_task_escalations e
		LEFT JOIN employees be ON be.id = e.reported_by AND be.tenant_id = e.tenant_id
		WHERE e.tenant_id = $1 AND e.task_id = $2
		ORDER BY e.round ASC
	`, tenantID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaskEscalation{}
	for rows.Next() {
		var item TaskEscalation
		var reportedAt time.Time
		var viewedAt, repliedAt, closedAt *time.Time
		if err := rows.Scan(&item.ID, &item.Round, &item.Severity, &item.ReportText, &item.IssueSummary, &item.ReportedBy,
			&item.ReportedByName, &reportedAt, &viewedAt, &item.ViewedBy, &item.Reply, &item.ReplyKind, &repliedAt, &closedAt); err != nil {
			return nil, err
		}
		item.ReportedAt = followupTime(reportedAt)
		item.ViewedAt = followupTimePtr(viewedAt)
		item.RepliedAt = followupTimePtr(repliedAt)
		item.ClosedAt = followupTimePtr(closedAt)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// doctorFollowupScope 描述当前登录者能看哪些医生名下的患者。
type doctorFollowupScope struct {
	// All 为真表示不限医生（机构管理员 / 随访管理者 / 非医生身份的随访人员）。
	All              bool
	DoctorEmployeeID int64
	DoctorName       string
	ViewerID         int64
	Admin            bool
}

func (h *Handler) resolveDoctorFollowupScope(ctx context.Context, claims *auth.Claims, tenantID int64, ability string) (*doctorFollowupScope, error) {
	if claims.UserType == auth.UserTypeAdmin {
		return &doctorFollowupScope{All: true, ViewerID: claims.UserID, Admin: true}, nil
	}
	if err := h.requireFollowupAbility(ctx, claims, tenantID, ability); err != nil {
		return nil, err
	}
	access, err := h.resolveFollowupAccess(ctx, claims, tenantID, ability)
	if err != nil {
		return nil, err
	}
	if isFollowupManager(access) {
		return &doctorFollowupScope{All: true, ViewerID: claims.UserID}, nil
	}
	var name string
	_ = h.service.store.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(full_name, ''), COALESCE(name, ''), '')
		FROM employees WHERE tenant_id = $1 AND id = $2
	`, tenantID, claims.UserID).Scan(&name)
	var matched bool
	_ = h.service.store.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM recording_tasks
			WHERE tenant_id = $1 AND source_type IN ('follow_up', 'followup')
			  AND (doctor_employee_id = $2 OR ($3 <> '' AND doctor_name = $3))
		)
	`, tenantID, claims.UserID, name).Scan(&matched)
	if matched {
		return &doctorFollowupScope{DoctorEmployeeID: claims.UserID, DoctorName: name, ViewerID: claims.UserID}, nil
	}
	// 非医生身份但已获该功能能力（如随访运营、院长）：按全院看。
	return &doctorFollowupScope{All: true, ViewerID: claims.UserID}, nil
}

func (h *Handler) tenantFromRequest(w http.ResponseWriter, r *http.Request) (int64, bool) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return 0, false
	}
	tenantID, err := getTaskTenantIDFromClaimsOrQuery(claims, r)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return 0, false
	}
	return tenantID, true
}

func parsePositiveID(value string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	return id, err == nil && id > 0
}

func followupParseDate(value string) (string, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", false
	}
	if _, err := time.Parse("2006-01-02", value); err != nil {
		return "", false
	}
	return value, true
}

// ---------- 医生：需要我处理 ----------

// SignalCandidateItem 医助「+ 新信号」提出的候选信号（默认红级，待医生/管理确认）。
type SignalCandidateItem struct {
	ID           int64   `json:"id"`
	Kind         string  `json:"kind,omitempty"`
	Label        string  `json:"label"`
	Status       string  `json:"status"`
	Level        string  `json:"level"`
	SourceTaskID int64   `json:"source_task_id,omitempty"`
	CreatedAt    string  `json:"created_at,omitempty"`
	ReviewedAt   *string `json:"reviewed_at,omitempty"`
}

// EscalationContact 本次随访的结构化内容（医生抽屉用，不再只丢一段文字）。
type EscalationContact struct {
	Round           int      `json:"round"`
	SignalLabels    []string `json:"signal_labels"`
	SituationLabels []string `json:"situation_labels"`
	// 触发本次升级的红 / 黄级信号（医生看“为什么标红”用）。
	RedSignals    []string `json:"red_signals,omitempty"`
	YellowSignals []string `json:"yellow_signals,omitempty"`
	// 医助自己填的词（「+ 新信号」输入，不在字典里），用来区分“点出来的”和“打字的”。
	SelfAddedSignals []string `json:"self_added_signals,omitempty"`
	// 这次联系的结果（顺利/有情况/没联系上等）与渠道、联系结果、原因。
	Label           string `json:"label,omitempty"`
	ExecutionResult string `json:"execution_result,omitempty"`
	Channel         string `json:"channel,omitempty"`
	Reason          string `json:"reason,omitempty"`
	KeyFacts        string `json:"key_facts"`
	Note            string `json:"note"`
	ContactedAt     string `json:"contacted_at,omitempty"`
	CreatedByName   string `json:"created_by_name,omitempty"`
}

type DoctorEscalationItem struct {
	ID             int64   `json:"id"`
	TaskID         int64   `json:"task_id"`
	Round          int     `json:"round"`
	Severity       string  `json:"severity"`
	IssueSummary   string  `json:"issue_summary"`
	ReportText     string  `json:"report_text"`
	ReportedBy     int64   `json:"reported_by"`
	ReportedByName string  `json:"reported_by_name"`
	ReportedAt     string  `json:"reported_at"`
	ViewedAt       *string `json:"viewed_at,omitempty"`
	Reply          *string `json:"reply,omitempty"`
	ReplyKind      *string `json:"reply_kind,omitempty"`
	RepliedAt      *string `json:"replied_at,omitempty"`
	ClosedAt       *string `json:"closed_at,omitempty"`
	PatientName    string  `json:"patient_name"`
	PatientAge     *int    `json:"patient_age,omitempty"`
	PatientGender  *string `json:"patient_gender,omitempty"`
	CustomerPhone  *string `json:"customer_phone,omitempty"`
	DoctorName     string  `json:"doctor_name"`
	DepartmentName string  `json:"department_name"`
	VisitAt        *string `json:"visit_at,omitempty"`
	Diagnosis      *string `json:"diagnosis,omitempty"`
	Treatment      *string `json:"treatment_summary,omitempty"`
	DoctorOrders   *string `json:"doctor_orders,omitempty"`
	Medications    *string `json:"medications,omitempty"`
	DueAt          *string `json:"due_at,omitempty"`
	TargetDate     *string `json:"target_date,omitempty"`
	// 本轮联系里医助新加的信号（老字段，保留兼容）。
	Candidates []SignalCandidateItem `json:"candidates,omitempty"`
	// 医生交代（任务背景，原文）。
	Background string `json:"background,omitempty"`
	// 本次随访的结构化内容（自述 / 沟通中发现 / 关键情况 / 备注 / 联系时间）。
	Contact *EscalationContact `json:"contact,omitempty"`
}

// ListDoctorEscalations 医生「需要我处理」列表；status=pending(默认)/handled/all。
func (h *Handler) ListDoctorEscalations(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorNeedHandle)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status == "" {
		status = "pending"
	}
	query := `
		SELECT e.id, e.task_id, e.round, e.severity, e.issue_summary, e.report_text, e.reported_by,
		       COALESCE(NULLIF(be.full_name, ''), COALESCE(be.name, ''), ''),
		       e.reported_at, e.viewed_at, e.reply, e.reply_kind, e.replied_at, e.closed_at,
		       COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), ''),
		       rt.patient_age, rt.patient_gender, rt.customer_phone,
		       COALESCE(rt.doctor_name, ''), COALESCE(dept.name, ''),
		       COALESCE(rt.visit_at, r.recorded_at), rt.diagnosis, rt.treatment_summary, rt.doctor_orders, rt.medications, rt.due_at, COALESCE(rt.target_date, ''), COALESCE(rt.background, '')
		FROM followup_task_escalations e
		JOIN recording_tasks rt ON rt.id = e.task_id AND rt.tenant_id = e.tenant_id
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		LEFT JOIN recordings r ON r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
		LEFT JOIN employees rec_emp ON rec_emp.id = r.employee_id AND rec_emp.tenant_id = rt.tenant_id
		LEFT JOIN departments dept ON dept.id = rec_emp.department_id
		LEFT JOIN employees be ON be.id = e.reported_by AND be.tenant_id = e.tenant_id
		WHERE e.tenant_id = $1 AND rt.source_type IN ('follow_up', 'followup') AND rt.status <> 'cancelled'
	`
	args := []any{tenantID}
	argIndex := 2
	if !scope.All {
		query += fmt.Sprintf(" AND (rt.doctor_employee_id = $%d OR rt.doctor_name = $%d)", argIndex, argIndex+1)
		args = append(args, scope.DoctorEmployeeID, scope.DoctorName)
		argIndex += 2
	}
	switch status {
	case "pending":
		query += " AND e.reply IS NULL"
	case "handled":
		query += " AND e.reply IS NOT NULL"
	}
	query += " ORDER BY e.reported_at DESC LIMIT 200"

	rows, err := h.service.store.pool.Query(r.Context(), query, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := []DoctorEscalationItem{}
	for rows.Next() {
		var item DoctorEscalationItem
		var reportedAt time.Time
		var viewedAt, repliedAt, closedAt, visitAt, dueAt *time.Time
		if err := rows.Scan(&item.ID, &item.TaskID, &item.Round, &item.Severity, &item.IssueSummary, &item.ReportText, &item.ReportedBy,
			&item.ReportedByName, &reportedAt, &viewedAt, &item.Reply, &item.ReplyKind, &repliedAt, &closedAt,
			&item.PatientName, &item.PatientAge, &item.PatientGender, &item.CustomerPhone,
			&item.DoctorName, &item.DepartmentName, &visitAt, &item.Diagnosis, &item.Treatment, &item.DoctorOrders, &item.Medications, &dueAt, &item.TargetDate, &item.Background); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		item.ReportedAt = followupTime(reportedAt)
		item.ViewedAt = followupTimePtr(viewedAt)
		item.RepliedAt = followupTimePtr(repliedAt)
		item.ClosedAt = followupTimePtr(closedAt)
		item.VisitAt = followupTimePtr(visitAt)
		item.DueAt = followupDueTimePtr(dueAt)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if len(items) > 0 {
		taskIDs := make([]int64, 0, len(items))
		for _, item := range items {
			taskIDs = append(taskIDs, item.TaskID)
		}
		candidateRows, err := h.service.store.pool.Query(r.Context(), `
			SELECT id, COALESCE(NULLIF(kind, ''), 'risk_signal'), label, status, level, COALESCE(source_task_id, 0), created_at, reviewed_at
			FROM followup_signal_candidates
			WHERE tenant_id = $1 AND source_task_id = ANY($2)
			ORDER BY id
		`, tenantID, taskIDs)
		if err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		byTask := map[int64][]SignalCandidateItem{}
		for candidateRows.Next() {
			var candidate SignalCandidateItem
			var createdAt time.Time
			var reviewedAt *time.Time
			if err := candidateRows.Scan(&candidate.ID, &candidate.Kind, &candidate.Label, &candidate.Status, &candidate.Level, &candidate.SourceTaskID, &createdAt, &reviewedAt); err != nil {
				candidateRows.Close()
				httputil.WriteInternalError(w, err.Error())
				return
			}
			candidate.CreatedAt = followupTime(createdAt)
			candidate.ReviewedAt = followupTimePtr(reviewedAt)
			byTask[candidate.SourceTaskID] = append(byTask[candidate.SourceTaskID], candidate)
		}
		candidateRows.Close()
		if err := candidateRows.Err(); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		for index := range items {
			items[index].Candidates = byTask[items[index].TaskID]
		}
		// 本次随访的结构化内容：按 (任务, 轮次) 取对应联系记录，并翻译信号/情况标签。
		riskLabels := map[string]string{}
		riskLevels := map[string]string{}
		situationLabels := map[string]string{}
		dictRows, dictErr := h.service.store.pool.Query(r.Context(), `
			SELECT kind, code, label, level FROM followup_dictionaries
			WHERE kind IN ('risk_signal', 'situation') AND active AND tenant_id IN (0, $1)
			ORDER BY tenant_id ASC
		`, tenantID)
		if dictErr == nil {
			for dictRows.Next() {
				var kind, code, label, level string
				if scanErr := dictRows.Scan(&kind, &code, &label, &level); scanErr != nil {
					break
				}
				if kind == "situation" {
					situationLabels[code] = label
				} else {
					riskLabels[code] = label
					riskLevels[code] = level
				}
			}
			dictRows.Close()
		}
		type contactRow struct {
			taskID, round                           int64
			signals, candidates, issueTags          []byte
			keyFacts, note                          string
			contactedAt                             time.Time
			createdByName                           string
			label, executionResult, channel, reason string
		}
		contactMap := map[string]contactRow{}
		contactRows, contactErr := h.service.store.pool.Query(r.Context(), `
			SELECT c.task_id, c.round, c.signals, c.candidate_signals, c.issue_tags, c.key_facts, c.note, c.contacted_at,
			       COALESCE(NULLIF(emp.full_name, ''), COALESCE(emp.name, ''), ''),
			       COALESCE(c.label, ''), COALESCE(c.execution_result, ''), COALESCE(c.channel, ''), COALESCE(c.reason, '')
			FROM followup_task_contacts c
			LEFT JOIN employees emp ON emp.id = c.created_by AND emp.tenant_id = c.tenant_id
			WHERE c.tenant_id = $1 AND c.task_id = ANY($2)
		`, tenantID, taskIDs)
		if contactErr == nil {
			for contactRows.Next() {
				var row contactRow
				if scanErr := contactRows.Scan(&row.taskID, &row.round, &row.signals, &row.candidates, &row.issueTags, &row.keyFacts, &row.note, &row.contactedAt, &row.createdByName, &row.label, &row.executionResult, &row.channel, &row.reason); scanErr != nil {
					break
				}
				contactMap[fmt.Sprintf("%d|%d", row.taskID, row.round)] = row
			}
			contactRows.Close()
		}
		for index := range items {
			row, ok := contactMap[fmt.Sprintf("%d|%d", items[index].TaskID, items[index].Round)]
			if !ok {
				continue
			}
			contact := &EscalationContact{Round: int(row.round), KeyFacts: row.keyFacts, Note: row.note, ContactedAt: followupTime(row.contactedAt), CreatedByName: row.createdByName, ExecutionResult: row.executionResult, Channel: row.channel, Reason: row.reason}
			if label, ok := followupContactLabels[row.label]; ok {
				contact.Label = label
			} else {
				contact.Label = row.label
			}
			var signalCodes, candidateLabels, issueCodes []string
			_ = json.Unmarshal(row.signals, &signalCodes)
			_ = json.Unmarshal(row.candidates, &candidateLabels)
			_ = json.Unmarshal(row.issueTags, &issueCodes)
			seen := map[string]bool{}
			appendUnique := func(list *[]string, value string) {
				value = strings.TrimSpace(value)
				if value == "" || seen[value] {
					return
				}
				seen[value] = true
				*list = append(*list, value)
			}
			redSeen := map[string]bool{}
			yellowSeen := map[string]bool{}
			for _, code := range signalCodes {
				if code == "none" {
					continue
				}
				label := code
				if found, ok := riskLabels[code]; ok {
					label = found
				}
				appendUnique(&contact.SignalLabels, label)
				switch riskLevels[code] {
				case "red":
					if !redSeen[label] {
						redSeen[label] = true
						contact.RedSignals = append(contact.RedSignals, label)
					}
				case "yellow":
					if !yellowSeen[label] {
						yellowSeen[label] = true
						contact.YellowSignals = append(contact.YellowSignals, label)
					}
				}
			}
			for _, label := range candidateLabels {
				appendUnique(&contact.SignalLabels, label)
				contact.SelfAddedSignals = append(contact.SelfAddedSignals, label)
				if !redSeen[label] {
					redSeen[label] = true
					contact.RedSignals = append(contact.RedSignals, label)
				}
			}
			for _, tag := range issueCodes {
				if label, found := situationLabels[tag]; found {
					appendUnique(&contact.SituationLabels, label)
				} else {
					appendUnique(&contact.SituationLabels, tag)
				}
			}
			items[index].Contact = contact
		}
	}
	httputil.WriteSuccess(w, map[string]any{"items": items})
}

// ViewEscalation 打开即"已查看"（幂等）。
func (h *Handler) ViewEscalation(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	taskID, okTask := parsePositiveID(r.PathValue("id"))
	round, err := strconv.Atoi(strings.TrimSpace(r.PathValue("round")))
	if !okTask || err != nil || round <= 0 {
		httputil.WriteBadRequest(w, "invalid task or round")
		return
	}
	scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorNeedHandle)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return
	}
	if !h.canActOnDoctorTask(r.Context(), scope, tenantID, taskID, w) {
		return
	}
	if _, err := h.service.store.pool.Exec(r.Context(), `
		UPDATE followup_task_escalations
		SET viewed_at = COALESCE(viewed_at, NOW()), viewed_by = COALESCE(viewed_by, $4), updated_at = NOW()
		WHERE tenant_id = $1 AND task_id = $2 AND round = $3
	`, tenantID, taskID, round, claims.UserID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	_, _ = h.service.store.pool.Exec(r.Context(), `
		INSERT INTO followup_task_audits(tenant_id, task_id, action, detail)
		VALUES ($1, $2, 'escalation_viewed', jsonb_build_object('round', $3::int, 'viewer_id', $4::bigint))
	`, tenantID, taskID, round, claims.UserID)
	httputil.WriteSuccess(w, map[string]string{"status": "viewed"})
}

func (h *Handler) canActOnDoctorTask(ctx context.Context, scope *doctorFollowupScope, tenantID, taskID int64, w http.ResponseWriter) bool {
	var doctorEmployeeID *int64
	var doctorName string
	if err := h.service.store.pool.QueryRow(ctx, `
		SELECT doctor_employee_id, COALESCE(doctor_name, '')
		FROM recording_tasks WHERE tenant_id = $1 AND id = $2
	`, tenantID, taskID).Scan(&doctorEmployeeID, &doctorName); err != nil {
		httputil.WriteNotFound(w, "task not found")
		return false
	}
	if scope.All {
		return true
	}
	if doctorEmployeeID != nil && *doctorEmployeeID == scope.DoctorEmployeeID {
		return true
	}
	if scope.DoctorName != "" && doctorName == scope.DoctorName {
		return true
	}
	httputil.WriteForbidden(w, "task does not belong to current doctor")
	return false
}

// ReplyEscalation 医生回复：assigned=交给医助（任务重开）；concluded=只记录结论（任务保持关闭）。
func (h *Handler) ReplyEscalation(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	taskID, okTask := parsePositiveID(r.PathValue("id"))
	round, roundErr := strconv.Atoi(strings.TrimSpace(r.PathValue("round")))
	if !okTask || roundErr != nil || round <= 0 {
		httputil.WriteBadRequest(w, "invalid task or round")
		return
	}
	scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorNeedHandle)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return
	}
	if !h.canActOnDoctorTask(r.Context(), scope, tenantID, taskID, w) {
		return
	}
	var req struct {
		Reply     string `json:"reply"`
		ReplyKind string `json:"reply_kind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	reply := strings.TrimSpace(req.Reply)
	kind := strings.TrimSpace(req.ReplyKind)
	if kind != "assigned" && kind != "concluded" {
		httputil.WriteBadRequest(w, "无效的回复方式")
		return
	}
	// concluded = 「我知道了」：医生只需确认已知晓，可以不写任何内容。
	if kind == "assigned" && reply == "" {
		httputil.WriteBadRequest(w, "回复内容不能为空")
		return
	}
	if err := h.replyEscalation(r.Context(), tenantID, taskID, round, claims.UserID, reply, kind); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]string{"status": "replied", "reply_kind": kind})
}

func (h *Handler) replyEscalation(ctx context.Context, tenantID, taskID int64, round int, doctorID int64, reply, kind string) error {
	tx, err := h.service.store.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var alreadyReplied *time.Time
	if err := tx.QueryRow(ctx, `
		SELECT replied_at FROM followup_task_escalations
		WHERE tenant_id = $1 AND task_id = $2 AND round = $3
		FOR UPDATE
	`, tenantID, taskID, round).Scan(&alreadyReplied); err != nil {
		return fmt.Errorf("升级记录不存在")
	}
	if alreadyReplied != nil {
		return fmt.Errorf("这个问题已经回复过了")
	}

	if _, err := tx.Exec(ctx, `
		UPDATE followup_task_escalations
		SET reply = $4::text, reply_kind = $5::text, replied_at = NOW(),
		    viewed_at = COALESCE(viewed_at, NOW()), viewed_by = COALESCE(viewed_by, $6),
		    closed_at = CASE WHEN $5::text = 'concluded' THEN NOW() ELSE closed_at END,
		    updated_at = NOW()
		WHERE tenant_id = $1 AND task_id = $2 AND round = $3
	`, tenantID, taskID, round, reply, kind, doctorID); err != nil {
		return err
	}

	if kind == "assigned" {
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks
			SET status = 'to_execute', due_at = (NOW() AT TIME ZONE 'Asia/Shanghai'),
			    completed_at = NULL, reopened_from_round = $3,
			    escalation_status = 'pending', escalation_resolution = NULL,
			    updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, taskID, round); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks
			SET escalation_status = 'resolved', escalation_resolution = $3,
			    escalation_resolved_by = $4, escalation_resolved_at = NOW(), updated_at = NOW()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, taskID, reply, doctorID); err != nil {
			return err
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO followup_task_audits(tenant_id, task_id, action, detail)
		VALUES ($1, $2, 'doctor_replied', jsonb_build_object('round', $3::int, 'reply_kind', $4::text, 'reply', $5::text, 'doctor_id', $6::bigint))
	`, tenantID, taskID, round, kind, reply, doctorID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---------- 医生：我的患者随访 ----------

type DoctorPatientItem struct {
	ID               int64   `json:"id"`
	Title            string  `json:"title"`
	PatientName      string  `json:"patient_name"`
	PatientAge       *int    `json:"patient_age,omitempty"`
	PatientGender    *string `json:"patient_gender,omitempty"`
	CustomerPhone    *string `json:"customer_phone,omitempty"`
	AnonymousPatient bool    `json:"anonymous_patient"`
	DoctorName       string  `json:"doctor_name"`
	DepartmentName   string  `json:"department_name"`
	VisitAt          *string `json:"visit_at,omitempty"`
	Diagnosis        *string `json:"diagnosis,omitempty"`
	Treatment        *string `json:"treatment_summary,omitempty"`
	DoctorOrders     *string `json:"doctor_orders,omitempty"`
	Medications      *string `json:"medications,omitempty"`
	DueAt            *string `json:"due_at,omitempty"`
	TargetDate       *string `json:"target_date,omitempty"`
	CompletedAt      *string `json:"completed_at,omitempty"`
	ReturnedAt       *string `json:"returned_at,omitempty"`
	ReturnReason     *string `json:"return_reason,omitempty"`
	Status           string  `json:"status"`
	FollowLabel      string  `json:"follow_label"`
	ExecutionResult  string  `json:"execution_result"`
	ContactedAt      *string `json:"contacted_at,omitempty"`
	ExecutorName     string  `json:"executor_name"`
	EscalationCount  int     `json:"escalation_count"`
	OpenEscalation   bool    `json:"open_escalation"`
}

func followupStatusSQL(alias string) string {
	return fmt.Sprintf(`(CASE
		WHEN %s.status = 'completed' THEN 'done'
		WHEN %s.status = 'returned' THEN 'returned'
		WHEN %s.status = 'to_execute' AND %s.due_at IS NOT NULL AND %s.due_at < (NOW() AT TIME ZONE 'Asia/Shanghai') THEN 'overdue'
		ELSE 'pending' END)`, alias, alias, alias, alias, alias)
}

func (h *Handler) ListDoctorPatients(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorPatientView)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	dueFrom, hasFrom := followupParseDate(r.URL.Query().Get("due_from"))
	dueTo, hasTo := followupParseDate(r.URL.Query().Get("due_to"))

	query := `
		SELECT rt.id, rt.title, COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), ''),
		       rt.patient_age, rt.patient_gender, rt.customer_phone, rt.anonymous_patient,
		       COALESCE(rt.doctor_name, ''), COALESCE(dept.name, ''),
		       COALESCE(rt.visit_at, r.recorded_at), rt.diagnosis, rt.treatment_summary, rt.doctor_orders, rt.medications,
		       rt.due_at, rt.target_date, rt.completed_at, rt.returned_at, rt.return_reason,
		       ` + followupStatusSQL("rt") + `,
		       COALESCE(lc.label, ''), COALESCE(lc.execution_result, ''), lc.contacted_at,
		       COALESCE(NULLIF(le.full_name, ''), COALESCE(le.name, ''), COALESCE(NULLIF(ae.full_name, ''), COALESCE(ae.name, ''), '')),
		       COALESCE(esc.cnt, 0), COALESCE(esc.open_cnt, 0) > 0,
		       COUNT(*) OVER()
		FROM recording_tasks rt
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		LEFT JOIN recordings r ON r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
		LEFT JOIN employees rec_emp ON rec_emp.id = r.employee_id AND rec_emp.tenant_id = rt.tenant_id
		LEFT JOIN departments dept ON dept.id = rec_emp.department_id
		LEFT JOIN LATERAL (
			SELECT label, execution_result, contacted_at, created_by
			FROM followup_task_contacts WHERE tenant_id = rt.tenant_id AND task_id = rt.id
			ORDER BY round DESC LIMIT 1
		) lc ON true
		LEFT JOIN employees le ON le.id = lc.created_by AND le.tenant_id = rt.tenant_id
		LEFT JOIN employees ae ON ae.id = rt.assigned_to AND ae.tenant_id = rt.tenant_id
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS cnt, COUNT(*) FILTER (WHERE closed_at IS NULL) AS open_cnt
			FROM followup_task_escalations WHERE tenant_id = rt.tenant_id AND task_id = rt.id
		) esc ON true
		WHERE rt.tenant_id = $1 AND rt.source_type IN ('follow_up', 'followup') AND rt.status <> 'cancelled'
	`
	args := []any{tenantID}
	argIndex := 2
	if !scope.All {
		query += fmt.Sprintf(" AND (rt.doctor_employee_id = $%d OR rt.doctor_name = $%d)", argIndex, argIndex+1)
		args = append(args, scope.DoctorEmployeeID, scope.DoctorName)
		argIndex += 2
	}
	if hasFrom {
		query += fmt.Sprintf(" AND rt.due_at >= $%d::date", argIndex)
		args = append(args, dueFrom)
		argIndex++
	}
	if hasTo {
		query += fmt.Sprintf(" AND rt.due_at < $%d::date + INTERVAL '1 day'", argIndex)
		args = append(args, dueTo)
		argIndex++
	}
	if keyword != "" {
		query += fmt.Sprintf(` AND (COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), '') ILIKE $%d OR rt.title ILIKE $%d OR COALESCE(rt.customer_phone, '') ILIKE $%d)`, argIndex, argIndex, argIndex)
		args = append(args, "%"+keyword+"%")
		argIndex++
	}
	if status != "" && status != "all" {
		query += fmt.Sprintf(" AND %s = $%d", followupStatusSQL("rt"), argIndex)
		args = append(args, status)
		argIndex++
	}
	// 排序：复诊目标日（默认升序，最近复诊在前）/ 提醒日 / 就诊日期，支持升降序。
	orderBy := "NULLIF(TRIM(COALESCE(rt.target_date, '')), '') ASC NULLS LAST, rt.due_at ASC NULLS LAST, rt.id DESC"
	switch strings.TrimSpace(r.URL.Query().Get("sort")) {
	case "target_desc":
		orderBy = "NULLIF(TRIM(COALESCE(rt.target_date, '')), '') DESC NULLS LAST, rt.due_at ASC NULLS LAST, rt.id DESC"
	case "due_asc":
		orderBy = "rt.due_at ASC NULLS LAST, rt.id DESC"
	case "due_desc":
		orderBy = "rt.due_at DESC NULLS LAST, rt.id DESC"
	case "visit_asc":
		orderBy = "COALESCE(rt.visit_at, r.recorded_at) ASC NULLS LAST, rt.id DESC"
	case "visit_desc":
		orderBy = "COALESCE(rt.visit_at, r.recorded_at) DESC NULLS LAST, rt.id DESC"
	}
	query += fmt.Sprintf(" ORDER BY %s LIMIT $%d OFFSET $%d", orderBy, argIndex, argIndex+1)
	args = append(args, pageSize, (page-1)*pageSize)

	rows, err := h.service.store.pool.Query(r.Context(), query, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := []DoctorPatientItem{}
	var total int64
	for rows.Next() {
		var item DoctorPatientItem
		var visitAt, dueAt, completedAt, returnedAt, contactedAt *time.Time
		var rowTotal int64
		if err := rows.Scan(&item.ID, &item.Title, &item.PatientName, &item.PatientAge, &item.PatientGender, &item.CustomerPhone, &item.AnonymousPatient,
			&item.DoctorName, &item.DepartmentName, &visitAt, &item.Diagnosis, &item.Treatment, &item.DoctorOrders, &item.Medications,
			&dueAt, &item.TargetDate, &completedAt, &returnedAt, &item.ReturnReason, &item.Status,
			&item.FollowLabel, &item.ExecutionResult, &contactedAt, &item.ExecutorName,
			&item.EscalationCount, &item.OpenEscalation, &rowTotal); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		total = rowTotal
		item.VisitAt = followupTimePtr(visitAt)
		item.DueAt = followupDueTimePtr(dueAt)
		item.CompletedAt = followupTimePtr(completedAt)
		item.ReturnedAt = followupTimePtr(returnedAt)
		item.ContactedAt = followupTimePtr(contactedAt)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	// 状态计数（同一套筛选，不含 status）：给 Tabs 显示“全部 / 待随访 / 已随访 / 逾期 / 已退回”。
	counts := map[string]int64{"all": 0, "pending": 0, "done": 0, "overdue": 0, "returned": 0}
	countQuery := `
		SELECT ` + followupStatusSQL("rt") + ` AS st, COUNT(*)
		FROM recording_tasks rt
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		WHERE rt.tenant_id = $1 AND rt.source_type IN ('follow_up', 'followup') AND rt.status <> 'cancelled'
	`
	countArgs := []any{tenantID}
	countIndex := 2
	if !scope.All {
		countQuery += fmt.Sprintf(" AND (rt.doctor_employee_id = $%d OR rt.doctor_name = $%d)", countIndex, countIndex+1)
		countArgs = append(countArgs, scope.DoctorEmployeeID, scope.DoctorName)
		countIndex += 2
	}
	if hasFrom {
		countQuery += fmt.Sprintf(" AND rt.due_at >= $%d::date", countIndex)
		countArgs = append(countArgs, dueFrom)
		countIndex++
	}
	if hasTo {
		countQuery += fmt.Sprintf(" AND rt.due_at < $%d::date + INTERVAL '1 day'", countIndex)
		countArgs = append(countArgs, dueTo)
		countIndex++
	}
	if keyword != "" {
		countQuery += fmt.Sprintf(` AND (COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), '') ILIKE $%d OR rt.title ILIKE $%d OR COALESCE(rt.customer_phone, '') ILIKE $%d)`, countIndex, countIndex, countIndex)
		countArgs = append(countArgs, "%"+keyword+"%")
		countIndex++
	}
	countQuery += " GROUP BY 1"
	countRows, err := h.service.store.pool.Query(r.Context(), countQuery, countArgs...)
	if err == nil {
		for countRows.Next() {
			var st string
			var cnt int64
			if scanErr := countRows.Scan(&st, &cnt); scanErr != nil {
				break
			}
			counts[st] = cnt
			counts["all"] += cnt
		}
		countRows.Close()
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": total, "page": page, "page_size": pageSize, "counts": counts})
}

// GetDoctorPatient 医生侧患者随访详情（复用任务详情，补齐每次联系与升级）。
func (h *Handler) GetDoctorPatient(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tenantID, ok := h.tenantFromRequest(w, r)
	if !ok {
		return
	}
	scope, err := h.resolveDoctorFollowupScope(r.Context(), claims, tenantID, followuppermission.AbilityDoctorPatientView)
	if err != nil {
		httputil.WriteForbidden(w, err.Error())
		return
	}
	taskID, okTask := parsePositiveID(r.PathValue("id"))
	if !okTask {
		httputil.WriteBadRequest(w, "invalid task id")
		return
	}
	if !h.canActOnDoctorTask(r.Context(), scope, tenantID, taskID, w) {
		return
	}
	task, err := h.service.GetFollowupTask(r.Context(), taskID)
	if err != nil {
		httputil.WriteNotFound(w, err.Error())
		return
	}
	if task.TenantID != tenantID {
		httputil.WriteForbidden(w, "tenant access denied")
		return
	}
	httputil.WriteSuccess(w, task)
}

// ---------- 管理：执行情况 ----------

type ExecutionSummary struct {
	Due       int `json:"due"`
	Done      int `json:"done"`
	Pending   int `json:"pending"`
	Overdue   int `json:"overdue"`
	Returned  int `json:"returned"`
	Cancelled int `json:"cancelled"`
	Reported  int `json:"reported"`
	Viewed    int `json:"viewed"`
	Replied   int `json:"replied"`
	Closed    int `json:"closed"`
	// Achieved：意图达成（最近一次联系的结果枚举判定为 reached）；达成率 = Achieved ÷ Done。
	Achieved int `json:"achieved"`
	// Incomplete：待补全（匿名 / 缺姓名）任务数；不计入应随访与完成率，补全后进入队列。
	Incomplete int `json:"incomplete"`
	// ExpectedRevisit / FollowedRevisit / OverdueRevisit：复诊跟进口径——
	// 应复诊 = 带复诊目标日且未取消/未退回的任务；已随访 = 其中已执行完成；
	// 逾期未随访 = 其中待执行且提醒日已过。不连通 HIS，不统计“到诊”。
	// 跟进率 = FollowedRevisit ÷ ExpectedRevisit。
	ExpectedRevisit int `json:"expected_revisit"`
	FollowedRevisit int `json:"followed_revisit"`
	OverdueRevisit  int `json:"overdue_revisit"`
}

type ExecutionDepartment struct {
	Name string `json:"name"`
	ExecutionSummary
}

type ExecutionExceptionItem struct {
	TaskID            int64   `json:"task_id"`
	EscalationID      int64   `json:"escalation_id,omitempty"`
	Round             int     `json:"round,omitempty"`
	PatientName       string  `json:"patient_name"`
	PatientAge        *int    `json:"patient_age,omitempty"`
	PatientGender     *string `json:"patient_gender,omitempty"`
	DepartmentName    string  `json:"department_name"`
	DoctorName        string  `json:"doctor_name"`
	ExecutorName      string  `json:"executor_name,omitempty"`
	Severity          string  `json:"severity,omitempty"`
	ReportedAt        *string `json:"reported_at,omitempty"`
	Viewed            bool    `json:"viewed,omitempty"`
	DueAt             *string `json:"due_at,omitempty"`
	OverdueReasonCode string  `json:"overdue_reason_code,omitempty"`
	OverdueReason     string  `json:"overdue_reason,omitempty"`
	ReturnReason      *string `json:"return_reason,omitempty"`
	ReturnedAt        *string `json:"returned_at,omitempty"`
}

func (h *Handler) GetExecutionStats(w http.ResponseWriter, r *http.Request) {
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
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityExecutionStatsView); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	dueFrom, hasFrom := followupParseDate(r.URL.Query().Get("due_from"))
	dueTo, hasTo := followupParseDate(r.URL.Query().Get("due_to"))
	department := strings.TrimSpace(r.URL.Query().Get("department"))

	type statsTask struct {
		id               int64
		patientName      string
		age              *int
		gender           *string
		doctorName       string
		departmentName   string
		status           string
		dueAt            *time.Time
		returnedAt       *time.Time
		returnReason     *string
		nextContactAt    *time.Time
		executorName     string
		lastContactRound int
		lastLabel        string
		lastResult       string
		lastOutcome      string
		lastReplyKind    string
		lastEscRound     int
		targetDate       *string
		revisitAttended  bool
	}

	baseJoin := `
		FROM recording_tasks rt
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		LEFT JOIN recordings r ON r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
		LEFT JOIN employees rec_emp ON rec_emp.id = r.employee_id AND rec_emp.tenant_id = rt.tenant_id
		LEFT JOIN departments dept ON dept.id = rec_emp.department_id
		LEFT JOIN employees ae ON ae.id = rt.assigned_to AND ae.tenant_id = rt.tenant_id
		LEFT JOIN LATERAL (
			SELECT label, execution_result, contacted_at, outcome
			FROM followup_task_contacts WHERE tenant_id = rt.tenant_id AND task_id = rt.id
			ORDER BY round DESC LIMIT 1
		) lc ON true
		LEFT JOIN LATERAL (
			SELECT reply_kind, round FROM followup_task_escalations WHERE tenant_id = rt.tenant_id AND task_id = rt.id
			ORDER BY round DESC LIMIT 1
		) les ON true
	`
	filter := " WHERE rt.tenant_id = $1 AND rt.source_type IN ('follow_up', 'followup')"
	args := []any{tenantID}
	argIndex := 2
	if hasFrom {
		filter += fmt.Sprintf(" AND rt.due_at >= $%d::date", argIndex)
		args = append(args, dueFrom)
		argIndex++
	}
	if hasTo {
		filter += fmt.Sprintf(" AND rt.due_at < $%d::date + INTERVAL '1 day'", argIndex)
		args = append(args, dueTo)
		argIndex++
	}
	if department != "" && department != "all" {
		filter += fmt.Sprintf(" AND COALESCE(dept.name, '') = $%d", argIndex)
		args = append(args, department)
		argIndex++
	}
	// 执行口径与随访任务列表一致：非匿名、有名有姓。匿名/缺姓名的进「待补全」，单列计数，
	// 不计入应随访与完成率（补全后自动进入）。
	executableFilter := filter + " AND rt.anonymous_patient = false AND NULLIF(trim(rt.customer_name), '') IS NOT NULL"
	incompleteFilter := filter + " AND (rt.anonymous_patient = true OR NULLIF(trim(rt.customer_name), '') IS NULL) AND COALESCE(rt.status, '') NOT IN ('completed', 'cancelled')"

	query := `
		SELECT rt.id, COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), ''), rt.patient_age, rt.patient_gender,
		       COALESCE(rt.doctor_name, ''), COALESCE(dept.name, ''), rt.status, rt.due_at, rt.returned_at, rt.return_reason,
		       rt.next_contact_at, COALESCE(NULLIF(ae.full_name, ''), COALESCE(ae.name, ''), ''),
		       rt.last_contact_round, COALESCE(lc.label, ''), COALESCE(lc.execution_result, ''), COALESCE(lc.outcome, ''),
		       COALESCE(les.reply_kind, ''), COALESCE(les.round, 0),
		       rt.target_date, COALESCE(rt.revisit_attended, false)
	` + baseJoin + executableFilter + " ORDER BY rt.due_at ASC NULLS LAST LIMIT 5000"

	rows, err := h.service.store.pool.Query(r.Context(), query, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	tasks := []statsTask{}
	for rows.Next() {
		var item statsTask
		if err := rows.Scan(&item.id, &item.patientName, &item.age, &item.gender, &item.doctorName, &item.departmentName,
			&item.status, &item.dueAt, &item.returnedAt, &item.returnReason, &item.nextContactAt, &item.executorName,
			&item.lastContactRound, &item.lastLabel, &item.lastResult, &item.lastOutcome, &item.lastReplyKind, &item.lastEscRound,
			&item.targetDate, &item.revisitAttended); err != nil {
			rows.Close()
			httputil.WriteInternalError(w, err.Error())
			return
		}
		tasks = append(tasks, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		httputil.WriteInternalError(w, err.Error())
		return
	}
	rows.Close()

	// 待补全（匿名 / 缺姓名，未完成未取消）：单列，不计入应随访与完成率。
	var incompleteCount int64
	if err := h.service.store.pool.QueryRow(r.Context(), "SELECT COUNT(*) "+baseJoin+incompleteFilter, args...).Scan(&incompleteCount); err != nil {
		// 统计失败不影响主报表（按 0 展示）。
		incompleteCount = 0
	}

	// 每轮升级：一次查出本范围内所有升级，按任务归属聚合。
	type escalationStat struct {
		taskID     int64
		id         int64
		round      int
		severity   string
		viewed     bool
		replied    bool
		closed     bool
		reportedAt time.Time
	}
	escQuery := `
		SELECT e.task_id, e.id, e.round, e.severity, e.viewed_at IS NOT NULL, e.reply IS NOT NULL, e.closed_at IS NOT NULL, e.reported_at
		FROM followup_task_escalations e
		JOIN recording_tasks rt ON rt.id = e.task_id AND rt.tenant_id = e.tenant_id
		LEFT JOIN recordings r ON r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
		LEFT JOIN employees rec_emp ON rec_emp.id = r.employee_id AND rec_emp.tenant_id = rt.tenant_id
		LEFT JOIN departments dept ON dept.id = rec_emp.department_id
	` + executableFilter
	escRows, err := h.service.store.pool.Query(r.Context(), escQuery, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	escalations := []escalationStat{}
	for escRows.Next() {
		var item escalationStat
		if err := escRows.Scan(&item.taskID, &item.id, &item.round, &item.severity, &item.viewed, &item.replied, &item.closed, &item.reportedAt); err != nil {
			escRows.Close()
			httputil.WriteInternalError(w, err.Error())
			return
		}
		escalations = append(escalations, item)
	}
	if err := escRows.Err(); err != nil {
		escRows.Close()
		httputil.WriteInternalError(w, err.Error())
		return
	}
	escRows.Close()

	now := time.Now()
	summary := ExecutionSummary{}
	deptMap := map[string]*ExecutionDepartment{}
	overdueList := []ExecutionExceptionItem{}
	unrepliedList := []ExecutionExceptionItem{}
	returnedList := []ExecutionExceptionItem{}
	taskByID := map[int64]*statsTask{}
	escalationsByTask := map[int64][]escalationStat{}

	for i := range tasks {
		task := &tasks[i]
		taskByID[task.id] = task
		deptName := task.departmentName
		if deptName == "" {
			deptName = "未分配科室"
		}
		bucket := deptMap[deptName]
		if bucket == nil {
			bucket = &ExecutionDepartment{Name: deptName}
			deptMap[deptName] = bucket
		}
		if task.targetDate != nil && strings.TrimSpace(*task.targetDate) != "" {
			switch task.status {
			case "completed":
				summary.ExpectedRevisit++
				summary.FollowedRevisit++
				bucket.ExpectedRevisit++
				bucket.FollowedRevisit++
			case "returned", "cancelled":
			default:
				summary.ExpectedRevisit++
				bucket.ExpectedRevisit++
				if task.dueAt != nil && hospitalLocalDueTime(*task.dueAt).Before(now) {
					summary.OverdueRevisit++
					bucket.OverdueRevisit++
				}
			}
		}
		switch task.status {
		case "completed":
			summary.Done++
			bucket.Done++
			if task.lastOutcome == "reached" {
				summary.Achieved++
				bucket.Achieved++
			}
		case "returned":
			summary.Returned++
			bucket.Returned++
			item := ExecutionExceptionItem{
				TaskID: task.id, PatientName: task.patientName, PatientAge: task.age, PatientGender: task.gender,
				DepartmentName: deptName, DoctorName: task.doctorName, ExecutorName: task.executorName,
				DueAt: followupDueTimePtr(task.dueAt), ReturnReason: task.returnReason, ReturnedAt: followupTimePtr(task.returnedAt),
			}
			returnedList = append(returnedList, item)
		case "cancelled":
			summary.Cancelled++
			bucket.Cancelled++
		default:
			if task.dueAt != nil && hospitalLocalDueTime(*task.dueAt).Before(now) {
				summary.Overdue++
				bucket.Overdue++
				reasonCode, reasonText := followupOverdueReason(task.lastResult, task.lastContactRound, task.nextContactAt != nil, task.lastReplyKind, task.lastEscRound)
				item := ExecutionExceptionItem{
					TaskID: task.id, PatientName: task.patientName, PatientAge: task.age, PatientGender: task.gender,
					DepartmentName: deptName, DoctorName: task.doctorName, ExecutorName: task.executorName,
					DueAt: followupDueTimePtr(task.dueAt), OverdueReasonCode: reasonCode, OverdueReason: reasonText,
				}
				overdueList = append(overdueList, item)
			} else {
				summary.Pending++
				bucket.Pending++
			}
		}
	}

	for _, esc := range escalations {
		escalationsByTask[esc.taskID] = append(escalationsByTask[esc.taskID], esc)
	}
	for taskID, list := range escalationsByTask {
		task := taskByID[taskID]
		deptName := "未分配科室"
		patientName := ""
		doctorName := ""
		if task != nil {
			patientName = task.patientName
			doctorName = task.doctorName
			if task.departmentName != "" {
				deptName = task.departmentName
			}
		}
		bucket := deptMap[deptName]
		if bucket == nil {
			bucket = &ExecutionDepartment{Name: deptName}
			deptMap[deptName] = bucket
		}
		for _, esc := range list {
			summary.Reported++
			bucket.Reported++
			if esc.viewed {
				summary.Viewed++
				bucket.Viewed++
			}
			if esc.replied {
				summary.Replied++
				bucket.Replied++
			}
			if esc.closed {
				summary.Closed++
				bucket.Closed++
			}
			if !esc.replied {
				reportedAt := followupTime(esc.reportedAt)
				item := ExecutionExceptionItem{
					EscalationID: esc.id, TaskID: taskID, Round: esc.round, PatientName: patientName,
					DepartmentName: deptName, DoctorName: doctorName, Severity: esc.severity,
					ReportedAt: &reportedAt, Viewed: esc.viewed,
				}
				if task != nil {
					item.PatientAge = task.age
					item.PatientGender = task.gender
					item.ExecutorName = task.executorName
					item.DueAt = followupDueTimePtr(task.dueAt)
				}
				unrepliedList = append(unrepliedList, item)
			}
		}
	}

	summary.Due = summary.Done + summary.Pending + summary.Overdue
	summary.Incomplete = int(incompleteCount)
	departments := make([]ExecutionDepartment, 0, len(deptMap))
	for _, item := range deptMap {
		item.Due = item.Done + item.Pending + item.Overdue
		departments = append(departments, *item)
	}
	sort.Slice(departments, func(i, j int) bool { return departments[i].Due > departments[j].Due })

	// 逾期从长到短（due_at 升序）。
	sort.Slice(overdueList, func(i, j int) bool {
		if overdueList[i].DueAt == nil {
			return false
		}
		if overdueList[j].DueAt == nil {
			return true
		}
		return *overdueList[i].DueAt < *overdueList[j].DueAt
	})
	sort.Slice(unrepliedList, func(i, j int) bool {
		if unrepliedList[i].ReportedAt == nil {
			return false
		}
		if unrepliedList[j].ReportedAt == nil {
			return true
		}
		return *unrepliedList[i].ReportedAt < *unrepliedList[j].ReportedAt
	})

	httputil.WriteSuccess(w, map[string]any{
		"summary":     summary,
		"departments": departments,
		"exceptions": map[string]any{
			"overdue":   overdueList,
			"unreplied": unrepliedList,
			"returned":  returnedList,
		},
	})
}

// followupOverdueReason 按口径派生逾期原因：未开始 / 联系不上待再联系 / 医生已回复尚未再联系。
func followupOverdueReason(lastResult string, lastContactRound int, hasNextContact bool, lastReplyKind string, lastEscalationRound int) (string, string) {
	if lastContactRound == 0 {
		return "not_started", "未开始"
	}
	if lastResult == "no_answer" && hasNextContact {
		return "unreachable_waiting", "联系不上，待再联系"
	}
	if lastReplyKind == "assigned" && lastEscalationRound >= lastContactRound {
		return "doctor_replied_pending", "医生已回复，尚未再联系"
	}
	return "not_started", "未开始"
}
