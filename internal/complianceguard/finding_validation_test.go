package complianceguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validCandidate() map[string]any {
	return map[string]any{"theme_key": "effect_conditions", "rule_code": "r1", "source_rule_codes": []any{"r1"}, "question": "该效果是否存在无条件承诺？", "risk_hypothesis": "可能影响患者判断。", "primary_risk_type": "patient_decision", "related_risk_types": []any{"legal_evidence"}, "check_basis": []any{"沟通标准"}, "suggested_actions": []any{"与当事人沟通"}, "priority": "important", "is_normal_communication": false, "review_recommended": true, "evidence": []any{map[string]any{"quote": "保证治好", "speaker": "医生", "segment_index": nil, "start_second": nil, "end_second": nil}}}
}

// 单条丢弃语义：字段级缺陷不再让整次解析报错，而是把该 finding 记入 dropped。
func TestCandidateValidationDropsInvalidFindings(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing boolean", func(m map[string]any) { delete(m, "review_recommended") }},
		{"null boolean", func(m map[string]any) { m["review_recommended"] = nil }},
		{"string boolean", func(m map[string]any) { m["is_normal_communication"] = "false" }},
		{"normal communication", func(m map[string]any) { m["is_normal_communication"] = true }},
		{"not recommended", func(m map[string]any) { m["review_recommended"] = false }},
		{"unknown risk", func(m map[string]any) { m["related_risk_types"] = []any{"unknown"} }},
		{"null risks", func(m map[string]any) { m["related_risk_types"] = nil }},
		{"numeric basis", func(m map[string]any) { m["check_basis"] = []any{1} }},
		{"object action", func(m map[string]any) { m["suggested_actions"] = []any{map[string]any{"a": "b"}} }},
		{"null action", func(m map[string]any) { m["suggested_actions"] = []any{nil} }},
		{"empty basis", func(m map[string]any) { m["check_basis"] = []any{" "} }},
		{"illegal evidence alongside valid", func(m map[string]any) { m["evidence"] = append(m["evidence"].([]any), nil) }},
		{"invented quote", func(m map[string]any) { m["evidence"].([]any)[0].(map[string]any)["quote"] = "保证恢复正常" }},
		{"unknown primary rule", func(m map[string]any) { m["rule_code"] = "other" }},
		{"unknown source rule", func(m map[string]any) { m["source_rule_codes"] = []any{"r1", "other"} }},
		{"missing primary in source", func(m map[string]any) { m["source_rule_codes"] = []any{"r2"} }},
		{"invalid time", func(m map[string]any) { m["evidence"].([]any)[0].(map[string]any)["start_second"] = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := validCandidate()
			tt.mutate(m)
			raw, _ := json.Marshal(map[string]any{"findings": []any{m}})
			findings, dropped, err := decodeCommunicationFindings(string(raw), "医生：保证治好", []string{"r1", "r2"})
			if err != nil {
				t.Fatalf("single invalid finding must not fail the whole run: %v", err)
			}
			if len(findings) != 0 {
				t.Fatalf("findings = %d, want 0 (invalid finding must be dropped)", len(findings))
			}
			if len(dropped) != 1 {
				t.Fatalf("dropped = %d, want 1", len(dropped))
			}
			if dropped[0].Index != 0 {
				t.Fatalf("dropped index = %d, want 0", dropped[0].Index)
			}
			if dropped[0].Reason == "" {
				t.Fatal("dropped reason is empty")
			}
		})
	}
	raw, _ := json.Marshal(map[string]any{"findings": []any{validCandidate()}})
	findings, dropped, err := decodeCommunicationFindings(string(raw), "医生：保证治好", []string{"r1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || len(dropped) != 0 {
		t.Fatalf("valid candidate: findings=%d dropped=%d, want 1/0", len(findings), len(dropped))
	}
	if findings, dropped, err := decodeCommunicationFindings(`{"findings":[]}`, "正常告知", []string{"r1"}); err != nil || len(findings) != 0 || len(dropped) != 0 {
		t.Fatalf("empty findings: findings=%d dropped=%d err=%v", len(findings), len(dropped), err)
	}
	for _, raw := range []string{`{"findings":null}`, `{"findings":[`, "```json\n{\"findings\":[]}\n```"} {
		if _, _, err := decodeCommunicationFindings(raw, "", nil); err == nil {
			t.Fatal("expected strict JSON rejection")
		}
	}
}

// 全部被丢弃时：findings 为空、err 为 nil，由调用方决定整体降级方式。
func TestAllFindingsDroppedReturnsEmptyAndNoError(t *testing.T) {
	first := validCandidate()
	first["evidence"] = []any{map[string]any{"quote": "不存在的原话一", "speaker": "医生", "segment_index": nil, "start_second": nil, "end_second": nil}}
	second := validCandidate()
	second["rule_code"] = "r2"
	second["source_rule_codes"] = []any{"r2"}
	second["evidence"] = []any{map[string]any{"quote": "不存在的原话二", "speaker": "医生", "segment_index": nil, "start_second": nil, "end_second": nil}}
	raw, _ := json.Marshal(map[string]any{"findings": []any{first, second}})
	findings, dropped, err := decodeCommunicationFindings(string(raw), "医生：保证治好", []string{"r1", "r2"})
	if err != nil {
		t.Fatalf("all-discarded must not return structural error: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %d, want 0", len(findings))
	}
	if len(dropped) != 2 {
		t.Fatalf("dropped = %d, want 2", len(dropped))
	}
}

// 压缩引用：quote 含省略号时按省略号切成多段，逐段命中且顺序一致才算合格。
func TestCompressedQuoteMatching(t *testing.T) {
	transcript := "咨询师：保妥适是结晶工艺，但是呢，它存在一个问题，就是在新冠疫情以后，其实我们每个人受这个病毒的打击。所以保妥适渐渐地就没有它的优势了。福曼就是基本上打了个寂寞。"
	tests := []struct {
		name  string
		quote string
		want  bool
	}{
		{"ellipsis segments in order", "保妥适是结晶工艺……所以保妥适渐渐地就没有它的优势了。", true},
		{"ascii ellipsis segments in order", "保妥适是结晶工艺...所以保妥适渐渐地就没有它的优势了。", true},
		{"single ellipsis char", "保妥适是结晶工艺…所以保妥适渐渐地就没有它的优势了。", true},
		{"segments reversed", "所以保妥适渐渐地就没有它的优势了。……保妥适是结晶工艺", false},
		{"two segments in order", "保妥适是结晶工艺……福曼就是基本上打了个寂寞", true},
		{"second segment missing a word", "保妥适是结晶工艺……福曼基本上打了寂寞", false},
		{"invented segment", "保妥适是结晶工艺……产品完全无效", false},
		{"exact quote", "保妥适是结晶工艺", true},
		{"invented quote", "保妥适没有结晶工艺", false},
		{"punctuation only", "……", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := quoteMatchesTranscript(transcript, tt.quote); got != tt.want {
				t.Fatalf("quoteMatchesTranscript(%q) = %v, want %v", tt.quote, got, tt.want)
			}
		})
	}
}

// 规范化：空白、全半角标点差异不构成“非逐字”。
func TestQuoteNormalization(t *testing.T) {
	transcript := "咨询师：保妥适是结晶工艺，但是呢，它存在一个问题。所以保妥适渐渐地就没有它的优势了。"
	quotes := []string{
		"保妥适是结晶工艺，但是呢，它存在一个问题。",
		"保妥适是结晶工艺， 但是呢，它存在一个问题。",  // 多一个空格
		"保妥适是结晶工艺,但是呢,它存在一个问题",    // 半角逗号、无标点
		"保妥适是结晶工艺，\n但是呢，它存在一个问题。", // 换行
		"保妥适是结晶工艺，但是呢，它存在一 个问题。",  // 词间空格
	}
	for _, quote := range quotes {
		if !quoteMatchesTranscript(transcript, quote) {
			t.Fatalf("normalized quote should match: %q", quote)
		}
	}
	if quoteMatchesTranscript(transcript, "保妥适是结晶工艺，但是它有一个问题。") {
		t.Fatal("word-substituted quote must not match")
	}
}

// 单条丢弃、其余保留，dropped 记录 index / rule_code / 原因 / quote 前 80 字。
func TestDroppedFindingRecords(t *testing.T) {
	transcript := "医生：保证治好。咨询师：保妥适是结晶工艺，但是呢，它存在一个问题。"
	longQuote := "保妥适是结晶工艺"
	for i := 0; i < 12; i++ {
		longQuote += "，但是呢，它存在一个问题"
	}
	valid := validCandidate()
	bad := validCandidate()
	bad["rule_code"] = "r2"
	bad["source_rule_codes"] = []any{"r2"}
	bad["evidence"] = []any{map[string]any{"quote": "不存在的话术", "speaker": "医生", "segment_index": nil, "start_second": nil, "end_second": nil}}
	long := validCandidate()
	long["rule_code"] = "r3"
	long["source_rule_codes"] = []any{"r3"}
	long["evidence"] = []any{map[string]any{"quote": longQuote, "speaker": "医生", "segment_index": nil, "start_second": nil, "end_second": nil}}
	raw, _ := json.Marshal(map[string]any{"findings": []any{valid, bad, long}})
	findings, dropped, err := decodeCommunicationFindings(string(raw), transcript, []string{"r1", "r2", "r3"})
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %d, want 1", len(findings))
	}
	if len(dropped) != 2 {
		t.Fatalf("dropped = %d, want 2", len(dropped))
	}
	if dropped[0].Index != 1 || dropped[0].RuleCode != "r2" {
		t.Fatalf("dropped[0] = %+v, want index=1 rule=r2", dropped[0])
	}
	if dropped[0].Reason != "finding[1].evidence.quote violates contract" {
		t.Fatalf("dropped[0].reason = %q", dropped[0].Reason)
	}
	if dropped[0].Quote != "不存在的话术" {
		t.Fatalf("dropped[0].quote = %q, want failing quote", dropped[0].Quote)
	}
	if dropped[1].Index != 2 {
		t.Fatalf("dropped[1].index = %d, want 2", dropped[1].Index)
	}
	if runes := []rune(dropped[1].Quote); len(runes) != droppedQuotePreviewRunes {
		t.Fatalf("dropped[1].quote preview = %d runes, want %d", len(runes), droppedQuotePreviewRunes)
	}
}

// Replay results are external artifacts, never embedded responses masquerading
// as model judgment tests. This opt-in test validates the real model outputs.
func TestGatewayReplayContract(t *testing.T) {
	dir := os.Getenv("COMPLIANCE_REPLAY_DIR")
	if dir == "" {
		t.Skip("set COMPLIANCE_REPLAY_DIR to validate actual gateway responses")
	}
	var summary struct {
		Rules   []string `json:"rules"`
		Results []struct {
			Sample string `json:"sample"`
			Input  string `json:"input"`
		} `json:"results"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(b, &summary); err != nil {
		t.Fatal(err)
	}
	for _, sample := range summary.Results {
		t.Run(sample.Sample, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join(dir, sample.Sample+".json"))
			if err != nil {
				t.Fatal(err)
			}
			var response struct {
				Content string `json:"content"`
			}
			if err = json.Unmarshal(b, &response); err != nil {
				t.Fatal(err)
			}
			if _, _, err = decodeCommunicationFindings(response.Content, sample.Input, summary.Rules); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRuntimeParserKeepsConsultantLegacyCompatibility(t *testing.T) {
	legacy := `{"findings":[{"rule_code":"legacy.rule","summary":"旧格式","evidence":[{"quote":"原话"}]}]}`
	if _, _, err := parseFindingsForRuntime(legacy, "原话", []string{"legacy.rule"}, "legacy"); err != nil {
		t.Fatalf("consultant legacy result rejected: %v", err)
	}
	// 现代契约下旧格式 finding 缺字段：不再整体报错，而是被单条丢弃，
	// findings 为空 + dropped 记录该条（服务层按“全部丢弃”整体失败）。
	findings, dropped, err := parseFindingsForRuntime(legacy, "原话", []string{"legacy.rule"}, "risk_candidate_v1")
	if err != nil {
		t.Fatalf("doctor legacy result should be dropped, not error: %v", err)
	}
	if len(findings) != 0 || len(dropped) != 1 {
		t.Fatalf("doctor legacy result: findings=%d dropped=%d, want 0/1", len(findings), len(dropped))
	}
}

func TestDetectCommunicationOutputContract(t *testing.T) {
	legacy := []byte(`{"type":"object","properties":{"findings":{"type":"array","items":{"required":["rule_code"]}}}}`)
	modern := []byte(`{"type":"object","properties":{"findings":{"type":"array","items":{"required":["rule_code","source_rule_codes"]}}}}`)
	if got, err := detectCommunicationOutputContract(legacy); err != nil || got != "legacy" {
		t.Fatalf("legacy contract = %q, err=%v", got, err)
	}
	if got, err := detectCommunicationOutputContract(modern); err != nil || got != "risk_candidate_v1" {
		t.Fatalf("modern contract = %q, err=%v", got, err)
	}
	if _, err := detectCommunicationOutputContract([]byte(`{"type":"object"}`)); err == nil {
		t.Fatal("expected malformed findings schema rejection")
	}
}

func TestSelectCommunicationOutputSchema(t *testing.T) {
	global := []byte(`{"global":true}`)
	custom := []byte(`{"custom":true}`)
	if got := selectCommunicationOutputSchema(global, custom); string(got) != string(custom) {
		t.Fatalf("custom schema did not override global: %s", got)
	}
	if got := selectCommunicationOutputSchema(global, nil); string(got) != string(global) {
		t.Fatalf("global schema not retained: %s", got)
	}
}

// TestQuoteNormalizationPreservesNegationSemantics 评审要求：
// 标点会影响语义，规范化不能把“不，要手术”变成“不要手术”。
func TestQuoteNormalizationPreservesNegationSemantics(t *testing.T) {
	transcript := "不，要手术。可以，不。全飞秒，效果很好。"
	normalized := normalizeQuoteText(transcript)
	if strings.Contains(normalized, "不要手术") {
		t.Fatalf("否定语义被破坏：规范化后 %q 误含 %q", normalized, "不要手术")
	}
	if strings.Contains(normalized, "可以不") {
		t.Fatalf("否定语义被破坏：规范化后 %q 误含 %q", normalized, "可以不")
	}
	if !strings.Contains(normalized, "不,要手术") {
		t.Fatalf("标点应保留：%q 应含 %q", normalized, "不,要手术")
	}
	if !strings.Contains(normalized, "全飞秒,效果很好") {
		t.Fatalf("标点应保留：%q 应含 %q", normalized, "全飞秒,效果很好")
	}
}

func TestQuoteMatchesTranscriptNegationBoundary(t *testing.T) {
	transcript := "不，要手术"
	if quoteMatchesTranscript(transcript, "不要手术") {
		t.Fatalf("“不要手术”不应命中“不，要手术”")
	}
	if !quoteMatchesTranscript(transcript, "不，要手术") {
		t.Fatalf("原文引用应命中")
	}
	if quoteMatchesTranscript("可以，不", "可以不") {
		t.Fatalf("“可以不”不应命中“可以，不”")
	}
}

func TestQuoteMatchesTranscriptWhitespaceAndWidth(t *testing.T) {
	transcript := "全飞秒，效果很好。"
	if !quoteMatchesTranscript(transcript, "全飞秒,效果很好") {
		t.Fatalf("半角逗号应与全角逗号一致")
	}
	if !quoteMatchesTranscript(transcript, "全飞秒， 效果很好") {
		t.Fatalf("多余空白应被容忍")
	}
	if !quoteMatchesTranscript("Yes.No", "Yes. No") {
		t.Fatalf("英文句点+空白应被容忍")
	}
	if quoteMatchesTranscript("Yes.No", "YesNo") {
		t.Fatalf("删除句点后不应命中")
	}
}

func TestQuoteMatchesTranscriptEllipsisCompression(t *testing.T) {
	transcript := "保妥适是结晶工艺。但是存在抗药性问题。所以保妥适渐渐地就没有优势了。"
	quote := "保妥适是结晶工艺。……所以保妥适渐渐地就没有优势了。"
	if !quoteMatchesTranscript(transcript, quote) {
		t.Fatalf("省略号压缩引用（两段均逐字）应命中")
	}
	quoteBad := "保妥适是结晶工艺。……保妥适没有优势了。"
	if quoteMatchesTranscript(transcript, quoteBad) {
		t.Fatalf("压缩段内改写（渐渐地就）不应命中")
	}
}
