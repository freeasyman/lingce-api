package institutionreport

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

// InsightCandidate 选材候选（一条灵感 + 打分理由）。
type InsightCandidate struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Topic     string `json:"topic"`
	Value     string `json:"value_level"`
	Quote     string `json:"quote"`
	Hook      string `json:"hook"`
	HookKind  string `json:"hook_kind"`
	Caution   string `json:"caution,omitempty"`
	Score     int    `json:"score"`
	Reasons   string `json:"reasons"`
	Selected  bool   `json:"selected"`
}

type insightRow struct {
	ID    int64
	Type  string
	Topic string
	Payload string
}

// insightPayload 只取打分需要的字段。
type insightPayload struct {
	ValueLevel           string `json:"value_level"`
	ValueJudgment        string `json:"value_judgment"`
	Quotes               []struct {
		Text    string `json:"text"`
		Speaker string `json:"speaker"`
	} `json:"quotes"`
	Counterintuitive string `json:"counterintuitive_point"`
	GoldenQuote      string `json:"golden_quote"`
	EmotionHook      string `json:"emotion_hook"`
	IdentityHook     string `json:"identity_resonance"`
	NumberHook       string `json:"number_hook"`
	Prevalence       string `json:"prevalence"`
	PerForm          map[string]struct {
		Hook    string `json:"hook"`
		Opening string `json:"opening"`
	} `json:"per_form"`
	Risks struct {
		ForbiddenClaims []string `json:"forbidden_claims"`
	} `json:"risks"`
}

// InsightSelector 初选打分器（见生成设计文档 9.5.2）。
type InsightSelector struct {
	pool *pgxpool.Pool
}

// NewInsightSelector 创建选择器。
func NewInsightSelector(pool *pgxpool.Pool) *InsightSelector { return &InsightSelector{pool: pool} }

// normalizeType 老英文类型归一化（只用于统计与展示，不改库）。
func normalizeType(t string) string {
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

// Candidates 计算本期候选清单（Top 10）。
func (s *InsightSelector) Candidates(ctx context.Context, tenantID int64, from, to string, selectedIDs []int64) ([]InsightCandidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT i.id, i.type, i.topic, COALESCE(i.payload::text,'')
		FROM content_insights i
		JOIN recordings r ON r.id = i.recording_id
		WHERE i.tenant_id=$1 AND r.deleted_at IS NULL
		  AND COALESCE(r.recorded_at, r.created_at) >= $2::date AND COALESCE(r.recorded_at, r.created_at) < $3::date
		  AND COALESCE(r.is_demo,false) = false AND COALESCE(r.duration,0) >= 60
		ORDER BY i.id DESC LIMIT 1000`,
		tenantID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type scored struct {
		cand InsightCandidate
		key  int
	}
	var list []scored
	for rows.Next() {
		var r insightRow
		if err := rows.Scan(&r.ID, &r.Type, &r.Topic, &r.Payload); err != nil {
			return nil, err
		}
		var p insightPayload
		if r.Payload == "" {
			continue // 老数据无 payload：不进候选
		}
		if err := json.Unmarshal([]byte(r.Payload), &p); err != nil {
			continue
		}
		c, ok := s.score(r, p)
		if !ok {
			continue
		}
		list = append(list, scored{cand: c})
	}
	// 去重：同 topic 取最高分；同类型最多 3 条
	sort.Slice(list, func(i, j int) bool { return list[i].cand.Score > list[j].cand.Score })
	seenTopic := map[string]bool{}
	typeCount := map[string]int{}
	out := make([]InsightCandidate, 0, 10)
	for _, it := range list {
		c := it.cand
		if seenTopic[c.Topic] || typeCount[c.Type] >= 3 {
			continue
		}
		seenTopic[c.Topic] = true
		typeCount[c.Type]++
		out = append(out, c)
		if len(out) >= 10 {
			break
		}
	}
	sel := map[int64]bool{}
	for _, id := range selectedIDs {
		sel[id] = true
	}
	for i := range out {
		out[i].Selected = sel[out[i].ID]
	}
	return out, nil
}

// score 按 9.5.2 打分；返回 false 表示不满足过滤条件。
func (s *InsightSelector) score(r insightRow, p insightPayload) (InsightCandidate, bool) {
	// 过滤
	if p.ValueLevel == "低" {
		return InsightCandidate{}, false
	}
	if len(p.Quotes) == 0 {
		return InsightCandidate{}, false
	}
	_, hasPyq := p.PerForm["朋友圈"]
	_, hasHaibao := p.PerForm["海报"]
	if !hasPyq && !hasHaibao {
		return InsightCandidate{}, false
	}
	score := 0
	var reasons []string
	if strings.TrimSpace(p.Counterintuitive) != "" {
		score += 3
		reasons = append(reasons, "反直觉")
	}
	if strings.TrimSpace(p.GoldenQuote) != "" {
		score += 3
		reasons = append(reasons, "金句")
	}
	if strings.TrimSpace(p.EmotionHook) != "" || strings.TrimSpace(p.IdentityHook) != "" {
		score += 2
		reasons = append(reasons, "共鸣")
	}
	if strings.TrimSpace(p.NumberHook) != "" {
		score += 1
		reasons = append(reasons, "带数字")
	}
	switch strings.ToLower(strings.TrimSpace(p.Prevalence)) {
	case "偶发", "少见", "rare", "uncommon":
		score += 1
		reasons = append(reasons, "少见")
	case "常见", "common":
		// 不加分
	case "普遍", "universal":
		// 不加分
	}
	// 类型决胜分（不进总分，排序时用 Score 之后按 typeRank 决定）
	_ = normalizeType(r.Type)

	// 取第一条患者/咨询师原话
	quote := ""
	if len(p.Quotes) > 0 {
		quote = p.Quotes[0].Text
	}
	// 钩子：优先朋友圈，其次海报
	hook, hookKind := "", ""
	if f, ok := p.PerForm["朋友圈"]; ok && f.Hook != "" {
		hook, hookKind = f.Hook, "朋友圈"
	} else if f, ok := p.PerForm["海报"]; ok && f.Hook != "" {
		hook, hookKind = f.Hook, "海报"
	}
	caution := ""
	if len(p.Risks.ForbiddenClaims) > 0 {
		caution = "发布注意：" + strings.Join(p.Risks.ForbiddenClaims, "、")
	}
	return InsightCandidate{
		ID:       r.ID,
		Type:     normalizeType(r.Type),
		Topic:    r.Topic,
		Value:    p.ValueLevel,
		Quote:    quote,
		Hook:     hook,
		HookKind: hookKind,
		Caution:  caution,
		Score:    score,
		Reasons:  strings.Join(reasons, " + "),
	}, true
}

// TopIDs 初选前 N 条（生成兜底用）。
func (s *InsightSelector) TopIDs(ctx context.Context, tenantID int64, from, to string, n int) ([]int64, error) {
	cands, err := s.Candidates(ctx, tenantID, from, to, nil)
	if err != nil {
		return nil, err
	}
	if n > len(cands) {
		n = len(cands)
	}
	ids := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		ids = append(ids, cands[i].ID)
	}
	return ids, nil
}

// ComplianceCandidate 合规体验段候选。
type ComplianceCandidate struct {
	ID        string `json:"id"`
	RuleCode  string `json:"rule_code"`
	RiskLabel string `json:"risk_label"`
	Quote     string `json:"quote"`
	Score     int    `json:"score"`
	Reasons   string `json:"reasons"`
	Selected  bool   `json:"selected"`
}

// FollowupCandidate 回访体验段候选。
type FollowupCandidate struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Script    string `json:"script"`
	Score     int    `json:"score"`
	Reasons   string `json:"reasons"`
	Selected  bool   `json:"selected"`
}

func complianceRiskLabel(rule string) string {
	switch rule {
	case "communication.guarantee.absolute":
		return "绝对化承诺"
	case "communication.guarantee.direct":
		return "直接承诺"
	case "communication.fear.exaggeration":
		return "夸大式恐吓"
	case "communication.guarantee.duration":
		return "疗效时长承诺"
	case "communication.misleading.data_unverified":
		return "数据未核实"
	default:
		return rule
	}
}

func complianceSeverity(rule string) int {
	switch rule {
	case "communication.guarantee.absolute", "communication.guarantee.direct":
		return 4
	case "communication.fear.exaggeration":
		return 3
	case "communication.guarantee.duration":
		return 2
	case "communication.misleading.data_unverified":
		return 1
	default:
		return 1
	}
}

// ComplianceCandidates 合规体验段候选（Top 10）。
func (s *InsightSelector) ComplianceCandidates(ctx context.Context, tenantID int64, from, to string, selected []string) ([]ComplianceCandidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT f.id::text, f.rule_code, f.evidence::text
		FROM compliance_findings f
		WHERE f.tenant_id=$1
		  AND EXISTS (SELECT 1 FROM recordings r2 WHERE r2.id::text=f.source_id
			AND COALESCE(r2.recorded_at, r2.created_at) >= $2::date AND COALESCE(r2.recorded_at, r2.created_at) < $3::date
			AND COALESCE(r2.is_demo,false)=false AND COALESCE(r2.duration,0) >= 60)
		ORDER BY f.created_at DESC LIMIT 200`, tenantID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type scored struct {
		cand ComplianceCandidate
	}
	var list []scored
	for rows.Next() {
		var id, rule, ev string
		if err := rows.Scan(&id, &rule, &ev); err != nil {
			return nil, err
		}
		var quotes []struct {
			Quote string `json:"quote"`
		}
		_ = json.Unmarshal([]byte(ev), &quotes)
		if len(quotes) == 0 || strings.TrimSpace(quotes[0].Quote) == "" {
			continue
		}
		quote := strings.TrimSpace(quotes[0].Quote)
		score := complianceSeverity(rule)
		var reasons []string
		reasons = append(reasons, complianceRiskLabel(rule))
		low := strings.ToLower(quote)
		for _, w := range []string{"最", "绝对", "保证", "包"} {
			if strings.Contains(low, w) {
				score++
				reasons = append(reasons, "绝对词")
				break
			}
		}
		if strings.ContainsAny(quote, "0123456789") {
			score++
			reasons = append(reasons, "带数字")
		}
		if len(quotes) > 1 {
			score++
			reasons = append(reasons, "多条原话")
		}
		list = append(list, scored{cand: ComplianceCandidate{ID: id, RuleCode: rule, RiskLabel: complianceRiskLabel(rule), Quote: quote, Score: score, Reasons: strings.Join(reasons, " + ")}})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].cand.Score > list[j].cand.Score })
	ruleCount := map[string]int{}
	out := make([]ComplianceCandidate, 0, 10)
	for _, it := range list {
		if ruleCount[it.cand.RuleCode] >= 2 {
			continue
		}
		ruleCount[it.cand.RuleCode]++
		out = append(out, it.cand)
		if len(out) >= 10 {
			break
		}
	}
	sel := map[string]bool{}
	for _, id := range selected {
		sel[id] = true
	}
	for i := range out {
		out[i].Selected = sel[out[i].ID]
	}
	return out, nil
}

// FollowupCandidates 回访体验段候选（Top 10）。
func (s *InsightSelector) FollowupCandidates(ctx context.Context, tenantID int64, from, to string, selected []int64) ([]FollowupCandidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT t.id, t.title, COALESCE(NULLIF(t.script,''), t.phone_script, ''), COALESCE(r.duration,0)
		FROM recording_tasks t JOIN recordings r ON r.id = t.recording_id
		WHERE t.tenant_id=$1 AND COALESCE(r.recorded_at, r.created_at) >= $2::date AND COALESCE(r.recorded_at, r.created_at) < $3::date
		  AND COALESCE(r.is_demo,false)=false AND COALESCE(r.duration,0) >= 60
		ORDER BY t.id DESC LIMIT 300`, tenantID, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type scored struct {
		cand FollowupCandidate
	}
	var list []scored
	for rows.Next() {
		var id int64
		var title, script string
		var dur int
		if err := rows.Scan(&id, &title, &script, &dur); err != nil {
			return nil, err
		}
		if strings.TrimSpace(script) == "" {
			continue
		}
		score := 0
		var reasons []string
		if len([]rune(script)) >= 80 {
			score += 2
			reasons = append(reasons, "话术完整")
		}
		for _, w := range []string{"特意交代", "惦记着", "记得", "别硬扛"} {
			if strings.Contains(script, w) {
				score += 2
				reasons = append(reasons, "有共情")
				break
			}
		}
		if strings.ContainsAny(script, "0123456789") || strings.Contains(script, "复查") || strings.Contains(script, "方案") || strings.Contains(script, "下次") {
			score += 2
			reasons = append(reasons, "有具体动作")
		}
		if dur >= 300 {
			score++
			reasons = append(reasons, "重点患者")
		}
		list = append(list, scored{cand: FollowupCandidate{ID: id, Title: title, Script: script, Score: score, Reasons: strings.Join(reasons, " + ")}})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].cand.Score > list[j].cand.Score })
	out := make([]FollowupCandidate, 0, 10)
	for _, it := range list {
		out = append(out, it.cand)
		if len(out) >= 10 {
			break
		}
	}
	sel := map[int64]bool{}
	for _, id := range selected {
		sel[id] = true
	}
	for i := range out {
		out[i].Selected = sel[out[i].ID]
	}
	return out, nil
}
