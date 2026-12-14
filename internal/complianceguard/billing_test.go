package complianceguard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// fakeComplianceBilling 是计费层的内存替身：记录 gate/扣量入参，并按幂等键去重，
// 让单测可以在不依赖 PostgreSQL 与计费事务的情况下验证调用契约。
type fakeComplianceBilling struct {
	mu sync.Mutex

	gateDecision billing.GateDecision
	gateErr      error
	deductErr    error

	gateCalls int
	gateReqs  []billing.GateRequest
	deducts   []billing.DeductInput
	charged   map[string]int
}

func newFakeComplianceBilling() *fakeComplianceBilling {
	return &fakeComplianceBilling{charged: make(map[string]int)}
}

func (f *fakeComplianceBilling) Deduct(_ context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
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

func (f *fakeComplianceBilling) CheckGate(_ context.Context, req billing.GateRequest) (billing.GateDecision, error) {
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

func (f *fakeComplianceBilling) deductCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deducts)
}

func (f *fakeComplianceBilling) chargedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.charged[key]
}

func newComplianceTestService(bill billingService) *Service {
	return &Service{billing: bill}
}

func TestCommunicationCheckDeductionInputUsesPerson(t *testing.T) {
	input, ok := communicationCheckDeductionInput(7, "run-1")
	if !ok {
		t.Fatal("expected deduction input for known run")
	}
	if input.TenantID != 7 || input.ProductCode != complianceBillingProductCode {
		t.Fatalf("unexpected tenant/product: %#v", input)
	}
	if len(input.Items) != 1 || input.Items[0].Unit != billing.UnitPerson || input.Items[0].Amount != 1 {
		t.Fatalf("unexpected items: %#v", input.Items)
	}
	if input.IdempotencyKey != "compliance:run:run-1:check" {
		t.Fatalf("idempotency key = %q", input.IdempotencyKey)
	}
	if _, ok := communicationCheckDeductionInput(7, "  "); ok {
		t.Fatal("empty run id should skip deduction")
	}
}

func TestEnsureCommunicationQuota(t *testing.T) {
	t.Run("insufficient entitlement blocks check with quota error", func(t *testing.T) {
		fake := newFakeComplianceBilling()
		fake.gateDecision = billing.GateDecision{
			State:  billing.GateRejected,
			Reason: billing.GateReasonInsufficient,
			Insufficient: &billing.GateInsufficient{
				Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1,
			},
		}
		svc := newComplianceTestService(fake)

		err := svc.ensureCommunicationQuota(context.Background(), 7)
		if !errors.Is(err, ErrComplianceQuotaExhausted) {
			t.Fatalf("expected ErrComplianceQuotaExhausted, got %v", err)
		}
		var insufficient *billing.InsufficientEntitlementError
		if !errors.As(err, &insufficient) || insufficient.Unit != billing.UnitPerson {
			t.Fatalf("quota error should carry insufficient details, got %#v", err)
		}
		if fake.deductCount() != 0 {
			t.Fatalf("precheck must not deduct, got %d deduct calls", fake.deductCount())
		}
		if len(fake.gateReqs) != 1 || fake.gateReqs[0].ActionCode != "compliance.check" {
			t.Fatalf("unexpected gate request: %+v", fake.gateReqs)
		}
		if len(fake.gateReqs[0].Items) != 0 {
			t.Fatalf("per-action gate must not pass items: %+v", fake.gateReqs[0].Items)
		}
	})

	t.Run("paused and expired are propagated", func(t *testing.T) {
		for _, tc := range []struct {
			reason billing.GateRejectReason
			want   error
		}{
			{billing.GateReasonPaused, billing.ErrSubscriptionPaused},
			{billing.GateReasonExpired, billing.ErrSubscriptionExpired},
			{billing.GateReasonNotOpened, billing.ErrProductNotOpened},
		} {
			fake := newFakeComplianceBilling()
			fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}
			svc := newComplianceTestService(fake)
			if err := svc.ensureCommunicationQuota(context.Background(), 7); !errors.Is(err, tc.want) {
				t.Fatalf("%s: error = %v, want %v", tc.reason, err, tc.want)
			}
		}
	})

	t.Run("invalid gate request fails closed", func(t *testing.T) {
		fake := newFakeComplianceBilling()
		fake.gateErr = errors.New("未登记的动作")
		svc := newComplianceTestService(fake)
		if err := svc.ensureCommunicationQuota(context.Background(), 7); err == nil {
			t.Fatal("invalid gate request must not fail open")
		}
	})

	t.Run("billing not wired passes", func(t *testing.T) {
		svc := newComplianceTestService(nil)
		if err := svc.ensureCommunicationQuota(context.Background(), 7); err != nil {
			t.Fatalf("missing billing must pass, got %v", err)
		}
	})
}

func TestChargeCommunicationCheckDeductsOnce(t *testing.T) {
	fake := newFakeComplianceBilling()
	svc := newComplianceTestService(fake)

	svc.chargeCommunicationCheck(context.Background(), 7, "run-1")
	// 重复触发（worker 重试/重复回调）应命中幂等键，只扣一次。
	svc.chargeCommunicationCheck(context.Background(), 7, "run-1")

	if fake.deductCount() != 2 {
		t.Fatalf("deduct calls = %d, want 2 attempts", fake.deductCount())
	}
	if got := fake.chargedCount("compliance:run:run-1:check"); got != 1 {
		t.Fatalf("successful deductions = %d, want 1 (idempotent)", got)
	}
	input := fake.deducts[0]
	if input.TenantID != 7 || input.ProductCode != complianceBillingProductCode {
		t.Fatalf("unexpected tenant/product: %#v", input)
	}
	if len(input.Items) != 1 || input.Items[0].Unit != billing.UnitPerson || input.Items[0].Amount != 1 {
		t.Fatalf("unexpected deduction items: %#v", input.Items)
	}
}

func TestChargeCommunicationCheckSkipsMissingRunID(t *testing.T) {
	fake := newFakeComplianceBilling()
	svc := newComplianceTestService(fake)

	svc.chargeCommunicationCheck(context.Background(), 7, "  ")
	if fake.deductCount() != 0 {
		t.Fatalf("missing run id should skip deduction, got %d", fake.deductCount())
	}
}

func TestChargeCommunicationCheckFailureDoesNotPanic(t *testing.T) {
	fake := newFakeComplianceBilling()
	fake.deductErr = errors.New("billing transaction failed")
	svc := newComplianceTestService(fake)

	// 扣量失败只告警，不返回错误、不影响已经落库的检查结果。
	svc.chargeCommunicationCheck(context.Background(), 7, "run-1")
	if fake.deductCount() != 1 {
		t.Fatalf("deduct attempts = %d, want 1", fake.deductCount())
	}
}

func TestWriteComplianceQuotaExhausted(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeComplianceQuotaExhausted(recorder, &complianceQuotaExhaustedError{
		insufficient: &billing.InsufficientEntitlementError{Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1},
	})

	if recorder.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402", recorder.Code)
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Code != billing.CodeInsufficientEntitlement {
		t.Fatalf("code = %q, want %q", body.Code, billing.CodeInsufficientEntitlement)
	}
	if body.Message != billing.MessageInsufficientEntitlement {
		t.Fatalf("message = %q", body.Message)
	}
}

func TestUseBillingHandlesNil(t *testing.T) {
	(*Service)(nil).UseBilling(nil)
	if got := wrapBillingService(nil); got != nil {
		t.Fatalf("wrapping nil billing must stay nil, got %#v", got)
	}
}
