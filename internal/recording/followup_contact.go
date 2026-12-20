package recording

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// appendFollowupContact 在完成一次联系的同一事务里：
//  1. 记一条联系记录（第 N 次）——含意图 / 结果 / 原因枚举与达成判定；
//  2. 若任务属于医生交办后的重开，则办结上一轮升级；
//  3. 按风险信号级别（字典）+ 结果枚举（需医生）决定是否升级，红/黄创建新一轮升级。
//
// 枚举约定（界面不得写死选项）：
//   - result_code 必须属于任务意图（task.intent_code），outcome 由结果枚举决定（reached/not_reached/escalate/unknown）；
//   - reason_code 可空，必须命中通用或本意图的原因枚举；
//   - signals 命中风险信号枚举，级别 red → 需升级，yellow → 提醒留意；
//   - 兼容旧的快捷动作（改期 / 已办结）与旧调用：没有 result_code 时按 label 归属 outcome。
func (s *Store) appendFollowupContact(ctx context.Context, tx pgx.Tx, taskID, actorID int64, req CompleteTaskRequest) error {
	var tenantID int64
	var sourceType string
	var contactMethod *string
	var lastRound int
	var reopenedFrom *int
	var intentCode string
	if err := tx.QueryRow(ctx, `
		SELECT tenant_id, COALESCE(source_type, ''), contact_method,
		       COALESCE(last_contact_round, 0), reopened_from_round, COALESCE(intent_code, '')
		FROM recording_tasks WHERE id = $1 FOR UPDATE
	`, taskID).Scan(&tenantID, &sourceType, &contactMethod, &lastRound, &reopenedFrom, &intentCode); err != nil {
		return fmt.Errorf("followup lock task: %w", err)
	}
	if sourceType != "follow_up" && sourceType != "followup" {
		return nil
	}
	if intentCode == "" {
		intentCode = "other"
	}

	execResult := ""
	if req.ExecutionResult != nil {
		execResult = strings.TrimSpace(*req.ExecutionResult)
	}
	label := ""
	if req.Label != nil {
		label = strings.TrimSpace(*req.Label)
	}
	resultCode := ""
	if req.ResultCode != nil {
		resultCode = strings.TrimSpace(*req.ResultCode)
	}
	reasonCode := ""
	if req.ReasonCode != nil {
		reasonCode = strings.TrimSpace(*req.ReasonCode)
	}

	// 结果枚举 → 达成判定 → 联系主标签（用于列表/医生页的通用展示）。
	outcome := ""
	if resultCode != "" {
		if err := tx.QueryRow(ctx, `
			SELECT outcome FROM followup_dictionaries
			WHERE kind = 'result' AND code = $3 AND intent_code = $2 AND active AND tenant_id IN (0, $1)
			ORDER BY tenant_id DESC LIMIT 1
		`, tenantID, intentCode, resultCode).Scan(&outcome); err != nil {
			return fmt.Errorf("无效的结果选项")
		}
		switch outcome {
		case "reached":
			label = "smooth"
		case "unknown":
			label = "unreachable"
		default:
			label = "issue"
		}
		if reasonCode != "" {
			var exists bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM followup_dictionaries
					WHERE kind = 'reason' AND code = $3 AND active AND tenant_id IN (0, $1) AND intent_code IN ('', $2)
				)
			`, tenantID, intentCode, reasonCode).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("无效的原因选项")
			}
		}
	} else {
		// 兼容旧调用 / 快捷动作：没有结果枚举时按 label 归属 outcome。
		if label == "" {
			switch execResult {
			case "connected":
				label = "smooth"
				outcome = "reached"
			case "no_answer":
				label = "unreachable"
				outcome = "unknown"
			}
		}
		switch label {
		case "smooth", "closed", "rescheduled", "recontacted":
			if outcome == "" {
				outcome = "reached"
			}
		case "issue":
			if outcome == "" {
				outcome = "not_reached"
			}
		case "unreachable":
			if outcome == "" {
				outcome = "unknown"
			}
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
	// 候选沟通情况（「+ 新情况」）：字典外名称，去重、限长、最多 10 条；并入本次 issue_tags 显示。
	candidateSituations := []string{}
	for _, raw := range req.CandidateSituations {
		label := strings.TrimSpace(raw)
		if label == "" || len([]rune(label)) > 32 {
			continue
		}
		duplicate := false
		for _, existing := range candidateSituations {
			if existing == label {
				duplicate = true
				break
			}
		}
		if !duplicate {
			candidateSituations = append(candidateSituations, label)
		}
		if len(candidateSituations) >= 10 {
			break
		}
	}
	for _, label := range candidateSituations {
		present := false
		for _, existing := range issueTags {
			if existing == label {
				present = true
				break
			}
		}
		if !present {
			issueTags = append(issueTags, label)
		}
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

	// 候选信号（「+ 新信号」）：字典外名称，默认红级；去重、限长、最多 10 条。
	candidates := []string{}
	for _, raw := range req.CandidateSignals {
		label := strings.TrimSpace(raw)
		if label == "" {
			continue
		}
		if len([]rune(label)) > 32 {
			return fmt.Errorf("候选信号名称过长")
		}
		duplicate := false
		for _, existing := range candidates {
			if existing == label {
				duplicate = true
				break
			}
		}
		if !duplicate {
			candidates = append(candidates, label)
		}
		if len(candidates) >= 10 {
			break
		}
	}
	candidatesJSON, _ := json.Marshal(candidates)

	// 风险信号按字典级别判定（red → 需升级；yellow → 提醒留意）。
	severity := ""
	if req.Severity != nil {
		severity = strings.TrimSpace(*req.Severity)
	}
	if len(signals) > 0 {
		levels := map[string]string{}
		rows, err := tx.Query(ctx, `
			SELECT code, level FROM followup_dictionaries
			WHERE kind = 'risk_signal' AND active AND tenant_id IN (0, $1)
			ORDER BY tenant_id ASC
		`, tenantID)
		if err != nil {
			return fmt.Errorf("followup load risk signals: %w", err)
		}
		for rows.Next() {
			var code, level string
			if err := rows.Scan(&code, &level); err != nil {
				rows.Close()
				return err
			}
			levels[code] = level
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		hasRed, hasYellow := false, false
		for _, signal := range signals {
			level, ok := levels[signal]
			if !ok {
				return fmt.Errorf("无效的风险信号：%s", signal)
			}
			if level == "red" {
				hasRed = true
			}
			if level == "yellow" {
				hasYellow = true
			}
		}
		if hasRed {
			severity = "red"
		} else if hasYellow && severity == "" {
			severity = "yellow"
		}
	}
	// 结果枚举的"需医生"（需医生解读 / 需医生解释）自动进入医生待办。
	if outcome == "escalate" && severity == "" {
		severity = "yellow"
	}
	// 候选信号默认按红色处理（宁升级勿漏；评审后可在字典里降级）。
	if len(candidates) > 0 {
		severity = "red"
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO followup_task_contacts(tenant_id, task_id, round, label, execution_result, signals, candidate_signals, issue_tags, key_facts, reason, note, result_code, reason_code, outcome, channel, contacted_at, created_by)
		VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8::jsonb, $9, $10, $11, $12, $13, $14, $15, NOW(), $16)
	`, tenantID, taskID, round, label, execResult, string(signalsJSON), string(candidatesJSON), string(tagsJSON), keyFacts, reason, note, resultCode, reasonCode, outcome, channel, actorID); err != nil {
		return fmt.Errorf("followup insert contact: %w", err)
	}
	// 医助自己加的词：直接留成本机构（租户级）字典条目，不需要任何人确认。
	// 信号默认按红色（宁升级勿漏）；情况无级别。平台内置层不受影响。
	for _, candidateLabel := range candidates {
		var candidateID int64
		if err := tx.QueryRow(ctx, `
			INSERT INTO followup_signal_candidates(tenant_id, kind, label, status, level, source_task_id, created_by, reviewed_by, reviewed_at, created_at, updated_at)
			VALUES ($1, 'risk_signal', $2, 'confirmed', 'red', $3, $4, $4, NOW(), NOW(), NOW())
			ON CONFLICT (tenant_id, label) DO UPDATE
			SET status = CASE WHEN followup_signal_candidates.status = 'rejected' THEN 'confirmed' ELSE followup_signal_candidates.status END,
			    updated_at = NOW()
			RETURNING id
		`, tenantID, candidateLabel, taskID, actorID).Scan(&candidateID); err != nil {
			return fmt.Errorf("followup save signal candidate: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO followup_dictionaries(tenant_id, kind, intent_code, code, label, outcome, level, specialty, sort, active, created_at, updated_at)
			VALUES ($1, 'risk_signal', '', $2, $3, '', 'red', '机构自定义', 900, true, NOW(), NOW())
			ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
			SET label = EXCLUDED.label, level = EXCLUDED.level, specialty = EXCLUDED.specialty, active = true, updated_at = NOW()
		`, tenantID, fmt.Sprintf("cand_%d", candidateID), candidateLabel); err != nil {
			return fmt.Errorf("followup keep tenant signal: %w", err)
		}
	}
	for _, candidateLabel := range candidateSituations {
		var candidateID int64
		if err := tx.QueryRow(ctx, `
			INSERT INTO followup_signal_candidates(tenant_id, kind, label, status, level, source_task_id, created_by, reviewed_by, reviewed_at, created_at, updated_at)
			VALUES ($1, 'situation', $2, 'confirmed', 'none', $3, $4, $4, NOW(), NOW(), NOW())
			ON CONFLICT (tenant_id, label) DO UPDATE
			SET status = CASE WHEN followup_signal_candidates.status = 'rejected' THEN 'confirmed' ELSE followup_signal_candidates.status END,
			    updated_at = NOW()
			RETURNING id
		`, tenantID, candidateLabel, taskID, actorID).Scan(&candidateID); err != nil {
			return fmt.Errorf("followup save situation candidate: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO followup_dictionaries(tenant_id, kind, intent_code, code, label, outcome, level, specialty, sort, active, created_at, updated_at)
			VALUES ($1, 'situation', '', $2, $3, '', '', '机构自定义', 900, true, NOW(), NOW())
			ON CONFLICT (tenant_id, kind, intent_code, code) DO UPDATE
			SET label = EXCLUDED.label, specialty = EXCLUDED.specialty, active = true, updated_at = NOW()
		`, tenantID, fmt.Sprintf("cand_%d", candidateID), candidateLabel); err != nil {
			return fmt.Errorf("followup keep tenant situation: %w", err)
		}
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
