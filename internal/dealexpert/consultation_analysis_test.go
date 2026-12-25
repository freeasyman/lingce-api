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
