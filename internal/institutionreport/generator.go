package institutionreport

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Generator 负责拼素材包、调网关写章节。
type Generator struct {
	pool *pgxpool.Pool
	llm  *llmgateway.Client
}

// NewGenerator 创建 Generator。
func NewGenerator(pool *pgxpool.Pool, llm *llmgateway.Client) *Generator {
	return &Generator{pool: pool, llm: llm}
}

// DataPack 素材包（markdown 文本，尽量原样给模型）。
func (g *Generator) DataPack(ctx context.Context, tenantID int64, from, to time.Time) (string, error) {
	global, _, err := g.DataPackSections(ctx, tenantID, from, to)
	return global, err
}

// DataPackSections 返回：全局素材（指标/合规/任务/灵感）+ 每通录音的明细（录音号 → markdown）。
func (g *Generator) DataPackSections(ctx context.Context, tenantID int64, from, to time.Time) (string, map[int64]string, error) {
	var b strings.Builder
	// 同一快照：全部查询放进一个 REPEATABLE READ 只读事务，
	// 避免采集期间新数据写入导致各段数字不一致（如 582 vs 583）。
	var q querier = g.pool
	if tx, err := g.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}); err == nil {
		defer tx.Rollback(ctx)
		q = tx
	}
	var n, dur, tasks, insights, questions, risks, customers, followups int
	// 示范录音（file_name 以「示范录音」开头 / source=demo）是提供给机构的演示素材，不算患者数据
	_ = q.QueryRow(ctx, `SELECT count(*), COALESCE(sum(duration),0) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false
		  AND COALESCE(duration,0) >= 60`,
		tenantID, from, to).Scan(&n, &dur)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM recording_tasks t
		JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false AND COALESCE(r.duration,0) >= 60`,
		tenantID, from, to).Scan(&tasks)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM content_insights i
		JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false AND COALESCE(r.duration,0) >= 60`,
		tenantID, from, to).Scan(&insights)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM content_frequent_questions WHERE tenant_id=$1`, tenantID).Scan(&questions)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND NOT EXISTS (SELECT 1 FROM recordings r WHERE r.id::text=f.source_id
			AND COALESCE(r.is_demo,false) = true)
		  AND (
			EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
				AND COALESCE(r2.recorded_at, r2.created_at) >= $2 AND COALESCE(r2.recorded_at, r2.created_at) < $3
				AND COALESCE(r2.duration,0) >= 60)
			OR (NOT EXISTS (SELECT 1 FROM recordings r3 WHERE r3.id::text=f.source_id)
				AND f.created_at >= $2 AND f.created_at < $3)
		  )`,
		tenantID, from, to).Scan(&risks)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM customers WHERE tenant_id=$1`, tenantID).Scan(&customers)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM customer_follow_ups WHERE tenant_id=$1`, tenantID).Scan(&followups)

	// 数据完备性：本期录音里有多少条真正可分析（有转写 / 已完成分析）
	var transcribed, analyzed int
	_ = q.QueryRow(ctx, `SELECT count(*) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false
		  AND COALESCE(duration,0) >= 60
		  AND LENGTH(COALESCE(transcription_text,'')) > 50`,
		tenantID, from, to).Scan(&transcribed)
	_ = q.QueryRow(ctx, `SELECT count(*) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false
		  AND COALESCE(duration,0) >= 60
		  AND analysis_status = 'completed' AND LENGTH(COALESCE(transcription_text,'')) > 50`,
		tenantID, from, to).Scan(&analyzed)

	fmt.Fprintf(&b, "## 基础指标（仅统计观察期内）\n\n- 有效录音：%d 通，总时长 %d 分钟（已剔除时长不足 60 秒的无效片段）\n- 其中已完成转写：%d 通；已完成分析：%d 通\n- 本期回访任务：%d 条\n- 本期灵感：%d 条\n- 候选问题：%d 条\n- 本期合规预警：%d 次（AI 识别、待人工核实）\n- 客户总数：%d 名；随访记录：%d 次\n\n",
		n, dur/60, transcribed, analyzed, tasks, insights, questions, risks, customers, followups)
	// 角色结构：医生/咨询师分列（随访只从医生录音生成，此结构决定体验段是否激活）
	docCnt, conCnt, otherCnt := 0, 0, 0
	_ = q.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE business_scope='doctor'),
		count(*) FILTER (WHERE business_scope='consultant'),
		count(*) FILTER (WHERE business_scope IS NULL OR business_scope NOT IN ('doctor','consultant'))
		FROM recordings WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false AND COALESCE(duration,0) >= 60`,
		tenantID, from, to).Scan(&docCnt, &conCnt, &otherCnt)
	fmt.Fprintf(&b, "- 角色结构：医生录音 %d 通；咨询师录音 %d 通；其它 %d 通（随访任务只从医生录音生成）\n\n", docCnt, conCnt, otherCnt)
	// 灵感类型分布（归一化后）与价值计数
	b.WriteString("## 灵感盘点（本期，按所属录音时间统计）\n\n")
	rows, err := q.Query(ctx, `SELECT type, count(*), count(*) FILTER (WHERE payload->>'value_level'='高'),
		count(*) FILTER (WHERE payload->>'value_level'='中')
		FROM content_insights i JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false)=false
		GROUP BY type ORDER BY count(*) DESC`, tenantID, from, to)
	if err == nil {
		dist := map[string][3]int{}
		total, high, mid := 0, 0, 0
		for rows.Next() {
			var t string
			var c, h, m int
			if rows.Scan(&t, &c, &h, &m) == nil {
				nt := normalizeInsightType(t)
				d := dist[nt]
				d[0] += c
				d[1] += h
				d[2] += m
				dist[nt] = d
			}
		}
		rows.Close()
		keys := make([]string, 0, len(dist))
		for k := range dist {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			d := dist[k]
			total += d[0]
			high += d[1]
			mid += d[2]
			fmt.Fprintf(&b, "- %s：%d 条（高价值 %d / 中价值 %d）\n", k, d[0], d[1], d[2])
		}
		fmt.Fprintf(&b, "\n合计：灵感 %d 条，其中高价值 %d 条、中价值 %d 条；已发布 0 条。\n\n", total, high, mid)
	}
	// 合规盘点（3.2）
	b.WriteString("## 合规盘点（本期，按所属录音时间统计）\n\n")
	rows2, err2 := q.Query(ctx, `SELECT f.rule_code, count(*)
		FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
			AND COALESCE(r2.recorded_at, r2.created_at) >= $2 AND COALESCE(r2.recorded_at, r2.created_at) < $3
			AND COALESCE(r2.is_demo,false)=false AND COALESCE(r2.duration,0) >= 60)
		GROUP BY f.rule_code ORDER BY count(*) DESC`, tenantID, from, to)
	if err2 == nil {
		total := 0
		for rows2.Next() {
			var rule string
			var c2 int
			if rows2.Scan(&rule, &c2) == nil {
				total += c2
				fmt.Fprintf(&b, "- %s：%d 次\n", complianceRiskLabel(rule), c2)
			}
		}
		rows2.Close()
		fmt.Fprintf(&b, "\n合计：合规预警 %d 次（AI 识别、待人工核实），已人工核实 0 次。\n\n", total)
	}

	// 回访盘点（3.3）
	b.WriteString("## 回访盘点（本期，按所属录音时间统计）\n\n")
	rows3, err3 := q.Query(ctx, `SELECT count(*),
		count(*) FILTER (WHERE COALESCE(NULLIF(t.script,''), t.phone_script, '') <> ''),
		count(*) FILTER (WHERE t.status = 'to_execute' OR t.status = 'done')
		FROM recording_tasks t JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false)=false AND COALESCE(r.duration,0) >= 60`, tenantID, from, to)
	if err3 == nil {
		if rows3.Next() {
			var nTask, nScript, nDone int
			_ = rows3.Scan(&nTask, &nScript, &nDone)
			fmt.Fprintf(&b, "- 回访任务：%d 条，其中已写好话术 %d 条；已执行 0 条\n\n", nTask, nScript)
		}
		rows3.Close()
	}

	if transcribed < n {
		fmt.Fprintf(&b, "> 数据完备性提示：本期 %d 通录音中，%d 通无有效转写，%d 通未完成分析。这 %d 通未完成转写与分析，**不纳入本报告的判断范围**；报告中所有判断只基于已完成转写的录音，缺失部分不得推演。\n\n",
			n, n-transcribed, n-analyzed, n-transcribed)
	}

	b.WriteString("## 合规预警\n\n")
	rows, err = q.Query(ctx, `SELECT rule_code, evidence::text FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
			AND COALESCE(r2.recorded_at, r2.created_at) >= $2 AND COALESCE(r2.recorded_at, r2.created_at) < $3
			AND COALESCE(r2.duration,0) >= 60)
		ORDER BY f.created_at DESC LIMIT 10`, tenantID, from, to)
	if err == nil {
		idx := 0
		for rows.Next() {
			var rule, ev string
			if rows.Scan(&rule, &ev) == nil {
				idx++
				fmt.Fprintf(&b, "%d. [%s] %s\n", idx, complianceRiskLabel(rule), truncate(ev, 400))
			}
		}
		rows.Close()
	}
	b.WriteString("\n")

	b.WriteString("## 随访任务\n\n")
	rows, err = q.Query(ctx, `SELECT t.id, t.title, t.status, COALESCE(NULLIF(t.script,''), t.phone_script, ''), COALESCE(t.next_contact_at::text,'')
		FROM recording_tasks t JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		ORDER BY t.id LIMIT 25`, tenantID, from, to)
	if err == nil {
		taskSeq := 0
		for rows.Next() {
			var id int64
			var title, status, script, next string
			if rows.Scan(&id, &title, &status, &script, &next) == nil {
				taskSeq++
				fmt.Fprintf(&b, "- 任务 %d「%s」状态 %s；约定时间 %s；话术：「%s」\n", taskSeq, title, status, orNone(next), truncate(script, 160))
			}
		}
		rows.Close()
	}
	b.WriteString("\n")

	b.WriteString("## 灵感清单\n\n")
	rows, err = q.Query(ctx, `SELECT i.type, i.topic FROM content_insights i
		JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		ORDER BY i.id LIMIT 40`, tenantID, from, to)
	if err == nil {
		for rows.Next() {
			var t, topic string
			if rows.Scan(&t, &topic) == nil {
				fmt.Fprintf(&b, "- %s · %s\n", t, topic)
			}
		}
		rows.Close()
	}
	b.WriteString("\n")

	sections := map[int64]string{}
	rows, err = q.Query(ctx, `SELECT r.id, COALESCE(r.transcription_text,''),
		COALESCE(r.recorded_at, r.created_at)::date, COALESCE(NULLIF(r.business_scope,''),'未知')
		FROM recordings r WHERE r.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false AND COALESCE(r.duration,0) >= 60
		ORDER BY COALESCE(r.recorded_at, r.created_at) DESC, r.id DESC LIMIT 12`, tenantID, from, to)
	if err == nil {
		seq := 0
		for rows.Next() {
			var id int64
			var text string
			var recDate time.Time
			var role string
			if rows.Scan(&id, &text, &recDate, &role) != nil {
				continue
			}
			seq++
			roleCN := map[string]string{"doctor": "医生", "consultant": "咨询师", "frontdesk": "前台", "therapist": "治疗师"}[role]
			if roleCN == "" {
				roleCN = "其它"
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "\n### 对话 %d（%d月%d日 · %s）\n\n", seq, int(recDate.Month()), recDate.Day(), roleCN)
			sb.WriteString("转写全文：\n")
			sb.WriteString(truncate(text, 4000))
			sb.WriteString("\n")
			sections[id] = sb.String()
			b.WriteString(sb.String())
		}
		rows.Close()
	}
	return b.String(), sections, nil
}

func (g *Generator) analysisCard(ctx context.Context, recordingID int64) (string, error) {
	var raw string
	err := g.pool.QueryRow(ctx, `SELECT result_data::text FROM recording_analysis_results
		WHERE tenant_id=49 AND recording_id=$1 AND prompt_code='doctor_patient_core_v1' AND is_active LIMIT 1`, recordingID).Scan(&raw)
	_ = raw
	if err != nil {
		return "", err
	}
	return "", nil
}

// querier 只读查询接口（pgxpool.Pool 与 pgx.Tx 都满足）。
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// fallbackHints 兜底默认（DB 缺失时降级；以 DB 为准）。
var fallbackHints = map[string]string{
	"basics":            "写数据基础：1–2 段，80–160 字，只陈述事实；若数据包给了数据完备性提示（无转写/未分析的通数），必须如实写出，不得省略。",
	"finding":           "写一个发现：钩子→证据→转折→判断（落到经营后果）。400–700 字。",
	"case":              "写一个真实场景案例：四类句子、对句标题、洞察结尾。500–700 字。",
	"insight_review":    "写第三章「已具备的经营资产」的 3.1 小节：第一行写小节标题「### 获客 · 内容素材」，正文 350–550 字（以 DB 提示词为准）。",
	"compliance_review": "写第三章「已具备的经营资产」的 3.2 小节：第一行写小节标题「### 合规 · 风险识别」，正文 300–450 字（以 DB 提示词为准）。",
	"followup_review":   "写第三章「已具备的经营资产」的 3.3 小节：第一行写小节标题「### 回访 · 随访话术」，正文 300–450 字（以 DB 提示词为准）。",
	"holes":             "写「发现与应对」章：一段归类 + 一张表 + 一段收尾。",
	"products":          "写「行动建议」章：六个产品块，口号逐字取产品配置。",
	"closing":           "写「预期变化」章：机制清单 4–5 条（不预测数字）+ 结语五拍（收拢/展望/鼓励/希望/引导，200–300 字）。",
}

// ChapterHint 章节写作提示：从 DB（recording_analysis_prompts）取激活版本，缺失时用兜底默认。
func (g *Generator) ChapterHint(ctx context.Context, chapter string) string {
	code := "institution_health_report_hint_" + chapter
	var text string
	err := g.pool.QueryRow(ctx, `SELECT user_prompt_template FROM recording_analysis_prompts
		WHERE code=$1 AND is_active ORDER BY updated_at DESC LIMIT 1`, code).Scan(&text)
	if err == nil && strings.TrimSpace(text) != "" {
		return text
	}
	if t, ok := fallbackHints[chapter]; ok {
		return t
	}
	if strings.HasPrefix(chapter, "finding_") {
		return fallbackHints["finding"]
	}
	return fallbackHints["case"]
}

// GenerateChapter 调网关写一章。
func (g *Generator) GenerateChapter(ctx context.Context, tenantID int64, system, task, pack, chapter string) (string, error) {
	user := task + "\n\n【本章】" + g.ChapterHint(ctx, chapter) + "\n\n【数据包】\n" + pack
	resp, err := g.llm.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "operation-console",
		CallerModule:  "trial_report",
		FunctionType:  "institution_health_report",
		Provider:      "dashscope",
		ModelCode:     "qwen3.8-max",
		Messages: []llmgateway.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: user},
		},
		Params: &llmgateway.Params{Temperature: 0.3, MaxTokens: 3000, TimeoutSeconds: 600},
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Content), nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "未设置"
	}
	return s
}

// normalizeInsightType 老英文类型归一化（与选材一致，仅统计用）。
func normalizeInsightType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "question":
		return "问题"
	case "concern", "objection":
		return "顾虑"
	case "scene":
		return "共鸣场景"
	case "aha":
		return "认知瞬间"
	case "quote":
		return "金句"
	case "conversion":
		return "认知瞬间"
	case "exercise_guide":
		return "医生讲解"
	default:
		return t
	}
}
