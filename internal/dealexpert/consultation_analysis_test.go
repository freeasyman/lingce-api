package dealexpert

import (
	"context"
	"testing"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// fakeConsultationLLM 记录实际发出的模型请求，用于断言成本归因元数据。
type fakeConsultationLLM struct {
	requests []llmgateway.TextInferenceRequest
}

func (f *fakeConsultationLLM) TextInference(_ context.Context, req llmgateway.TextInferenceRequest) (*llmgateway.TextInferenceResponse, error) {
	f.requests = append(f.requests, req)
	return &llmgateway.TextInferenceResponse{Content: "{}"}, nil
}

func TestInferConsultationAnalysisCarriesBillingMetadata(t *testing.T) {
	fake := &fakeConsultationLLM{}
	gen := &ConsultationAnalysisGenerator{llm: fake}
	cfg := consultationModelConfig{
		functionType: AnalysisFunctionType,
		provider:     "test-provider",
		modelCode:    "test-model",
	}

	if _, err := gen.inferConsultationAnalysis(context.Background(), 7, 42, cfg, "system", "user"); err != nil {
		t.Fatalf("inferConsultationAnalysis: %v", err)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("expected 1 model request, got %d", len(fake.requests))
	}

	req := fake.requests[0]
	if req.TenantID != 7 || req.FunctionType != AnalysisFunctionType || req.Provider != "test-provider" || req.ModelCode != "test-model" {
		t.Fatalf("unexpected request identity: %+v", req)
	}
	if req.Billing == nil {
		t.Fatal("expected billing metadata on consultation analysis request")
	}
	b := req.Billing
	if b.BusinessDomain != "deal_expert" {
		t.Errorf("business_domain = %q, want %q", b.BusinessDomain, "deal_expert")
	}
	if b.BillingSubject != "deal_expert_analysis" {
		t.Errorf("billing_subject = %q, want %q", b.BillingSubject, "deal_expert_analysis")
	}
	if b.BillingSubject != req.FunctionType {
		t.Errorf("billing_subject = %q, want same as function_type %q", b.BillingSubject, req.FunctionType)
	}
	if b.BusinessObjectType != "recording" || b.BusinessObjectID != 42 {
		t.Errorf("business object = %q/%d, want recording/42", b.BusinessObjectType, b.BusinessObjectID)
	}
	if b.RecordingID != 42 {
		t.Errorf("recording_id = %d, want 42", b.RecordingID)
	}
	if b.BillingScene != "consultant" {
		t.Errorf("billing_scene = %q, want %q", b.BillingScene, "consultant")
	}
	if b.CostLayer != "product" {
		t.Errorf("cost_layer = %q, want %q", b.CostLayer, "product")
	}
}

// 旧分析 JSON 没有 golden_quotes 字段时必须继续通过校验（向后兼容）；
// 新分析带 golden_quotes 字段时也不改变原有必填字段规则。
func TestValidateAcceptsAnalysisWithAndWithoutGoldenQuotes(t *testing.T) {
	gen := &ConsultationAnalysisGenerator{}
	legacy := map[string]any{"headline": "旧分析", "deal_status": "已成交"}
	if err := gen.validate(legacy); err != nil {
		t.Fatalf("legacy analysis without golden_quotes: %v", err)
	}
	withQuotes := map[string]any{
		"headline":    "新分析",
		"deal_status": "意向明确未成交",
		"golden_quotes": []any{
			map[string]any{
				"topic":           "术中配合",
				"summary":         "用生活化指令替代术语",
				"content_angle":   "把“别动”讲成上课发呆",
				"patient_concern": "怕自己配合不好",
				"stage":           "建立信任",
				"viral_potential": "高",
				"key_quotes": []any{
					map[string]any{"text": "就像上课发呆一样", "speaker": "咨询师", "time": "00:01:50"},
				},
			},
		},
	}
	if err := gen.validate(withQuotes); err != nil {
		t.Fatalf("new analysis with golden_quotes: %v", err)
	}
}
