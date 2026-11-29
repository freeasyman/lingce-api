package institutionreport

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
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
	var n, dur, tasks, insights, questions, risks, customers, followups int
	// 示范录音（file_name 以「示范录音」开头 / source=demo）是提供给机构的演示素材，不算患者数据
	_ = g.pool.QueryRow(ctx, `SELECT count(*), COALESCE(sum(duration),0) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL AND recorded_at >= $2 AND recorded_at < $3
		  AND COALESCE(file_name,'') NOT LIKE '示范录音%' AND COALESCE(source,'') <> 'demo'`,
		tenantID, from, to).Scan(&n, &dur)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM recording_tasks t
		LEFT JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND COALESCE(r.file_name,'') NOT LIKE '示范录音%' AND COALESCE(r.source,'') <> 'demo'`,
		tenantID).Scan(&tasks)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM content_insights i
		LEFT JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND COALESCE(r.file_name,'') NOT LIKE '示范录音%' AND COALESCE(r.source,'') <> 'demo'`,
		tenantID).Scan(&insights)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM content_frequent_questions WHERE tenant_id=$1`, tenantID).Scan(&questions)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM compliance_findings f
		WHERE f.tenant_id=$1 AND NOT EXISTS (
			SELECT 1 FROM recordings r WHERE r.id::text=f.source_id
			  AND (COALESCE(r.file_name,'') LIKE '示范录音%' OR COALESCE(r.source,'')='demo'))`,
		tenantID).Scan(&risks)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM customers WHERE tenant_id=$1`, tenantID).Scan(&customers)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM customer_follow_ups WHERE tenant_id=$1`, tenantID).Scan(&followups)

	fmt.Fprintf(&b, "## 基础指标\n\n- 接诊录音：%d 通，总时长 %d 分钟\n- 随访任务：%d 条\n- 灵感：%d 条\n- 候选问题：%d 条\n- 合规预警：%d 次（AI 识别、待人工核实）\n- 客户：%d 名；随访记录：%d 次\n\n",
		n, dur/60, tasks, insights, questions, risks, customers, followups)

	b.WriteString("## 合规预警\n\n")
	rows, err := g.pool.Query(ctx, `SELECT rule_code, evidence::text FROM compliance_findings f
		WHERE f.tenant_id=$1 AND NOT EXISTS (
			SELECT 1 FROM recordings r WHERE r.id::text=f.source_id
			  AND (COALESCE(r.file_name,'') LIKE '示范录音%' OR COALESCE(r.source,'')='demo'))
		ORDER BY f.created_at DESC LIMIT 10`, tenantID)
	if err == nil {
		idx := 0
		for rows.Next() {
			var rule, ev string
			if rows.Scan(&rule, &ev) == nil {
				idx++
				fmt.Fprintf(&b, "%d. [%s] %s\n", idx, rule, truncate(ev, 400))
			}
		}
		rows.Close()
	}
	b.WriteString("\n")

	b.WriteString("## 随访任务\n\n")
	rows, err = g.pool.Query(ctx, `SELECT id, title, status, COALESCE(NULLIF(script,''), phone_script, ''), COALESCE(next_contact_at::text,'')
		FROM recording_tasks WHERE tenant_id=$1 ORDER BY id LIMIT 25`, tenantID)
	if err == nil {
		for rows.Next() {
			var id int64
			var title, status, script, next string
			if rows.Scan(&id, &title, &status, &script, &next) == nil {
				fmt.Fprintf(&b, "- 任务 %d「%s」状态 %s；约定时间 %s；话术：「%s」\n", id, title, status, orNone(next), truncate(script, 160))
			}
		}
		rows.Close()
	}
	b.WriteString("\n")

	b.WriteString("## 灵感清单\n\n")
	rows, err = g.pool.Query(ctx, `SELECT type, topic FROM content_insights WHERE tenant_id=$1 ORDER BY id LIMIT 40`, tenantID)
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
	rows, err = g.pool.Query(ctx, `SELECT r.id, COALESCE(r.transcription_text,'')
		FROM recordings r WHERE r.tenant_id=$1 AND r.deleted_at IS NULL AND r.recorded_at >= $2 AND r.recorded_at < $3
		  AND COALESCE(r.file_name,'') NOT LIKE '示范录音%' AND COALESCE(r.source,'') <> 'demo'
		ORDER BY r.recorded_at DESC, r.id DESC LIMIT 12`, tenantID, from, to)
	if err == nil {
		for rows.Next() {
			var id int64
			var text string
			if rows.Scan(&id, &text) != nil {
				continue
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "\n### 录音 %d\n\n", id)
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

// ChapterHint 章节写作提示（拼在轮次提示词后面）。
func ChapterHint(chapter string) string {
	switch chapter {
	case "basics":
		return "写数据基础：1 段，80–120 字，只陈述事实。"
	case "holes":
		return "写“这些发现，分别该怎么应对”：一段归类 + 一张表 + 一段收尾。"
	case "products":
		return "写“我们建议你先做这几件事”：六个产品块，口号逐字取产品配置。"
	case "closing":
		return "写“应对之后，会发生什么”：6 条以内 + 一句可兑现承诺 + 紧迫感收尾。"
	default:
		if strings.HasPrefix(chapter, "finding_") {
			return "写一个发现：钩子→证据→转折→判断（落到经营后果）。400–700 字。"
		}
		return "写一个真实场景案例：四类句子、对句标题、洞察结尾。500–700 字。"
	}
}

// GenerateChapter 调网关写一章。
func (g *Generator) GenerateChapter(ctx context.Context, tenantID int64, system, task, pack, chapter string) (string, error) {
	user := task + "\n\n【本章】" + ChapterHint(chapter) + "\n\n【数据包】\n" + pack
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
