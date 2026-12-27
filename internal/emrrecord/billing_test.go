package emrrecord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeBilling 是 billingService 的内存实现：记录每次扣量与 gate 的入参，
// 让扣量口径（unit/amount/idempotency key）可以直接断言，不依赖数据库。
type fakeBilling struct {
	deductions []billing.DeductInput
	gateCalls  int
	gateReq    billing.GateRequest
	gateResp   billing.GateDecision
	gateErr    error
	deductErr  error

	deductedKeys    map[string]struct{}
	isDeductedErr   error
	isDeductedCalls int
}

func (f *fakeBilling) Deduct(_ context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
	f.deductions = append(f.deductions, input)
	if f.deductErr != nil {
		return nil, f.deductErr
	}
	return &billing.DeductResult{}, nil
}

func (f *fakeBilling) CheckGate(_ context.Context, req billing.GateRequest) (billing.GateDecision, error) {
	f.gateCalls++
	f.gateReq = req
	if f.gateErr != nil {
		return billing.GateDecision{}, f.gateErr
	}
	if f.gateResp.State == "" {
		return billing.GateDecision{State: billing.GateOpened, Allow: true}, nil
	}
	return f.gateResp, nil
}

func (f *fakeBilling) IsDeducted(_ context.Context, _ int64, idempotencyKey string) (bool, error) {
	f.isDeductedCalls++
	if f.isDeductedErr != nil {
		return false, f.isDeductedErr
	}
	_, exists := f.deductedKeys[idempotencyKey]
	return exists, nil
}

func newDraftTestHandler(fake *fakeBilling) *InternalHandler {
	return &InternalHandler{billing: fake}
}

func itemsByUnit(items []billing.DeductItem) map[string]float64 {
	result := make(map[string]float64, len(items))
	for _, item := range items {
		result[item.Unit] = item.Amount
	}
	return result
}

// 草稿生成成功：person 1 人次接诊 + 固定幂等键（切单位不改键）。
func TestDraftGenerationDeductsOnePerson(t *testing.T) {
	fake := &fakeBilling{}
	handler := newDraftTestHandler(fake)

	handler.chargeGeneratedDraft(context.Background(), EmrWorkerRequest{TenantID: 7, RecordingID: 42}, &Record{ID: "rec-1"})

	if len(fake.deductions) != 1 {
		t.Fatalf("deductions = %d, want 1", len(fake.deductions))
	}
	got := fake.deductions[0]
	if got.TenantID != 7 || got.ProductCode != "tingxie" {
		t.Fatalf("unexpected tenant/product: %+v", got)
	}
	if got.IdempotencyKey != "emr:record:rec-1:draft" {
		t.Fatalf("idempotency key = %q", got.IdempotencyKey)
	}
	items := itemsByUnit(got.Items)
	if len(items) != 1 || items["person"] != 1 {
		t.Fatalf("items = %#v, want person:1", got.Items)
	}
}

// 预检闸门：额度不足时生成入口直接拒绝（402），不调用模型、也不产生扣量。
func TestDraftGenerationEntryRejectsWhenQuotaInsufficient(t *testing.T) {
	fake := &fakeBilling{gateResp: billing.GateDecision{
		State:  billing.GateRejected,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1,
		},
	}}
	handler := newDraftTestHandler(fake)
	body := `{"tenant_id":7,"recording_id":42,"encounter_id":9,"employee_id":11,` +
		`"business_scope":"doctor","role_code":"doctor","cleaned_transcript":"医生：你好"}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/internal/emr/records/generate", strings.NewReader(body))
	response := httptest.NewRecorder()

	handler.Generate(response, request)

	if response.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402; body=%s", response.Code, response.Body.String())
	}
	if fake.gateCalls != 1 || fake.gateReq.TenantID != 7 || fake.gateReq.ActionCode != "emr.visit" {
		t.Fatalf("gate not called as expected: %+v", fake.gateReq)
	}
	// 人次型不传 items：一次动作 = 1 人次，由动作映射表决定。
	if len(fake.gateReq.Items) != 0 {
		t.Fatalf("per-action gate must not pass items: %+v", fake.gateReq.Items)
	}
	if len(fake.deductions) != 0 {
		t.Fatalf("rejected generation must not deduct: %+v", fake.deductions)
	}
	var payload struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details struct {
			Unit      string  `json:"unit"`
			Shortfall float64 `json:"shortfall"`
		} `json:"details"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Code != billing.CodeInsufficientEntitlement {
		t.Fatalf("code = %q", payload.Code)
	}
	if payload.Message != billing.MessageInsufficientEntitlement {
		t.Fatalf("message = %q", payload.Message)
	}
	if payload.Details.Unit != "person" || payload.Details.Shortfall != 1 {
		t.Fatalf("details = %+v", payload.Details)
	}
}

// gate 入参错误是调用方 bug：必须 fail-closed，不能把医生放到「不查额度」的路径上。
func TestDraftQuotaGateFailsClosedOnInvalidRequest(t *testing.T) {
	fake := &fakeBilling{gateErr: errors.New("未登记的动作")}
	handler := newDraftTestHandler(fake)
	if err := handler.ensureDraftQuota(context.Background(), 7); err == nil {
		t.Fatal("invalid gate request must not fail open")
	}
	if fake.gateCalls != 1 {
		t.Fatalf("gate calls = %d", fake.gateCalls)
	}
}

// 计费系统异常由 gate 折成 UNKNOWN（Allow=true），产品端照常放行。
func TestDraftQuotaGateAllowsUnknown(t *testing.T) {
	fake := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateUnknown, Allow: true}}
	handler := newDraftTestHandler(fake)
	if err := handler.ensureDraftQuota(context.Background(), 7); err != nil {
		t.Fatalf("UNKNOWN must fail open, got %v", err)
	}
}

// 同一病历的草稿扣量已经落账：跳过 gate，避免余额为 0 时把重复生成误拦。
func TestDraftAlreadyDeductedSkipsGate(t *testing.T) {
	fake := &fakeBilling{deductedKeys: map[string]struct{}{"emr:record:rec-1:draft": {}}}
	handler := newDraftTestHandler(fake)
	if err := handler.ensureDraftQuotaForRecord(context.Background(), 7, 42, "rec-1"); err != nil {
		t.Fatalf("already deducted should skip gate, got %v", err)
	}
	if fake.gateCalls != 0 {
		t.Fatalf("gate calls = %d, want 0", fake.gateCalls)
	}
}

// 质控是白送动作：gate 只查开通 + 有效期，质控本身不产生任何扣量（C03）。
func TestQualityUsesFreeGateAndNeverDeducts(t *testing.T) {
	fake := &fakeBilling{}
	service := &Service{billing: fake}

	if degradation := service.qualityRoundSkip(context.Background(), 7); degradation != nil {
		t.Fatalf("opened product must run quality, got %+v", degradation)
	}
	if fake.gateCalls != 1 || fake.gateReq.ActionCode != "emr.quality" {
		t.Fatalf("quality gate request = %+v", fake.gateReq)
	}
	if len(fake.gateReq.Items) != 0 {
		t.Fatalf("free action must not pass items: %+v", fake.gateReq.Items)
	}
	if len(fake.deductions) != 0 {
		t.Fatalf("quality must never deduct: %+v", fake.deductions)
	}
}

// 白送动作仍要查开通/有效期：拒绝时跳过质检，但保存继续。
func TestQualitySkipsWhenGateRejects(t *testing.T) {
	cases := []struct {
		reason billing.GateRejectReason
		status string
	}{
		{billing.GateReasonNotOpened, QualityStatusSkippedNotOpened},
		{billing.GateReasonInactive, QualityStatusSkippedInactive},
		{billing.GateReasonExpired, QualityStatusSkippedExpired},
	}
	for _, tc := range cases {
		fake := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}}
		service := &Service{billing: fake}

		degradation := service.qualityRoundSkip(context.Background(), 7)
		if degradation == nil {
			t.Fatalf("%s: expected quality to be skipped", tc.reason)
		}
		if degradation.Status != tc.status {
			t.Fatalf("%s: status = %s, want %s", tc.reason, degradation.Status, tc.status)
		}
		if strings.TrimSpace(degradation.Message) == "" {
			t.Fatalf("%s: degradation message must not be empty", tc.reason)
		}
		if len(fake.deductions) != 0 {
			t.Fatalf("%s: quality must never deduct: %+v", tc.reason, fake.deductions)
		}
	}
}

// 手动保存（save 级质控）与自动保存（working-draft）都不扣量。
// 用已关闭的连接池让 Store 查询快速失败，从而在不连数据库的前提下走完这两个入口。
func TestManualSaveAndAutoSaveDoNotDeduct(t *testing.T) {
	fake := &fakeBilling{}
	pool, err := pgxpool.New(context.Background(), "postgres://user:pass@127.0.0.1:1/lingce_test")
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	pool.Close()
	service := &Service{store: NewStore(pool), billing: fake}

	if _, saveErr := service.ManualSave(context.Background(), 1, 2, "rec-1", ActionRequest{}); saveErr == nil {
		t.Fatal("expected manual save to fail before touching billing")
	}
	if _, autoErr := service.AutoSave(context.Background(), 1, 2, "rec-1", nil, nil); autoErr == nil {
		t.Fatal("expected auto save to fail before touching billing")
	}
	if len(fake.deductions) != 0 {
		t.Fatalf("manual/auto save must not deduct: %+v", fake.deductions)
	}
	if fake.gateCalls != 0 {
		t.Fatalf("manual/auto save must not run gate: %d", fake.gateCalls)
	}
}

// 扣量失败（幂等重复、额度不足、DB 错误）不影响已成功的业务：只告警、不再向上抛错。
func TestDeductionFailuresDoNotBreakBusiness(t *testing.T) {
	for _, deductErr := range []error{
		billing.ErrAlreadyDeducted,
		&billing.InsufficientEntitlementError{Unit: "person", Current: 0, Required: 1, Shortfall: 1},
		errors.New("billing db down"),
	} {
		fake := &fakeBilling{deductErr: deductErr}
		handler := newDraftTestHandler(fake)
		handler.chargeGeneratedDraft(context.Background(), EmrWorkerRequest{TenantID: 7, RecordingID: 42}, &Record{ID: "rec-1"})

		if len(fake.deductions) != 1 {
			t.Fatalf("deduct error %v: deductions = %d, want 1", deductErr, len(fake.deductions))
		}
	}
}

// 未接入计费时（旧部署/单测）扣量与预检都是空操作，不能 panic。
func TestBillingNotConfiguredIsNoop(t *testing.T) {
	handler := &InternalHandler{}
	handler.chargeGeneratedDraft(context.Background(), EmrWorkerRequest{TenantID: 7, RecordingID: 42}, &Record{ID: "rec-1"})
	if err := handler.ensureDraftQuota(context.Background(), 7); err != nil {
		t.Fatalf("gate without billing must pass, got %v", err)
	}
	service := &Service{}
	if degradation := service.qualityRoundSkip(context.Background(), 7); degradation != nil {
		t.Fatalf("quality without billing must run, got %+v", degradation)
	}
}
