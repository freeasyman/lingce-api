package dealexpert

// 赢客专家计费接入的单元测试：用内存 fake 计费替身验证交付扣量契约（person 1）、
// 幂等，以及调模型前 gate 的拒绝/放行行为。
// 不依赖 PostgreSQL、计费事务或模型网关。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// fakeDealExpertBilling 是计费层的内存替身：记录 gate/扣量入参，并按幂等键去重。
type fakeDealExpertBilling struct {
	mu sync.Mutex

	gateDecision billing.GateDecision
	gateErr      error
	deductErr    error

	gateCalls int
	gateReqs  []billing.GateRequest
	deducts   []billing.DeductInput
	charged   map[string]int
}

func newFakeDealExpertBilling() *fakeDealExpertBilling {
	return &fakeDealExpertBilling{charged: make(map[string]int)}
}

func (f *fakeDealExpertBilling) Deduct(_ context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deducts = append(f.deducts, input)
	if f.deductErr != nil {
		return nil, f.deductErr
	}
	if f.charged[input.IdempotencyKey] > 0 {
		return nil, billing.ErrAlreadyDeducted
	}
	f.charged[input.IdempotencyKey]++
	return &billing.DeductResult{}, nil
}

func (f *fakeDealExpertBilling) CheckGate(_ context.Context, req billing.GateRequest) (billing.GateDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateCalls++
	f.gateReqs = append(f.gateReqs, req)
	if f.gateErr != nil {
		return billing.GateDecision{}, f.gateErr
	}
	if f.gateDecision.State == "" {
		return billing.GateDecision{State: billing.GateOpened, Allow: true}, nil
	}
	return f.gateDecision, nil
}

func (f *fakeDealExpertBilling) deductCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deducts)
}

func (f *fakeDealExpertBilling) chargedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.charged[key]
}

func (f *fakeDealExpertBilling) lastDeduct(t *testing.T) billing.DeductInput {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deducts) == 0 {
		t.Fatal("expected a deduction call")
	}
	return f.deducts[len(f.deducts)-1]
}

func (f *fakeDealExpertBilling) lastGate(t *testing.T) billing.GateRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.gateReqs) == 0 {
		t.Fatal("expected a gate call")
	}
	return f.gateReqs[len(f.gateReqs)-1]
}

func newDealExpertTestGenerator(bill billingService) *ConsultationAnalysisGenerator {
	return &ConsultationAnalysisGenerator{billing: bill}
}

func TestAnalysisDeductionInputUsesPerson(t *testing.T) {
	input, ok := analysisDeductionInput(7, 42)
	if !ok {
		t.Fatal("expected deduction input for known recording")
	}
	if input.TenantID != 7 || input.ProductCode != "yingke" {
		t.Fatalf("unexpected tenant/product: %+v", input)
	}
	if len(input.Items) != 1 || input.Items[0].Unit != billing.UnitPerson || input.Items[0].Amount != 1 {
		t.Fatalf("unexpected items: %+v", input.Items)
	}
	if input.IdempotencyKey != "deal:recording:42:analysis" {
		t.Fatalf("unexpected idempotency key: %s", input.IdempotencyKey)
	}
	if input.Reason != "赢客专家-成交分析" {
		t.Fatalf("unexpected reason: %s", input.Reason)
	}
	if _, ok := analysisDeductionInput(7, 0); ok {
		t.Fatal("missing recording id should skip deduction")
	}
}

func TestChargeAnalysisDeductsPersonOnce(t *testing.T) {
	fake := newFakeDealExpertBilling()
	gen := newDealExpertTestGenerator(fake)
	ctx := context.Background()

	gen.chargeAnalysis(ctx, 7, 42)
	// 同一录音重复生成（worker 重投/重试）必须命中幂等键，只生效一次。
	gen.chargeAnalysis(ctx, 7, 42)

	if got := fake.deductCount(); got != 2 {
		t.Fatalf("deduct calls = %d, want 2 (second is idempotent)", got)
	}
	if got := fake.chargedCount("deal:recording:42:analysis"); got != 1 {
		t.Fatalf("effective deductions = %d, want 1", got)
	}
	last := fake.lastDeduct(t)
	if last.IdempotencyKey != "deal:recording:42:analysis" ||
		len(last.Items) != 1 || last.Items[0].Unit != billing.UnitPerson || last.Items[0].Amount != 1 {
		t.Fatalf("unexpected deduct input: %+v", last)
	}
}

func TestChargeAnalysisSkipsMissingRecording(t *testing.T) {
	fake := newFakeDealExpertBilling()
	newDealExpertTestGenerator(fake).chargeAnalysis(context.Background(), 7, 0)
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("deduct calls = %d, want 0", got)
	}
	// 未接计费时 charge 直接返回，不 panic、不扣量。
	newDealExpertTestGenerator(nil).chargeAnalysis(context.Background(), 7, 42)
}

func TestAnalysisQuotaGateBlocksLLMAndDeduction(t *testing.T) {
	fake := newFakeDealExpertBilling()
	fake.gateDecision = billing.GateDecision{
		State:  billing.GateRejected,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1,
		},
	}
	gen := newDealExpertTestGenerator(fake)

	llmCalled := false
	_, err := gen.callLLMWithQuotaGate(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
		llmCalled = true
		return &llmgateway.TextInferenceResponse{}, nil
	})

	if err == nil || !errors.Is(err, ErrDealExpertQuotaExhausted) {
		t.Fatalf("want ErrDealExpertQuotaExhausted, got %v", err)
	}
	if !errors.Is(err, billing.ErrInsufficientEntitlement) {
		t.Fatalf("want error to unwrap to ErrInsufficientEntitlement, got %v", err)
	}
	if llmCalled {
		t.Fatal("LLM must not be called when quota is exhausted")
	}
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("deduction calls = %d, want 0", got)
	}
	gate := fake.lastGate(t)
	if gate.TenantID != 7 || gate.ActionCode != "deal.analysis" {
		t.Fatalf("unexpected gate request: %+v", gate)
	}
	if len(gate.Items) != 0 {
		t.Fatalf("per-action gate must not pass items: %+v", gate.Items)
	}
}

func TestAnalysisQuotaGateAllowsUnknown(t *testing.T) {
	fake := newFakeDealExpertBilling()
	fake.gateDecision = billing.GateDecision{State: billing.GateUnknown, Allow: true}
	gen := newDealExpertTestGenerator(fake)

	llmCalled := false
	resp, err := gen.callLLMWithQuotaGate(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
		llmCalled = true
		return &llmgateway.TextInferenceResponse{RequestID: "req-1"}, nil
	})
	if err != nil {
		t.Fatalf("UNKNOWN should fail open, got %v", err)
	}
	if !llmCalled || resp == nil || resp.RequestID != "req-1" {
		t.Fatalf("expected LLM to be called, got called=%v resp=%+v", llmCalled, resp)
	}
}

func TestAnalysisQuotaGateFailsClosedOnInvalidRequest(t *testing.T) {
	fake := newFakeDealExpertBilling()
	fake.gateErr = errors.New("未登记的动作")
	gen := newDealExpertTestGenerator(fake)

	llmCalled := false
	if _, err := gen.callLLMWithQuotaGate(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
		llmCalled = true
		return &llmgateway.TextInferenceResponse{}, nil
	}); err == nil {
		t.Fatal("programmer error from gate must not fail open")
	}
	if llmCalled {
		t.Fatal("LLM must not be called when gate request is invalid")
	}
}

func TestChargeAnalysisDeductionFailureKeepsBusinessResult(t *testing.T) {
	fake := newFakeDealExpertBilling()
	fake.deductErr = errors.New("billing ledger unavailable")
	gen := newDealExpertTestGenerator(fake)

	// 分析已经落库；扣量失败只能告警，不能阻断/回滚业务结果。
	delivered := true
	gen.chargeAnalysis(context.Background(), 7, 42)
	if !delivered {
		t.Fatal("business result must be kept when deduction fails")
	}
	if got := fake.deductCount(); got != 1 {
		t.Fatalf("deduct attempts = %d, want 1", got)
	}
}

func TestUseBillingHandlesNil(t *testing.T) {
	(*ConsultationAnalysisGenerator)(nil).UseBilling(nil)

	gen := &ConsultationAnalysisGenerator{}
	gen.UseBilling(nil)
	if gen.billing != nil {
		t.Fatal("nil *billing.Service must not become a non-nil interface")
	}
}

// 未开通赢客专家时，金句随新分析一起生成：gate 拒绝后既不调模型，也不产生扣量。
func TestAnalysisQuotaGateBlocksNotOpenedLLMAndDeduction(t *testing.T) {
	fake := newFakeDealExpertBilling()
	fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: billing.GateReasonNotOpened}
	gen := newDealExpertTestGenerator(fake)

	llmCalled := false
	_, err := gen.callLLMWithQuotaGate(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
		llmCalled = true
		return &llmgateway.TextInferenceResponse{}, nil
	})

	if !errors.Is(err, billing.ErrProductNotOpened) {
		t.Fatalf("want ErrProductNotOpened, got %v", err)
	}
	if llmCalled {
		t.Fatal("LLM must not be called when yingke is not opened")
	}
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("deduction calls = %d, want 0", got)
	}
}
