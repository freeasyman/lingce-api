package recording

import "testing"

// 新分析 golden_quotes 的推荐结构是 key_quotes[]，但读取侧同时接受把
// text/speaker/time 直接放在元素上的扁平形状，避免契约微调时静默丢候选。
func TestDeriveGoldenQuoteCandidatesSupportsFlatGoldenQuoteItems(t *testing.T) {
	seeds := []any{
		map[string]any{
			"text":            "就像上课发呆一样，眼睛保持不动就行",
			"speaker":         "咨询师",
			"time":            "00:01:50",
			"topic":           "术中配合",
			"summary":         "用生活化指令替代术语",
			"stage":           "建立信任",
			"patient_concern": "怕自己配合不好",
		},
	}
	got := deriveGoldenQuoteCandidatesFromSeeds(seeds, "consultant", true)
	if len(got) != 1 {
		t.Fatalf("candidates = %d, want 1 (flat golden_quotes item)", len(got))
	}
	if got[0].ClipText != "就像上课发呆一样，眼睛保持不动就行" || got[0].UseWhen != "建立信任" || got[0].AIComment != "用生活化指令替代术语" {
		t.Fatalf("unexpected candidate: %+v", got[0])
	}
	if got[0].Dimension != "golden_quote·1" || got[0].RoleCode != "consultant" {
		t.Fatalf("unexpected candidate identity: %+v", got[0])
	}
	// 候选只能落 pending，不能自动入库。
	if got[0].Status != "pending" || got[0].Source != "auto_v2" {
		t.Fatalf("candidate status/source = %q/%q, want pending/auto_v2", got[0].Status, got[0].Source)
	}
}
