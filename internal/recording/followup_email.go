package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/config"
	"github.com/freeasyman/lingce-api/internal/dealexpush"
	"github.com/freeasyman/lingce-api/internal/followuppermission"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// 随访顾问邮件提醒：复用赢客专家的发信能力。
//   - 开关 / 干跑 / 发件人：followup.email；
//   - SMTP 连接与密钥：沿用 deal.email + external.ticket_notify（同一发信通道，不新增密钥）；
//   - 路由与逐收件人投递记录：followup_alert_routes / followup_email_deliveries（与赢客专家同一套模型）。

// SetFollowupEmailConfig 注入邮件配置。dealEmail/ticket 供 SMTP 连接复用，followup 供开关与发件人。
func (s *Service) SetFollowupEmailConfig(followup, dealEmail config.DealEmailConfig, ticket config.TicketNotifyConfig) {
	s.followupEmailCfg = followup
	s.dealEmailCfg = dealEmail
	s.ticketNotifyCfg = ticket
	s.followupMailer = dealexpush.NewSMTPMailer(dealexpush.ResolveSMTPConfig(dealEmail, ticket))
}

func (s *Service) followupFromAddress() string {
	if value := strings.TrimSpace(s.followupEmailCfg.From); value != "" {
		return value
	}
	return dealexpush.ResolveSMTPConfig(s.dealEmailCfg, s.ticketNotifyCfg).From
}

// FollowupEmailEnabled 返回随访邮件是否开启（前端配置页展示用）。
func (s *Service) FollowupEmailEnabled() bool { return s.followupEmailCfg.Enabled }

// FollowupEmailDryRun 返回是否干跑。
func (s *Service) FollowupEmailDryRun() bool { return s.followupEmailCfg.IsDryRun() }

type followupEmailTarget struct {
	Round            int
	Severity         string
	IssueSummary     string
	ReportText       string
	PatientName      string
	PatientAge       *int
	PatientGender    *string
	DoctorName       string
	DoctorEmployeeID *int64
	Department       string
	DueAt            *time.Time
	VisitAt          *time.Time
}

// sendFollowupEscalationEmail 红色升级后的异步发信入口；失败只记日志与投递记录，不影响主流程。
func (s *Service) sendFollowupEscalationEmail(ctx context.Context, tenantID, taskID, escalationID int64) {
	if s == nil || escalationID <= 0 || !s.followupEmailCfg.Enabled {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("followup email: panic", "escalation_id", escalationID, "panic", r)
		}
	}()
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 40*time.Second)
	defer cancel()
	result := s.deliverEscalationEmail(sendCtx, tenantID, taskID, escalationID)
	slog.Info("followup email: escalation processed", "escalation_id", escalationID, "sent", result.Sent, "failed", result.Failed, "skipped", result.Skipped)
}

// FollowupEmailSendResult 是一次升级的发信结果汇总。
type FollowupEmailSendResult struct {
	Sent    int `json:"sent"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

func (s *Service) loadFollowupEmailTarget(ctx context.Context, tenantID, taskID, escalationID int64) (*followupEmailTarget, error) {
	target := &followupEmailTarget{}
	if err := s.store.pool.QueryRow(ctx, `
		SELECT round, severity, issue_summary, report_text
		FROM followup_task_escalations WHERE tenant_id = $1 AND id = $2 AND task_id = $3
	`, tenantID, escalationID, taskID).Scan(&target.Round, &target.Severity, &target.IssueSummary, &target.ReportText); err != nil {
		return nil, err
	}
	if err := s.store.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), ''), rt.patient_age, rt.patient_gender,
		       COALESCE(rt.doctor_name, ''), rt.doctor_employee_id, rt.due_at,
		       COALESCE(rt.visit_at, r.recorded_at), COALESCE(dept.name, '')
		FROM recording_tasks rt
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		LEFT JOIN recordings r ON r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
		LEFT JOIN employees rec_emp ON rec_emp.id = r.employee_id AND rec_emp.tenant_id = rt.tenant_id
		LEFT JOIN departments dept ON dept.id = rec_emp.department_id
		WHERE rt.tenant_id = $1 AND rt.id = $2
	`, tenantID, taskID).Scan(&target.PatientName, &target.PatientAge, &target.PatientGender,
		&target.DoctorName, &target.DoctorEmployeeID, &target.DueAt, &target.VisitAt, &target.Department); err != nil {
		return nil, err
	}
	return target, nil
}

type followupEmailRecipient struct {
	ID    int64
	Name  string
	Email string
	Kind  string
	Skip  string
}

func (s *Service) resolveFollowupRecipients(ctx context.Context, tenantID int64, ownerID int64) []followupEmailRecipient {
	var toIDs, ccIDs []int64
	if ownerID > 0 {
		var rawTo, rawCC []byte
		_ = s.store.pool.QueryRow(ctx, `
			SELECT to_employee_ids, cc_employee_ids FROM followup_alert_routes
			WHERE tenant_id = $1 AND owner_employee_id = $2 AND event_type = 'escalation'
		`, tenantID, ownerID).Scan(&rawTo, &rawCC)
		_ = json.Unmarshal(rawTo, &toIDs)
		_ = json.Unmarshal(rawCC, &ccIDs)
	}
	if len(toIDs) == 0 && ownerID > 0 {
		toIDs = []int64{ownerID}
	}
	toSet := map[int64]bool{}
	for _, id := range toIDs {
		if id > 0 {
			toSet[id] = true
		}
	}
	seen := map[int64]bool{}
	recipients := []followupEmailRecipient{}
	add := func(id int64, kind string) {
		if id <= 0 || seen[id] {
			return
		}
		seen[id] = true
		item := followupEmailRecipient{ID: id, Kind: kind}
		var name, email string
		if err := s.store.pool.QueryRow(ctx, `
			SELECT COALESCE(NULLIF(full_name, ''), COALESCE(name, ''), ''), COALESCE(email, '')
			FROM employees WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
		`, tenantID, id).Scan(&name, &email); err != nil {
			item.Skip = "employee_not_found"
		} else if strings.TrimSpace(email) == "" {
			item.Name = name
			item.Skip = "no_email"
		} else {
			item.Name = name
			item.Email = strings.TrimSpace(email)
		}
		recipients = append(recipients, item)
	}
	for _, id := range toIDs {
		if id > 0 && toSet[id] {
			add(id, "to")
		}
	}
	for _, id := range ccIDs {
		if id > 0 && !toSet[id] {
			add(id, "cc")
		}
	}
	return recipients
}

func (s *Service) saveFollowupDelivery(ctx context.Context, tenantID, taskID, escalationID, recipientID int64, email, kind, status, messageID, errText string) {
	var sentAt *time.Time
	if status == "sent" {
		now := time.Now()
		sentAt = &now
	}
	if _, execErr := s.store.pool.Exec(ctx, `
		INSERT INTO followup_email_deliveries(tenant_id, task_id, escalation_id, recipient_employee_id, email, kind, status, message_id, error, sent_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (escalation_id, recipient_employee_id) DO UPDATE
		SET email = EXCLUDED.email, kind = EXCLUDED.kind, status = EXCLUDED.status,
		    message_id = EXCLUDED.message_id, error = EXCLUDED.error, sent_at = EXCLUDED.sent_at
	`, tenantID, taskID, escalationID, recipientID, email, kind, status, messageID, errText, sentAt); execErr != nil {
		slog.Warn("followup email: save delivery failed", "error", execErr, "escalation_id", escalationID, "recipient_id", recipientID)
	}
}

func buildFollowupEscalationEmail(target *followupEmailTarget) (string, string, string) {
	patient := target.PatientName
	if target.PatientAge != nil || target.PatientGender != nil {
		parts := []string{}
		if target.PatientGender != nil && strings.TrimSpace(*target.PatientGender) != "" {
			parts = append(parts, strings.TrimSpace(*target.PatientGender))
		}
		if target.PatientAge != nil {
			parts = append(parts, fmt.Sprintf("%d 岁", *target.PatientAge))
		}
		if len(parts) > 0 {
			patient = patient + "（" + strings.Join(parts, "，") + "）"
		}
	}
	subject := fmt.Sprintf("【随访提醒】%s · %s", target.PatientName, target.IssueSummary)
	textLines := []string{
		fmt.Sprintf("%s医生，您好：", target.DoctorName),
		"",
		fmt.Sprintf("您的患者 %s 在随访中发现需要您关注的问题：", patient),
		target.IssueSummary,
		"",
		"本次随访：",
		target.ReportText,
		"",
		"请在随访顾问「需要我处理」中查看并回复；回复后医助会按您的意见落实。",
		"（本邮件由随访顾问自动发送，请勿直接回复）",
	}
	text := strings.Join(textLines, "\n")

	summary := html.EscapeString(target.IssueSummary)
	reportHTML := html.EscapeString(target.ReportText)
	reportHTML = strings.ReplaceAll(reportHTML, "\n", "<br />")
	body := []string{
		`<div style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;font-size:14px;line-height:1.7;color:#1f2933">`,
		fmt.Sprintf("<p>%s医生，您好：</p>", html.EscapeString(target.DoctorName)),
		fmt.Sprintf("<p>您的患者 <strong>%s</strong> 在随访中发现需要您关注的问题：</p>", html.EscapeString(patient)),
		fmt.Sprintf(`<p style="font-size:16px;font-weight:600;margin:8px 0 16px">%s</p>`, summary),
		"<p><strong>本次随访</strong></p>",
		fmt.Sprintf(`<p style="padding:12px 14px;border-left:3px solid #6b7280;background:#f7f7f8;margin:0 0 16px">%s</p>`, reportHTML),
		"<p>请在随访顾问「需要我处理」中查看并回复；回复后医助会按您的意见落实。</p>",
		`<p style="color:#6b7280;font-size:12px">（本邮件由随访顾问自动发送，请勿直接回复）</p>`,
		"</div>",
	}
	return subject, text, strings.Join(body, "\n")
}

func (s *Service) followupOwnerID(ctx context.Context, tenantID int64, target *followupEmailTarget) int64 {
	if target.DoctorEmployeeID != nil && *target.DoctorEmployeeID > 0 {
		return *target.DoctorEmployeeID
	}
	if strings.TrimSpace(target.DoctorName) != "" {
		var id int64
		if err := s.store.pool.QueryRow(ctx, `
			SELECT id FROM employees WHERE tenant_id = $1 AND name = $2 AND deleted_at IS NULL ORDER BY id LIMIT 1
		`, tenantID, target.DoctorName).Scan(&id); err == nil {
			return id
		}
	}
	return 0
}

// deliverEscalationEmail 发送一轮红色升级的邮件，并写逐收件人投递记录。
func (s *Service) deliverEscalationEmail(ctx context.Context, tenantID, taskID, escalationID int64) FollowupEmailSendResult {
	result := FollowupEmailSendResult{}
	if s == nil || s.store == nil || !s.followupEmailCfg.Enabled {
		return result
	}
	target, err := s.loadFollowupEmailTarget(ctx, tenantID, taskID, escalationID)
	if err != nil {
		return result
	}
	if target.Severity != "red" {
		// 黄色只进医生待办，不发邮件。
		return result
	}
	ownerID := s.followupOwnerID(ctx, tenantID, target)
	recipients := s.resolveFollowupRecipients(ctx, tenantID, ownerID)
	if len(recipients) == 0 {
		s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, 0, "", "to", "skipped", "", "no_recipients")
		result.Skipped++
		return result
	}
	subject, textBody, htmlBody := buildFollowupEscalationEmail(target)
	from := s.followupFromAddress()
	for _, recipient := range recipients {
		if recipient.Skip != "" {
			s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, recipient.ID, recipient.Email, recipient.Kind, "skipped", "", recipient.Skip)
			result.Skipped++
			continue
		}
		var existing string
		_ = s.store.pool.QueryRow(ctx, `SELECT status FROM followup_email_deliveries WHERE escalation_id = $1 AND recipient_employee_id = $2`, escalationID, recipient.ID).Scan(&existing)
		if existing == "sent" {
			continue
		}
		if s.followupEmailCfg.IsDryRun() {
			s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, recipient.ID, recipient.Email, recipient.Kind, "skipped", "", "dry_run")
			result.Skipped++
			continue
		}
		if s.followupMailer == nil {
			s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, recipient.ID, recipient.Email, recipient.Kind, "failed", "", "smtp_not_configured")
			result.Failed++
			continue
		}
		messageID, sendErr := s.followupMailer.Send(ctx, dealexpush.EmailMessage{From: from, To: recipient.Email, Subject: subject, Text: textBody, HTML: htmlBody})
		if sendErr != nil {
			s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, recipient.ID, recipient.Email, recipient.Kind, "failed", "", sendErr.Error())
			result.Failed++
			continue
		}
		s.saveFollowupDelivery(ctx, tenantID, taskID, escalationID, recipient.ID, recipient.Email, recipient.Kind, "sent", messageID, "")
		result.Sent++
	}
	return result
}

// ---------- 邮件设置 / 发送记录 / 补发 接口 ----------

type followupEmailEmployee struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Email          string `json:"email"`
	Role           string `json:"role"`
	DepartmentName string `json:"department_name"`
}

// GetFollowupEmailSettings 返回医生邮件路由配置、员工选择器与开关状态。
func (h *Handler) GetFollowupEmailSettings(w http.ResponseWriter, r *http.Request) {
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
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityTaskRead); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	employees := []followupEmailEmployee{}
	rows, err := h.service.store.pool.Query(r.Context(), `
		SELECT e.id, COALESCE(NULLIF(e.full_name, ''), COALESCE(e.name, ''), ''), COALESCE(e.email, ''), COALESCE(e.role, ''), COALESCE(d.name, '')
		FROM employees e
		LEFT JOIN departments d ON d.id = e.department_id
		WHERE e.tenant_id = $1 AND e.deleted_at IS NULL AND COALESCE(e.is_active, 1) <> 0
		ORDER BY 2
		LIMIT 500
	`, tenantID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	for rows.Next() {
		var item followupEmailEmployee
		if err := rows.Scan(&item.ID, &item.Name, &item.Email, &item.Role, &item.DepartmentName); err != nil {
			rows.Close()
			httputil.WriteInternalError(w, err.Error())
			return
		}
		employees = append(employees, item)
	}
	rows.Close()

	// 有随访任务的医生 = 路由的 owner。
	doctorRows, err := h.service.store.pool.Query(r.Context(), `
		SELECT DISTINCT
		       COALESCE(rt.doctor_employee_id, e.id, 0),
		       COALESCE(NULLIF(e.full_name, ''), COALESCE(e.name, ''), COALESCE(rt.doctor_name, '')),
		       COALESCE(e.email, '')
		FROM recording_tasks rt
		LEFT JOIN employees e ON e.tenant_id = rt.tenant_id AND e.deleted_at IS NULL
		    AND (e.id = rt.doctor_employee_id OR (rt.doctor_employee_id IS NULL AND e.name = rt.doctor_name))
		WHERE rt.tenant_id = $1 AND rt.source_type IN ('follow_up', 'followup') AND rt.status <> 'cancelled'
		ORDER BY 2
	`, tenantID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	items := []map[string]any{}
	for doctorRows.Next() {
		var ownerID int64
		var ownerName, ownerEmail string
		if err := doctorRows.Scan(&ownerID, &ownerName, &ownerEmail); err != nil {
			doctorRows.Close()
			httputil.WriteInternalError(w, err.Error())
			return
		}
		item := map[string]any{
			"owner_employee_id": ownerID,
			"owner_name":        ownerName,
			"owner_email":       ownerEmail,
			"event_type":        "escalation",
			"to_employee_ids":   []int64{},
			"cc_employee_ids":   []int64{},
		}
		if ownerID > 0 {
			var rawTo, rawCC []byte
			var routeID int64
			if err := h.service.store.pool.QueryRow(r.Context(), `
				SELECT id, to_employee_ids, cc_employee_ids FROM followup_alert_routes
				WHERE tenant_id = $1 AND owner_employee_id = $2 AND event_type = 'escalation'
			`, tenantID, ownerID).Scan(&routeID, &rawTo, &rawCC); err == nil {
				var toIDs, ccIDs []int64
				_ = json.Unmarshal(rawTo, &toIDs)
				_ = json.Unmarshal(rawCC, &ccIDs)
				item["id"] = routeID
				item["to_employee_ids"] = toIDs
				item["cc_employee_ids"] = ccIDs
			}
		}
		items = append(items, item)
	}
	doctorRows.Close()

	httputil.WriteSuccess(w, map[string]any{
		"items":         items,
		"employees":     employees,
		"email_enabled": h.service.FollowupEmailEnabled(),
		"dry_run":       h.service.FollowupEmailDryRun(),
	})
}

// UpdateFollowupEmailRoute 保存某医生的收件人 / 抄送人。
func (h *Handler) UpdateFollowupEmailRoute(w http.ResponseWriter, r *http.Request) {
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
		access, err := h.resolveFollowupAccess(r.Context(), claims, tenantID, followuppermission.AbilityPermission)
		if err != nil || !isFollowupManager(access) {
			httputil.WriteForbidden(w, "邮件提醒配置需要随访管理权限")
			return
		}
	}
	ownerID, okOwner := parsePositiveID(r.PathValue("owner_employee_id"))
	eventType := strings.ToLower(strings.TrimSpace(r.PathValue("event_type")))
	if !okOwner || eventType != "escalation" {
		httputil.WriteBadRequest(w, "invalid owner or event type")
		return
	}
	var req struct {
		ToEmployeeIDs []int64 `json:"to_employee_ids"`
		CcEmployeeIDs []int64 `json:"cc_employee_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if req.ToEmployeeIDs == nil {
		req.ToEmployeeIDs = []int64{}
	}
	if req.CcEmployeeIDs == nil {
		req.CcEmployeeIDs = []int64{}
	}
	if len(req.ToEmployeeIDs) > 20 || len(req.CcEmployeeIDs) > 20 {
		httputil.WriteBadRequest(w, "收件人过多")
		return
	}
	// 校验员工都属于本机构。
	checkIDs := append(append([]int64{}, req.ToEmployeeIDs...), req.CcEmployeeIDs...)
	for _, id := range checkIDs {
		if id <= 0 {
			httputil.WriteBadRequest(w, "无效的员工")
			return
		}
	}
	if _, err := h.service.store.pool.Exec(r.Context(), `
		INSERT INTO followup_alert_routes(tenant_id, owner_employee_id, event_type, to_employee_ids, cc_employee_ids, created_by, updated_by, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $6, NOW(), NOW())
		ON CONFLICT (tenant_id, owner_employee_id, event_type) DO UPDATE
		SET to_employee_ids = EXCLUDED.to_employee_ids, cc_employee_ids = EXCLUDED.cc_employee_ids,
		    updated_by = EXCLUDED.updated_by, updated_at = NOW()
	`, tenantID, ownerID, eventType, req.ToEmployeeIDs, req.CcEmployeeIDs, claims.UserID); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]string{"status": "saved"})
}

// ListFollowupEmailDeliveries 邮件发送记录（含筛选与分页）。
func (h *Handler) ListFollowupEmailDeliveries(w http.ResponseWriter, r *http.Request) {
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
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityTaskRead); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("page_size"))
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 || pageSize > 100 {
		pageSize = 20
	}
	query := `
		SELECT d.id, d.created_at, d.task_id, d.escalation_id, d.recipient_employee_id,
		       COALESCE(NULLIF(e.full_name, ''), COALESCE(e.name, ''), ''), d.email, d.kind, d.status, d.message_id, d.error, d.sent_at,
		       COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), ''), COALESCE(rt.doctor_name, ''),
		       COALESCE(esc.issue_summary, ''), COALESCE(esc.severity, ''), COUNT(*) OVER()
		FROM followup_email_deliveries d
		LEFT JOIN employees e ON e.id = d.recipient_employee_id AND e.tenant_id = d.tenant_id
		LEFT JOIN recording_tasks rt ON rt.id = d.task_id AND rt.tenant_id = d.tenant_id
		LEFT JOIN customers c ON c.id = rt.customer_id AND c.tenant_id = rt.tenant_id
		LEFT JOIN followup_task_escalations esc ON esc.id = d.escalation_id
		WHERE d.tenant_id = $1
	`
	args := []any{tenantID}
	argIndex := 2
	if from, okFrom := followupParseDate(r.URL.Query().Get("from")); okFrom {
		query += fmt.Sprintf(" AND d.created_at >= $%d::date", argIndex)
		args = append(args, from)
		argIndex++
	}
	if to, okTo := followupParseDate(r.URL.Query().Get("to")); okTo {
		query += fmt.Sprintf(" AND d.created_at < $%d::date + INTERVAL '1 day'", argIndex)
		args = append(args, to)
		argIndex++
	}
	if status := strings.TrimSpace(r.URL.Query().Get("status")); status != "" && status != "all" {
		query += fmt.Sprintf(" AND d.status = $%d", argIndex)
		args = append(args, status)
		argIndex++
	}
	if keyword := strings.TrimSpace(r.URL.Query().Get("keyword")); keyword != "" {
		query += fmt.Sprintf(` AND (d.email ILIKE $%d OR COALESCE(NULLIF(c.name, ''), COALESCE(rt.customer_name, ''), '') ILIKE $%d OR COALESCE(esc.issue_summary, '') ILIKE $%d OR COALESCE(NULLIF(e.full_name, ''), COALESCE(e.name, ''), '') ILIKE $%d)`, argIndex, argIndex, argIndex, argIndex)
		args = append(args, "%"+keyword+"%")
		argIndex++
	}
	query += fmt.Sprintf(" ORDER BY d.created_at DESC, d.id DESC LIMIT $%d OFFSET $%d", argIndex, argIndex+1)
	args = append(args, pageSize, (page-1)*pageSize)

	rows, err := h.service.store.pool.Query(r.Context(), query, args...)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	var total int64
	for rows.Next() {
		var id, taskID, escalationID, recipientID int64
		var createdAt, sentAt *time.Time
		var recipientName, email, kind, status, messageID, errText, patientName, doctorName, issueSummary, severity string
		var rowTotal int64
		if err := rows.Scan(&id, &createdAt, &taskID, &escalationID, &recipientID, &recipientName, &email, &kind, &status, &messageID, &errText, &sentAt, &patientName, &doctorName, &issueSummary, &severity, &rowTotal); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		total = rowTotal
		item := map[string]any{
			"id": id, "created_at": followupTimePtr(createdAt), "task_id": taskID, "escalation_id": escalationID,
			"recipient_employee_id": recipientID, "recipient_name": recipientName, "email": email,
			"kind": kind, "status": status, "message_id": messageID, "error": errText,
			"sent_at": followupTimePtr(sentAt), "patient_name": patientName, "doctor_name": doctorName,
			"issue_summary": issueSummary, "severity": severity,
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WritePaginated(w, items, total, page, pageSize)
}

// SendFollowupEscalationEmail 补发一轮升级的邮件（幂等：已发送的收件人不会重复发）。
func (h *Handler) SendFollowupEscalationEmail(w http.ResponseWriter, r *http.Request) {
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
		if err := h.requireFollowupAbility(r.Context(), claims, tenantID, followuppermission.AbilityTaskRead); err != nil {
			httputil.WriteForbidden(w, err.Error())
			return
		}
	}
	escalationID, okEsc := parsePositiveID(r.PathValue("id"))
	if !okEsc {
		httputil.WriteBadRequest(w, "invalid escalation id")
		return
	}
	var taskID int64
	if err := h.service.store.pool.QueryRow(r.Context(), `
		SELECT task_id FROM followup_task_escalations WHERE tenant_id = $1 AND id = $2
	`, tenantID, escalationID).Scan(&taskID); err != nil {
		httputil.WriteNotFound(w, "escalation not found")
		return
	}
	result := h.service.deliverEscalationEmail(r.Context(), tenantID, taskID, escalationID)
	httputil.WriteSuccess(w, result)
}
