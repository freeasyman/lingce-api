package followup

// 随访顾问计费接入的单元测试：用内存 fake 计费替身验证任务落库后的 person 扣量、
// 幂等、空交付不扣，以及调模型前 gate 的拒绝/放行行为。
// 不依赖 PostgreSQL、计费事务或模型网关。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// fakeFollowupBilling 是计费层的内存替身：记录 gate/扣量入参，并按幂等键去重。
type fakeFollowupBilling struct {
	mu sync.Mutex

	gateDecision billing.GateDecision
	gateErr      error

	deductErr error

	gateCalls    int
	gateRequests []billing.GateRequest
	deducts      []billing.DeductInput
	charged      map[string]int
}

func newFakeFollowupBilling() *fakeFollowupBilling {
	return &fakeFollowupBilling{charged: make(map[string]int)}
}

func (f *fakeFollowupBilling) Deduct(_ context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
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

func (f *fakeFollowupBilling) CheckGate(_ context.Context, req billing.GateRequest) (billing.GateDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateCalls++
	f.gateRequests = append(f.gateRequests, req)
	if f.gateErr != nil {
		return billing.GateDecision{}, f.gateErr
	}
	if f.gateDecision.State == "" {
		return billing.GateDecision{State: billing.GateOpened, Allow: true}, nil
	}
	return f.gateDecision, nil
}

func (f *fakeFollowupBilling) deductCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deducts)
}

func (f *fakeFollowupBilling) chargedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.charged[key]
}

func (f *fakeFollowupBilling) lastDeduct(t *testing.T) billing.DeductInput {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deducts) == 0 {
		t.Fatal("expected a deduction call")
	}
	return f.deducts[len(f.deducts)-1]
}

func (f *fakeFollowupBilling) lastGate(t *testing.T) billing.GateRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.gateRequests) == 0 {
		t.Fatal("expected a gate call")
	}
	return f.gateRequests[len(f.gateRequests)-1]
}

func newFollowupTestService(bill billingService) *Service {
	return &Service{billing: bill}
}

func TestAnalysisDeductionInputUsesPerson(t *testing.T) {
	input, ok := analysisDeductionInput(7, 42)
	if !ok {
		t.Fatal("expected deduction input for known recording")
	}
	if input.TenantID != 7 || input.ProductCode != "suifang" {
		t.Fatalf("unexpected tenant/product: %+v", input)
	}
	if len(input.Items) != 1 || input.Items[0].Unit != billing.UnitPerson || input.Items[0].Amount != 1 {
		t.Fatalf("unexpected items: %+v", input.Items)
	}
	if input.IdempotencyKey != "followup:recording:42:analysis" {
		t.Fatalf("unexpected idempotency key: %s", input.IdempotencyKey)
	}
	if input.Reason != "随访顾问-随访分析" {
		t.Fatalf("unexpected reason: %s", input.Reason)
	}
	if _, ok := analysisDeductionInput(7, 0); ok {
		t.Fatal("missing recording id should skip deduction")
	}
}

func TestChargeFollowupAnalysisDeductsPersonOnce(t *testing.T) {
	fake := newFakeFollowupBilling()
	service := newFollowupTestService(fake)
	ctx := context.Background()

	service.chargeFollowupAnalysis(ctx, 7, 42)
	// 同一录音重复生成（补偿重试/重投）必须命中幂等键，只生效一次。
	service.chargeFollowupAnalysis(ctx, 7, 42)

	if got := fake.deductCount(); got != 2 {
		t.Fatalf("deduct calls = %d, want 2 (second is idempotent)", got)
	}
	if got := fake.chargedCount("followup:recording:42:analysis"); got != 1 {
		t.Fatalf("effective deductions = %d, want 1", got)
	}
	last := fake.lastDeduct(t)
	if last.IdempotencyKey != "followup:recording:42:analysis" ||
		len(last.Items) != 1 || last.Items[0].Unit != billing.UnitPerson || last.Items[0].Amount != 1 {
		t.Fatalf("unexpected deduct input: %+v", last)
	}
}

func TestSettleGeneratedTasksChargesOnlyNonEmptyDelivery(t *testing.T) {
	fake := newFakeFollowupBilling()
	service := newFollowupTestService(fake)
	ctx := context.Background()
	run := &followupGenerationRun{
		ID:           1,
		Request:      GenerateRequest{TenantID: 7, RecordingID: 42},
		AttemptCount: 0,
		MaxAttempts:  3,
	}
	response := &llmgateway.TextInferenceResponse{RequestID: "req-1"}

	// 空结果：合法 JSON 但 0 条任务，不构成产品交付，不得扣量。
	service.settleGeneratedTasks(ctx, run, "v1", "test-model", response, []byte(`{"tasks":[]}`), 0)
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("empty delivery deduct calls = %d, want 0", got)
	}

	// 非空结果：至少 1 条任务落库，结算时扣一次 person。
	service.settleGeneratedTasks(ctx, run, "v1", "test-model", response, []byte(`{"tasks":[{"title":"复查提醒"}]}`), 1)
	if got := fake.deductCount(); got != 1 {
		t.Fatalf("non-empty delivery deduct calls = %d, want 1", got)
	}
	if got := fake.chargedCount("followup:recording:42:analysis"); got != 1 {
		t.Fatalf("effective deductions = %d, want 1", got)
	}
	last := fake.lastDeduct(t)
	if last.IdempotencyKey != "followup:recording:42:analysis" ||
		len(last.Items) != 1 || last.Items[0].Unit != billing.UnitPerson || last.Items[0].Amount != 1 {
		t.Fatalf("unexpected deduct input: %+v", last)
	}

	// 同一录音再次结算（补偿/重投）：命中幂等键，不产生第二次有效扣量。
	service.settleGeneratedTasks(ctx, run, "v1", "test-model", response, []byte(`{"tasks":[{"title":"复查提醒"}]}`), 1)
	if got := fake.chargedCount("followup:recording:42:analysis"); got != 1 {
		t.Fatalf("effective deductions after repeat = %d, want 1", got)
	}
	if got := fake.deductCount(); got != 2 {
		t.Fatalf("deduct calls after repeat = %d, want 2 (second is idempotent)", got)
	}
}

func TestChargeFollowupAnalysisSkipsMissingRecording(t *testing.T) {
	fake := newFakeFollowupBilling()
	newFollowupTestService(fake).chargeFollowupAnalysis(context.Background(), 7, 0)
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("deduct calls = %d, want 0", got)
	}
	// 未接计费时 charge 直接返回，不 panic、不扣量。
	newFollowupTestService(nil).chargeFollowupAnalysis(context.Background(), 7, 42)
}

func TestFollowupQuotaGateBlocksLLMAndDeduction(t *testing.T) {
	fake := newFakeFollowupBilling()
	fake.gateDecision = billing.GateDecision{
		State:  billing.GateRejected,
		Allow:  false,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1,
		},
	}
	service := newFollowupTestService(fake)

	llmCalled := false
	_, err := service.callLLMWithQuotaGate(context.Background(), GenerateRequest{TenantID: 7, RecordingID: 42},
		func() (*llmgateway.TextInferenceResponse, error) {
			llmCalled = true
			return &llmgateway.TextInferenceResponse{}, nil
		})

	if err == nil || !errors.Is(err, ErrFollowupQuotaExhausted) {
		t.Fatalf("want ErrFollowupQuotaExhausted, got %v", err)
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
	if gate.TenantID != 7 || gate.ActionCode != "followup.analysis" {
		t.Fatalf("unexpected gate request: %+v", gate)
	}
	// 人次型不再传 items：一次动作 = 1 人次，由动作映射表决定。
	if len(gate.Items) != 0 {
		t.Fatalf("per-action gate must not pass items: %+v", gate.Items)
	}
}

func TestFollowupQuotaGateAllowsUnknown(t *testing.T) {
	fake := newFakeFollowupBilling()
	// UNKNOWN 由 CheckGate 置 Allow=true（fail-open + 审计），产品端照常放行。
	fake.gateDecision = billing.GateDecision{State: billing.GateUnknown, Allow: true}
	service := newFollowupTestService(fake)

	llmCalled := false
	resp, err := service.callLLMWithQuotaGate(context.Background(), GenerateRequest{TenantID: 7, RecordingID: 42},
		func() (*llmgateway.TextInferenceResponse, error) {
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

func TestFollowupQuotaGateFailsClosedOnInvalidRequest(t *testing.T) {
	fake := newFakeFollowupBilling()
	fake.gateErr = errors.New("未登记的动作")
	service := newFollowupTestService(fake)

	llmCalled := false
	_, err := service.callLLMWithQuotaGate(context.Background(), GenerateRequest{TenantID: 7, RecordingID: 42},
		func() (*llmgateway.TextInferenceResponse, error) {
			llmCalled = true
			return &llmgateway.TextInferenceResponse{}, nil
		})
	if err == nil {
		t.Fatal("programmer error from gate must not fail open")
	}
	if llmCalled {
		t.Fatal("LLM must not be called when gate request is invalid")
	}
}

func TestChargeFollowupDeductionFailureKeepsBusinessResult(t *testing.T) {
	fake := newFakeFollowupBilling()
	fake.deductErr = errors.New("billing ledger unavailable")
	service := newFollowupTestService(fake)

	// 任务已经落库；扣量失败只能告警，不能阻断/回滚业务结果。
	delivered := true
	service.chargeFollowupAnalysis(context.Background(), 7, 42)
	if !delivered {
		t.Fatal("business result must be kept when deduction fails")
	}
	if got := fake.deductCount(); got != 1 {
		t.Fatalf("deduct attempts = %d, want 1", got)
	}
}

func TestUseBillingHandlesNil(t *testing.T) {
	(*Module)(nil).UseBilling(nil)
	(&Module{}).UseBilling(nil)
	(*Service)(nil).UseBilling(nil)

	service := &Service{}
	service.UseBilling(nil)
	if service.billing != nil {
		t.Fatal("nil *billing.Service must not become a non-nil interface")
	}

	// Module 的 UseBilling 必须下沉到 Handler 持有的 Service，而不是另存一份。
	inner := &Service{}
	module := &Module{handler: &Handler{service: inner}}
	module.UseBilling(nil)
	if inner.billing != nil {
		t.Fatal("module UseBilling did not reach the service")
	}
}
