package content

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

// fakeContentBilling 是计费层的内存替身：记录 gate/扣量入参，并按幂等键去重，
// 让单测可以在不依赖 PostgreSQL 与计费事务的情况下验证调用契约。
type fakeContentBilling struct {
	mu sync.Mutex

	gateDecision billing.GateDecision
	gateErr      error
	deductErr    error

	gateCalls int
	gates     []billing.GateRequest
	deducts   []billing.DeductInput
	charged   map[string]int
}

func newFakeContentBilling() *fakeContentBilling {
	return &fakeContentBilling{charged: make(map[string]int)}
}

func (f *fakeContentBilling) Deduct(_ context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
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

func (f *fakeContentBilling) CheckGate(_ context.Context, req billing.GateRequest) (billing.GateDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gateCalls++
	f.gates = append(f.gates, req)
	if f.gateErr != nil {
		return billing.GateDecision{}, f.gateErr
	}
	if f.gateDecision.State == "" {
		return billing.GateDecision{State: billing.GateOpened, Allow: true}, nil
	}
	return f.gateDecision, nil
}

func (f *fakeContentBilling) deductCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deducts)
}

func (f *fakeContentBilling) chargedCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.charged[key]
}

func (f *fakeContentBilling) lastGate(t *testing.T) billing.GateRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.gates) == 0 {
		t.Fatal("expected a gate call")
	}
	return f.gates[len(f.gates)-1]
}

func newContentTestService(bill billingService) *Service {
	return &Service{billing: bill}
}

func assertDeduction(t *testing.T, input billing.DeductInput, product, unit string, amount float64, key string) {
	t.Helper()
	if input.TenantID != 7 || input.ProductCode != product {
		t.Fatalf("unexpected tenant/product: %#v", input)
	}
	if len(input.Items) != 1 || input.Items[0].Unit != unit || input.Items[0].Amount != amount {
		t.Fatalf("unexpected items: %#v", input.Items)
	}
	if input.IdempotencyKey != key {
		t.Fatalf("idempotency key = %q, want %q", input.IdempotencyKey, key)
	}
}

// form → 单位映射（G08/C06，最终口径 2026-12-14）：同一个文稿扣量入口按 form 分流，
// 但幂等键不变；图类 form（xhs_note/moments/poster/graphic）文字白送，保存不扣。
func TestArticleDeductionInputFollowsFormUnit(t *testing.T) {
	cases := []struct {
		form string
		unit string
	}{
		{form: "article", unit: billing.UnitRecord},
		{form: "script", unit: billing.UnitVideoScript},
		{form: "storyboard", unit: billing.UnitVideoScript},
	}
	for _, tc := range cases {
		input, ok := articleDeductionInput(7, 11, tc.form, "gen1")
		if !ok {
			t.Fatalf("form %q: expected deduction input", tc.form)
		}
		assertDeduction(t, input, contentBillingProductCode, tc.unit, 1, "content:article:11:gen1:deliver")
	}

	if _, ok := articleDeductionInput(7, 0, "article", "gen1"); ok {
		t.Fatal("missing article id should skip article deduction")
	}
	// 图类 form 保存不扣费（唯一扣点 = 图片生成成功时按张扣 shot）。
	for _, form := range []string{"xhs_note", "moments", "poster", "graphic"} {
		if _, ok := articleDeductionInput(7, 11, form, "gen1"); ok {
			t.Fatalf("saving %s must not deduct", form)
		}
	}
	if _, ok := articleDeductionInput(7, 11, "unknown_form", "gen1"); ok {
		t.Fatal("unknown form must not silently deduct another unit")
	}
}

func TestChargeArticleUsesFormUnitOnce(t *testing.T) {
	fake := newFakeContentBilling()
	svc := newContentTestService(fake)

	// 同一篇脚本重复保存（重试/覆盖）必须命中同一个幂等键，只生效一次。
	svc.chargeArticle(context.Background(), 7, 11, "script", "gen1")
	svc.chargeArticle(context.Background(), 7, 11, "script", "gen1")

	if fake.deductCount() != 2 {
		t.Fatalf("deduct attempts = %d, want 2", fake.deductCount())
	}
	if got := fake.chargedCount("content:article:11:gen1:deliver"); got != 1 {
		t.Fatalf("successful deductions = %d, want 1 (idempotent)", got)
	}
	assertDeduction(t, fake.deducts[0], contentBillingProductCode, billing.UnitVideoScript, 1, "content:article:11:gen1:deliver")
}

func TestEnsureContentFormGate(t *testing.T) {
	cases := []struct {
		form string
		unit string
	}{
		{form: "article", unit: billing.UnitRecord},
		{form: "script", unit: billing.UnitVideoScript},
	}
	for _, tc := range cases {
		fake := newFakeContentBilling()
		svc := newContentTestService(fake)
		if err := svc.ensureContentFormGate(context.Background(), 7, tc.form, 1); err != nil {
			t.Fatalf("form %q: unexpected error: %v", tc.form, err)
		}
		gate := fake.lastGate(t)
		if gate.TenantID != 7 || gate.ActionCode != "content.form.generate" || gate.Form != tc.form {
			t.Fatalf("unexpected gate request: %+v", gate)
		}
		if len(gate.Items) != 1 || gate.Items[0].Unit != tc.unit || gate.Items[0].Amount != 1 {
			t.Fatalf("gate items = %#v, want %s:1", gate.Items, tc.unit)
		}
	}

	t.Run("image forms skip gate on save", func(t *testing.T) {
		// 最终口径：图类 form（小红书/朋友圈/海报/图文笔记）保存不扣费，
		// 唯一扣点是图片生成成功时按张扣 shot；保存也不做 record/shot 预检。
		for _, form := range []string{"xhs_note", "moments", "poster", "graphic"} {
			fake := newFakeContentBilling()
			svc := newContentTestService(fake)
			if err := svc.ensureContentFormGate(context.Background(), 7, form, 1); err != nil {
				t.Fatalf("%s save must not gate: %v", form, err)
			}
			if fake.gateCalls != 0 {
				t.Fatalf("%s save called gate %d times, want 0", form, fake.gateCalls)
			}
		}
	})

	t.Run("unknown form is rejected before calling gate", func(t *testing.T) {
		fake := newFakeContentBilling()
		svc := newContentTestService(fake)
		if err := svc.ensureContentFormGate(context.Background(), 7, "unknown_form", 1); err == nil {
			t.Fatal("unknown form must return an error")
		}
		if fake.gateCalls != 0 {
			t.Fatalf("unknown form must not call gate, calls = %d", fake.gateCalls)
		}
	})

	t.Run("insufficient entitlement blocks generation", func(t *testing.T) {
		fake := newFakeContentBilling()
		fake.gateDecision = billing.GateDecision{
			State:  billing.GateRejected,
			Reason: billing.GateReasonInsufficient,
			Insufficient: &billing.GateInsufficient{
				Unit: billing.UnitRecord, Current: 0, Required: 1, Shortfall: 1,
			},
		}
		svc := newContentTestService(fake)
		err := svc.ensureContentFormGate(context.Background(), 7, "article", 1)
		if !errors.Is(err, ErrContentQuotaExhausted) {
			t.Fatalf("expected ErrContentQuotaExhausted, got %v", err)
		}
		var insufficient *billing.InsufficientEntitlementError
		if !errors.As(err, &insufficient) || insufficient.Unit != billing.UnitRecord {
			t.Fatalf("quota error should carry insufficient details, got %#v", err)
		}
		if fake.deductCount() != 0 {
			t.Fatalf("precheck must not deduct")
		}
	})

	t.Run("invalid gate request fails closed", func(t *testing.T) {
		fake := newFakeContentBilling()
		fake.gateErr = errors.New("未登记的动作")
		svc := newContentTestService(fake)
		if err := svc.ensureContentFormGate(context.Background(), 7, "article", 1); err == nil {
			t.Fatal("invalid gate request must not fail open")
		}
	})

	t.Run("billing not wired passes", func(t *testing.T) {
		svc := newContentTestService(nil)
		if err := svc.ensureContentFormGate(context.Background(), 7, "article", 1); err != nil {
			t.Fatalf("missing billing must pass, got %v", err)
		}
	})
}

// 需求洞察与 AI 回答诊断是白送动作：gate 传 items=[]，永远不扣额度。
func TestEnsureFreeContentAction(t *testing.T) {
	for _, action := range []string{"content.insight", "content.ai_visibility"} {
		fake := newFakeContentBilling()
		svc := newContentTestService(fake)
		if err := svc.ensureFreeContentAction(context.Background(), 7, action); err != nil {
			t.Fatalf("%s: unexpected error: %v", action, err)
		}
		gate := fake.lastGate(t)
		if gate.ActionCode != action {
			t.Fatalf("gate action = %q, want %q", gate.ActionCode, action)
		}
		if len(gate.Items) != 0 {
			t.Fatalf("%s: free action must not pass items: %+v", action, gate.Items)
		}
		if fake.deductCount() != 0 {
			t.Fatalf("%s: free action must never deduct", action)
		}
	}

	// 白送也查开通/有效期：暂停时入口拒绝。
	fake := newFakeContentBilling()
	fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: billing.GateReasonPaused}
	svc := newContentTestService(fake)
	if err := svc.ensureFreeContentAction(context.Background(), 7, "content.ai_visibility"); !errors.Is(err, billing.ErrSubscriptionPaused) {
		t.Fatalf("paused free action = %v, want ErrSubscriptionPaused", err)
	}
}

func TestChargeGeneratedImagesPerCall(t *testing.T) {
	fake := newFakeContentBilling()
	svc := newContentTestService(fake)

	// 每次生成成功（新调用）都扣 1 张：不带键时每次生成唯一键。
	svc.chargeGeneratedImages(context.Background(), 7, "", []string{"https://cdn.example.com/1.png"})
	svc.chargeGeneratedImages(context.Background(), 7, "", []string{"https://cdn.example.com/2.png"})
	if fake.deductCount() != 2 {
		t.Fatalf("deduct attempts = %d, want 2", fake.deductCount())
	}

	// 同一请求头键重放（系统重试）不重复扣。
	key := imageGenerationIdempotencyKey("req-123")
	svc.chargeGeneratedImages(context.Background(), 7, "req-123", []string{"https://cdn.example.com/a.png"})
	svc.chargeGeneratedImages(context.Background(), 7, "req-123", []string{"https://cdn.example.com/a.png"})
	if got := fake.chargedCount(key); got != 1 {
		t.Fatalf("header-key deduction = %d, want 1", got)
	}

	// 多图按张数扣。
	svc.chargeGeneratedImages(context.Background(), 7, "multi", []string{"a.png", "b.png", "c.png"})
	last := fake.deducts[len(fake.deducts)-1]
	if len(last.Items) != 1 || last.Items[0].Unit != billing.UnitShot || last.Items[0].Amount != 3 {
		t.Fatalf("multi image items = %#v, want shot:3", last.Items)
	}

	// 空交付不扣。
	before := fake.deductCount()
	svc.chargeGeneratedImages(context.Background(), 7, "", nil)
	if fake.deductCount() != before {
		t.Fatalf("empty delivery must not deduct")
	}
}

func TestChargeContentFailureDoesNotPanic(t *testing.T) {
	fake := newFakeContentBilling()
	fake.deductErr = errors.New("billing transaction failed")
	svc := newContentTestService(fake)

	// 扣量失败只告警，不返回错误、不影响已经落库的业务结果。
	svc.chargeArticle(context.Background(), 7, 11, "article", "gen1")
	svc.chargeGeneratedImages(context.Background(), 7, "", []string{"https://cdn.example.com/a.png"})

	if fake.deductCount() != 2 {
		t.Fatalf("deduct attempts = %d, want 2", fake.deductCount())
	}
}

func TestWriteContentErrorMapsQuotaExhausted(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeContentError(recorder, &contentQuotaExhaustedError{
		insufficient: &billing.InsufficientEntitlementError{Unit: billing.UnitShot, Current: 0, Required: 1, Shortfall: 1},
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

func TestContentUseBillingHandlesNil(t *testing.T) {
	(*Service)(nil).UseBilling(nil)
	if got := wrapBillingService(nil); got != nil {
		t.Fatalf("wrapping nil billing must stay nil, got %#v", got)
	}
}

// 最终口径（2026-12-14）：图类 form（小红书/朋友圈/海报/图文笔记）保存不扣费，
// 唯一扣点是图片「生成成功」时按张扣 shot。与非图类 form 的配图/分镜图同规则。
func TestGraphicNoteChargedOnImageGenerationOnly(t *testing.T) {
	fake := newFakeContentBilling()
	svc := newContentTestService(fake)
	ctx := context.Background()

	// 保存图类 form（四种）：不扣费，也不做 shot/record 预检（保存不收费）。
	for _, form := range []string{"xhs_note", "moments", "poster", "graphic"} {
		if err := svc.ensureContentFormGate(ctx, 7, form, 1); err != nil {
			t.Fatalf("%s save must not precheck: %v", form, err)
		}
		svc.chargeArticle(ctx, 7, 11, form, "gen1")
		if fake.deductCount() != 0 {
			t.Fatalf("saving %s must not deduct: %d", form, fake.deductCount())
		}
		if fake.gateCalls != 0 {
			t.Fatalf("saving %s must not call gate: %d", form, fake.gateCalls)
		}
	}

	// 生成 N 张卡片图：按张预检、按张扣 shot。
	if err := svc.ensureAsyncImageQuota(ctx, 7, 3); err != nil {
		t.Fatalf("card image precheck: %v", err)
	}
	svc.chargeGeneratedImages(ctx, 7, "cards", []string{"1.png", "2.png", "3.png"})
	if fake.deductCount() != 1 {
		t.Fatalf("card image deductions = %d, want 1", fake.deductCount())
	}
	last := fake.deducts[len(fake.deducts)-1]
	if len(last.Items) != 1 || last.Items[0].Unit != billing.UnitShot || last.Items[0].Amount != 3 {
		t.Fatalf("card image items = %#v, want shot:3", last.Items)
	}

	// 保存（再次）/空 form 保存（store 默认归一到 graphic）都不改流水：没有双扣。
	svc.chargeArticle(ctx, 7, 11, "graphic", "gen1")
	svc.chargeArticle(ctx, 7, 12, "", "gen1")
	if fake.deductCount() != 1 {
		t.Fatalf("re-saving graphic note double-charged: %d", fake.deductCount())
	}
}
