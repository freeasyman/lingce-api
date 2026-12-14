package complianceguard

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

var complianceRiskTypes = map[string]struct{}{
	"patient_decision": {}, "medical_safety": {}, "legal_evidence": {},
	"business_reputation": {}, "management_system": {},
}
var compliancePriorities = map[string]struct{}{"urgent": {}, "important": {}, "normal": {}}

// DroppedFinding 记录一条在单条校验中不合格而被丢弃的模型 finding。
//
// 丢弃不再把整次 run 打成 failed：合格的 findings 照常入库，丢弃明细
// 落在 run 的 discarded_count / discarded_reasons 上，供前端提示重试。
type DroppedFinding struct {
	Index    int    `json:"index"`
	RuleCode string `json:"rule_code,omitempty"`
	Reason   string `json:"reason"`
	// Quote 是失败 quote 的前 80 字（无 quote 失败时为该 finding 的第一条 quote）。
	Quote string `json:"quote"`
}

const droppedQuotePreviewRunes = 80

func truncateQuotePreview(quote string) string {
	runes := []rune(quote)
	if len(runes) <= droppedQuotePreviewRunes {
		return quote
	}
	return string(runes[:droppedQuotePreviewRunes])
}

// unifyQuotePunct 把全角标点统一为半角，便于跨标点形态比对 quote。
func unifyQuotePunct(r rune) rune {
	switch r {
	case '（':
		return '('
	case '）':
		return ')'
	case '，':
		return ','
	case '。':
		return '.'
	case '：':
		return ':'
	case '；':
		return ';'
	case '！':
		return '!'
	case '？':
		return '?'
	case '“', '”':
		return '"'
	case '‘', '’':
		return '\''
	case '、':
		return ','
	case '…':
		return '.'
	default:
		if r >= 0xFF01 && r <= 0xFF5E {
			return r - 0xFEE0 // 全角 ASCII → 半角
		}
		return r
	}
}

// normalizeQuoteText 把转写原文与模型引用统一到可比较的形态：
// 去掉全部空白、全角标点转半角、再去掉所有标点符号。
func normalizeQuoteText(text string) string {
	var builder strings.Builder
	builder.Grow(len(text))
	for _, r := range text {
		if unicode.IsSpace(r) {
			continue
		}
		r = unifyQuotePunct(r)
		if unicode.IsPunct(r) || unicode.IsSymbol(r) {
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

// quoteEllipsisMarkers 匹配「……」、单个「…」以及 ASCII 的 "..."。
// 出现省略号的 quote 视为“压缩引用”，按省略号切成多段分别校验。
var quoteEllipsisMarkers = regexp.MustCompile(`(…+|[.]{3,})`)

// quoteMatchesTranscript 判断模型 quote 能否在转写原文中找到逐字、连续的依据。
//
// 比对前双方都做规范化（去空白、统一全半角标点、去标点）；quote 含省略号时
// 按省略号切成多段，每段都必须命中规范化原文且顺序一致（匹配起点递增）。
func quoteMatchesTranscript(transcript, quote string) bool {
	normalizedTranscript := normalizeQuoteText(transcript)
	segments := quoteEllipsisMarkers.Split(quote, -1)
	cursor := 0
	found := 0
	for _, segment := range segments {
		normalized := normalizeQuoteText(segment)
		if normalized == "" {
			continue
		}
		index := strings.Index(normalizedTranscript[cursor:], normalized)
		if index < 0 {
			return false
		}
		cursor += index + len(normalized)
		found++
	}
	return found > 0
}

// Validation requires the exact transcript and enabled rules used in this call.
// This candidate parser is deliberately isolated from the legacy runtime parser.
//
// 单条丢弃语义：顶层 JSON 与 findings 数组等结构性错误仍返回 err；
// 单条 finding 校验失败只记入 dropped，继续处理其余 findings。
// 全部被丢弃时 findings 为空、err 为 nil（由调用方决定整体降级方式）。
func decodeCommunicationFindings(raw, transcript string, allowedRules []string) ([]any, []DroppedFinding, error) {
	var payload struct {
		Findings []any `json:"findings"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, nil, fmt.Errorf("invalid model JSON: %w", err)
	}
	if payload.Findings == nil {
		return nil, nil, fmt.Errorf("findings must be an array")
	}
	allowed := map[string]bool{}
	for _, rule := range allowedRules {
		allowed[rule] = true
	}
	findings := make([]any, 0, len(payload.Findings))
	dropped := make([]DroppedFinding, 0)
	for i, value := range payload.Findings {
		item, ok := value.(map[string]any)
		if !ok {
			dropped = append(dropped, DroppedFinding{
				Index:  i,
				Reason: fmt.Sprintf("finding[%d] must be object", i),
			})
			continue
		}
		failingField, failingQuote := validateCommunicationFinding(item, transcript, allowed)
		if failingField == "" {
			findings = append(findings, item)
			continue
		}
		quote := failingQuote
		if quote == "" {
			quote = firstFindingQuote(item)
		}
		dropped = append(dropped, DroppedFinding{
			Index:    i,
			RuleCode: stringValue(item["rule_code"]),
			Reason:   fmt.Sprintf("finding[%d].%s violates contract", i, failingField),
			Quote:    truncateQuotePreview(quote),
		})
	}
	return findings, dropped, nil
}

func firstFindingQuote(item map[string]any) string {
	evidence, ok := item["evidence"].([]any)
	if !ok || len(evidence) == 0 {
		return ""
	}
	if first, ok := evidence[0].(map[string]any); ok {
		if quote, ok := first["quote"].(string); ok {
			return quote
		}
	}
	return ""
}

// validateCommunicationFinding 校验单条 finding 的契约字段。
//
// 返回空 failingField 表示合格；否则返回失败字段名（例如 "evidence.quote"）
// 与失败时的 quote（quote 校验失败时是该 quote，其余字段失败时为空，
// 由调用方取第一条 quote 兜底）。
func validateCommunicationFinding(item map[string]any, transcript string, allowed map[string]bool) (failingField string, failingQuote string) {
	fail := func(field string) string {
		return field
	}
	for _, field := range []string{"theme_key", "rule_code", "question", "risk_hypothesis", "primary_risk_type", "priority"} {
		s, ok := item[field].(string)
		if !ok || strings.TrimSpace(s) == "" {
			return fail(field), ""
		}
	}
	if !allowed[item["rule_code"].(string)] {
		return fail("rule_code"), ""
	}
	for _, pair := range []struct {
		key  string
		want bool
	}{{"is_normal_communication", false}, {"review_recommended", true}} {
		b, ok := item[pair.key].(bool)
		if !ok || b != pair.want {
			return fail(pair.key), ""
		}
	}
	if _, ok := complianceRiskTypes[item["primary_risk_type"].(string)]; !ok {
		return fail("primary_risk_type"), ""
	}
	if _, ok := compliancePriorities[item["priority"].(string)]; !ok {
		return fail("priority"), ""
	}
	for _, field := range []string{"check_basis", "suggested_actions", "source_rule_codes", "related_risk_types"} {
		values, ok := item[field].([]any)
		if !ok || (field != "related_risk_types" && len(values) == 0) {
			return fail(field), ""
		}
		containsPrimary := false
		for _, v := range values {
			s, ok := v.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return fail(field), ""
			}
			if field == "related_risk_types" {
				if _, ok := complianceRiskTypes[s]; !ok {
					return fail(field), ""
				}
			}
			if field == "source_rule_codes" {
				if !allowed[s] {
					return fail(field), ""
				}
				if s == item["rule_code"] {
					containsPrimary = true
				}
			}
		}
		if field == "source_rule_codes" && !containsPrimary {
			return fail(field), ""
		}
	}
	evidence, ok := item["evidence"].([]any)
	if !ok || len(evidence) == 0 {
		return fail("evidence"), ""
	}
	for _, value := range evidence {
		e, ok := value.(map[string]any)
		if !ok {
			return fail("evidence element"), ""
		}
		quote, ok := e["quote"].(string)
		if !ok || strings.TrimSpace(quote) == "" || !quoteMatchesTranscript(transcript, quote) {
			return fail("evidence.quote"), quote
		}
		speaker, present := e["speaker"]
		if !present {
			return fail("evidence.speaker"), ""
		}
		if speaker != nil {
			s, ok := speaker.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return fail("evidence.speaker"), ""
			}
		}
		for _, key := range []string{"segment_index", "start_second", "end_second"} {
			v, present := e[key]
			if !present {
				return fail("evidence." + key), ""
			}
			if v == nil {
				continue
			}
			n, ok := v.(float64)
			if !ok || n < 0 || (key == "segment_index" && n != float64(int64(n))) {
				return fail("evidence." + key), ""
			}
		}
		start, sok := e["start_second"].(float64)
		end, eok := e["end_second"].(float64)
		if sok != eok || (sok && end < start) {
			return fail("evidence.time_range"), ""
		}
	}
	return "", ""
}
