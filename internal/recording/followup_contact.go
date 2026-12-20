package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// appendFollowupContact 在完成一次联系的同一事务里：
//  1. 记一条联系记录（第 N 次）；2. 若任务属于医生交办后的重开，则办结上一轮升级；
//  3. 红/黄信号创建新一轮升级（轮次 = 本次联系轮次）。
func (s *Store) appendFollowupContact(ctx context.Context, tx pgx.Tx, taskID, actorID int64, req CompleteTaskRequest) error {
	var tenantID int64
	var sourceType string
	var contactMethod *string
	var lastRound int
	var reopenedFrom *int
	if err := tx.QueryRow(ctx, `
		SELECT tenant_id, COALESCE(source_type, ''), contact_method,
		       COALESCE(last_contact_round, 0), reopened_from_round
		FROM recording_tasks WHERE id = $1 FOR UPDATE
	`, taskID).Scan(&tenantID, &sourceType, &contactMethod, &lastRound, &reopenedFrom); err != nil {
		return err
	}
	if sourceType != "follow_up" && sourceType != "followup" {
		return nil
	}

	execResult := ""
	if req.ExecutionResult != nil {
		execResult = strings.TrimSpace(*req.ExecutionResult)
	}
	label := ""
	if req.Label != nil {
		label = strings.TrimSpace(*req.Label)
	}
	if label == "" {
		switch execResult {
		case "connected":
			label = "smooth"
		case "no_answer":
			label = "unreachable"
		}
	}
	round := lastRound + 1

	signals := req.Signals
	if signals == nil {
		signals = []string{}
	}
	issueTags := req.IssueTags
	if issueTags == nil {
		issueTags = []string{}
	}
	signalsJSON, _ := json.Marshal(signals)
	tagsJSON, _ := json.Marshal(issueTags)
	channel := ""
	if contactMethod != nil {
		channel = strings.TrimSpace(*contactMethod)
	}
	keyFacts, reason, note := "", "", ""
	if req.KeyFacts != nil {
		keyFacts = strings.TrimSpace(*req.KeyFacts)
	}
	if req.Reason != nil {
		reason = strings.TrimSpace(*req.Reason)
	}
	if req.Note != nil {
		note = strings.TrimSpace(*req.Note)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO followup_task_contacts(tenant_id, task_id, round, label, execution_result, signals, issue_tags, key_facts, reason, note, channel, contacted_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8, $9, $10, $11, NOW(), $12)
	`, tenantID, taskID, round, label, execResult, string(signalsJSON), string(tagsJSON), keyFacts, reason, note, channel, actorID); err != nil {
		return fmt.Errorf("followup insert contact: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE recording_tasks SET last_contact_round = $2, updated_at = NOW() WHERE id = $1`, taskID, round); err != nil {
		return err
	}

	// 医生交办后的再次联系：本轮办结上一轮升级，并清除"医生已回复"标记。
	if reopenedFrom != nil {
		if _, err := tx.Exec(ctx, `
			UPDATE followup_task_escalations SET closed_at = NOW(), updated_at = NOW()
			WHERE tenant_id = $1 AND task_id = $2 AND round = $3 AND closed_at IS NULL
		`, tenantID, taskID, *reopenedFrom); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks
			SET reopened_from_round = NULL, escalation_status = 'resolved', escalation_resolution = '已按医生意见办结',
			    escalation_resolved_by = $2, escalation_resolved_at = NOW()
			WHERE id = $1
		`, taskID, actorID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO followup_task_audits(tenant_id, task_id, action, detail)
			VALUES ($1, $2, 'escalation_closed', jsonb_build_object('round', $3::int, 'actor_id', $4::bigint))
		`, tenantID, taskID, *reopenedFrom, actorID); err != nil {
			return err
		}
	}

	severity := ""
	if req.Severity != nil {
		severity = strings.TrimSpace(*req.Severity)
	}
	if severity == "red" || severity == "yellow" {
		report := ""
		if req.DoctorEscalation != nil {
			report = strings.TrimSpace(*req.DoctorEscalation)
		}
		summary := ""
		if req.IssueSummary != nil {
			summary = strings.TrimSpace(*req.IssueSummary)
		}
		if summary == "" {
			summary = followupIssueSummary(signals, reason, keyFacts, report)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO followup_task_escalations(tenant_id, task_id, round, severity, report_text, issue_summary, reported_by, reported_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
			ON CONFLICT (task_id, round) DO UPDATE
			SET severity = EXCLUDED.severity, report_text = EXCLUDED.report_text,
			    issue_summary = EXCLUDED.issue_summary, updated_at = NOW()
		`, tenantID, taskID, round, severity, report, summary, actorID); err != nil {
			return fmt.Errorf("followup insert escalation: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks SET last_escalation_round = $2, escalation_status = 'pending' WHERE id = $1
		`, taskID, round); err != nil {
			return err
		}
	}
	return nil
}

// followupIssueSummary 生成医生列表里的一句话问题（优先用前端拼好的，兜底用升级内容首行）。
func followupIssueSummary(signals []string, reason, keyFacts, report string) string {
	if strings.TrimSpace(report) != "" {
		line := strings.TrimSpace(strings.Split(report, "\n")[0])
		if runes := []rune(line); len(runes) > 80 {
			return string(runes[:80])
		}
		return line
	}
	if strings.TrimSpace(keyFacts) != "" {
		return "关键情况：" + keyFacts
	}
	if len(signals) > 0 {
		return "随访发现 " + strings.Join(signals, "、")
	}
	return "随访需要关注"
}

// TaskContactLabels 供前端字典对齐（码 → 中文）。
var TaskContactLabels = followupContactLabels
