package institutionreport

import (
	"context"
	"fmt"
	"sort"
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
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false`,
		tenantID, from, to).Scan(&n, &dur)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM recording_tasks t
		JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false`,
		tenantID, from, to).Scan(&tasks)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM content_insights i
		JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false`,
		tenantID, from, to).Scan(&insights)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM content_frequent_questions WHERE tenant_id=$1`, tenantID).Scan(&questions)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND NOT EXISTS (SELECT 1 FROM recordings r WHERE r.id::text=f.source_id
			AND COALESCE(r.is_demo,false) = true)
		  AND (
			EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
				AND COALESCE(r2.recorded_at, r2.created_at) >= $2 AND COALESCE(r2.recorded_at, r2.created_at) < $3)
			OR (NOT EXISTS (SELECT 1 FROM recordings r3 WHERE r3.id::text=f.source_id)
				AND f.created_at >= $2 AND f.created_at < $3)
		  )`,
		tenantID, from, to).Scan(&risks)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM customers WHERE tenant_id=$1`, tenantID).Scan(&customers)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM customer_follow_ups WHERE tenant_id=$1`, tenantID).Scan(&followups)

	// 数据完备性：本期录音里有多少条真正可分析（有转写 / 已完成分析）
	var transcribed, analyzed int
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false
		  AND LENGTH(COALESCE(transcription_text,'')) > 50`,
		tenantID, from, to).Scan(&transcribed)
	_ = g.pool.QueryRow(ctx, `SELECT count(*) FROM recordings
		WHERE tenant_id=$1 AND deleted_at IS NULL
		  AND COALESCE(recorded_at, created_at) >= $2 AND COALESCE(recorded_at, created_at) < $3
		  AND COALESCE(is_demo,false) = false
		  AND analysis_status = 'completed' AND LENGTH(COALESCE(transcription_text,'')) > 50`,
		tenantID, from, to).Scan(&analyzed)

	fmt.Fprintf(&b, "## 基础指标（仅统计观察期内）\n\n- 接诊录音：%d 通，总时长 %d 分钟\n- 其中已完成转写：%d 通；已完成分析：%d 通\n- 本期回访任务：%d 条\n- 本期灵感：%d 条\n- 候选问题：%d 条\n- 本期合规预警：%d 次（AI 识别、待人工核实）\n- 客户总数：%d 名；随访记录：%d 次\n\n",
		n, dur/60, transcribed, analyzed, tasks, insights, questions, risks, customers, followups)
	// 灵感类型分布（归一化后）与价值计数
	b.WriteString("## 灵感盘点（本期，按所属录音时间统计）\n\n")
	rows, err := g.pool.Query(ctx, `SELECT type, count(*), count(*) FILTER (WHERE payload->>'value_level'='高'),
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
	if transcribed < n {
		fmt.Fprintf(&b, "> 数据完备性提示：本期 %d 通录音中，%d 通无有效转写，%d 通未完成分析。报告中涉及这些录音的判断只能基于已有转写，缺失部分不要臆测。\n\n",
			n, n-transcribed, n-analyzed)
	}

	b.WriteString("## 合规预警\n\n")
	rows, err = g.pool.Query(ctx, `SELECT rule_code, evidence::text FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
			AND COALESCE(r2.recorded_at, r2.created_at) >= $2 AND COALESCE(r2.recorded_at, r2.created_at) < $3)
		ORDER BY f.created_at DESC LIMIT 10`, tenantID, from, to)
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
	rows, err = g.pool.Query(ctx, `SELECT t.id, t.title, t.status, COALESCE(NULLIF(t.script,''), t.phone_script, ''), COALESCE(t.next_contact_at::text,'')
		FROM recording_tasks t JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		ORDER BY t.id LIMIT 25`, tenantID, from, to)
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
	rows, err = g.pool.Query(ctx, `SELECT i.type, i.topic FROM content_insights i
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
	rows, err = g.pool.Query(ctx, `SELECT r.id, COALESCE(r.transcription_text,'')
		FROM recordings r WHERE r.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2 AND COALESCE(r.recorded_at, r.created_at) < $3
		  AND COALESCE(r.is_demo,false) = false
		ORDER BY COALESCE(r.recorded_at, r.created_at) DESC, r.id DESC LIMIT 12`, tenantID, from, to)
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
		return "写数据基础：1–2 段，80–160 字，只陈述事实；若数据包给了数据完备性提示（无转写/未分析的通数），必须如实写出，不得省略。"
	case "insight_review":
		return "写第三章「已具备的经营资产」的 3.1 小节：第一行写小节标题「### 获客 · 内容素材」，正文 350–550 字。先定量总账（本期灵感 N 条、高价值 M 条、类型分布、已发布 0 条），再多平台叙事（朋友圈/海报/图文/短视频/公众号，用户主动刷这些平台；AI 回答只是其中一条渠道，一句话带过），结尾一句钩子。\n\n硬约束：\n1. 禁止说「全部在展台里」——展台只放被勾选的那几条（用实际条数，如「其中 5 条摆在了下面的展台里」）；\n2. 灵感是原料，不是成品：只挖出了患者原话、传播点和一条起好的钩子，文案与图片还没有做。定位是「我们已经替你做了前半段，最后一步还需要人来发」；\n3. 禁止复述或改写入选灵感的原话，引用用指代（如“展台里那条『薄不等于轻』”）；\n4. 展台由系统自动排版在你这段之后，结尾不要写「下面就是展台」之类的过渡句，直接收束。"
	case "holes":
		return "写「发现与应对」章：一段归类 + 一张表 + 一段收尾。"
	case "products":
		return "写「行动建议」章：六个产品块，口号逐字取产品配置。"
	case "closing":
		return "写「预期变化」章：6 条以内 + 一句可兑现承诺 + 紧迫感收尾。"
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
