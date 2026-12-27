package content

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// 服务暂停/到期/未开通必须阻断生成入口，不能 fail-open。
func TestEnsureContentFormGateBlocksInactiveExpiredNotOpened(t *testing.T) {
	cases := []struct {
		name   string
		reason billing.GateRejectReason
		want   error
	}{
		{name: "inactive", reason: billing.GateReasonInactive, want: billing.ErrTenantInactive},
		{name: "expired", reason: billing.GateReasonExpired, want: billing.ErrSubscriptionExpired},
		{name: "not opened", reason: billing.GateReasonNotOpened, want: billing.ErrProductNotOpened},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeContentBilling()
			fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}
			svc := newContentTestService(fake)

			err := svc.ensureContentFormGate(context.Background(), 7, "article", 1)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ensureContentFormGate = %v, want %v", err, tc.want)
			}
		})
	}
}

// 生成入口的拒绝统一成客户口径；机构停用文案按创始人口径允许出现「灵策运营」。
func TestWriteContentErrorUsesCustomerGate(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{
			name: "expired", err: billing.ErrSubscriptionExpired,
			status: http.StatusConflict, code: billing.CodeSubscriptionExpired, message: billing.MessageSubscriptionExpired,
		},
		{
			name: "inactive", err: billing.ErrTenantInactive,
			status: http.StatusForbidden, code: billing.CodeTenantInactive, message: billing.MessageTenantInactive,
		},
		{
			name: "not opened", err: billing.ErrProductNotOpened,
			status: http.StatusForbidden, code: billing.CodeProductNotOpened, message: billing.MessageProductNotOpened,
		},
		{
			name:   "insufficient",
			err:    &contentQuotaExhaustedError{insufficient: &billing.InsufficientEntitlementError{Unit: "shot", Current: 0, Required: 1, Shortfall: 1}},
			status: http.StatusPaymentRequired, code: billing.CodeInsufficientEntitlement, message: billing.MessageInsufficientEntitlement,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeContentError(recorder, tc.err)
			if recorder.Code != tc.status {
				t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, tc.status, recorder.Body.String())
			}
			var body struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Code != tc.code || body.Message != tc.message {
				t.Fatalf("code/message = %q/%q, want %q/%q", body.Code, body.Message, tc.code, tc.message)
			}
			if tc.code != billing.CodeTenantInactive && strings.Contains(body.Message, "运营") {
				t.Fatalf("客户口径出现内部称呼: %q", body.Message)
			}
		})
	}
}

// 同步生图接口过去直接调 GenerateCardImage 返回 URL，既没有预检也没有扣量。
// 现在必须按实际交付张数扣 shot，且同一 Idempotency-Key 只扣一次。
func TestCardImageBilling(t *testing.T) {
	if got := normalizeCardImageCount(0); got != 3 {
		t.Fatalf("default count = %d, want 3", got)
	}
	if got := normalizeCardImageCount(9); got != 4 {
		t.Fatalf("max count = %d, want 4", got)
	}
	if got := normalizeCardImageCount(2); got != 2 {
		t.Fatalf("count = %d, want 2", got)
	}

	fake := newFakeContentBilling()
	svc := newContentTestService(fake)

	// 生图唯一出口：每次成功扣 shot=张数；同一请求头键重放不重复扣；空交付不扣。
	svc.chargeGeneratedImages(context.Background(), 7, "req-1", []string{"a.png", "b.png"})
	svc.chargeGeneratedImages(context.Background(), 7, "req-1", []string{"a.png", "b.png"})
	if got := fake.chargedCount("content:card-image:req-1"); got != 1 {
		t.Fatalf("card image charged %d times, want 1", got)
	}
	if got := fake.deductCount(); got != 2 {
		t.Fatalf("deduct attempts = %d, want 2", got)
	}
	before := fake.deductCount()
	svc.chargeGeneratedImages(context.Background(), 7, "", nil)
	if fake.deductCount() != before {
		t.Fatal("empty delivery must not deduct")
	}
}

// 空交付判定：0 条洞察 / 全部引擎失败 / 空正文都不能扣量。
func TestContentEmptyDeliveryGuards(t *testing.T) {
	if insightDeliveryComplete(nil) {
		t.Fatal("0 insights must not be treated as a delivery")
	}
	if !insightDeliveryComplete([]Insight{{Topic: "种植牙"}}) {
		t.Fatal("non-empty insights should be deliverable")
	}

	if aiVisibilityDeliveryComplete(nil) {
		t.Fatal("no engine results must not be treated as a delivery")
	}
	if aiVisibilityDeliveryComplete([]aiEngineAnswer{{Engine: "a", Error: "timeout"}}) {
		t.Fatal("all-failed engines must not be treated as a delivery")
	}
	if !aiVisibilityDeliveryComplete([]aiEngineAnswer{{Engine: "a", Answer: "回答"}}) {
		t.Fatal("one usable answer should be deliverable")
	}
	if !aiVisibilityDeliveryComplete([]aiEngineAnswer{{Engine: "a", Analysis: map[string]any{"mentioned": true}}}) {
		t.Fatal("one usable analysis should be deliverable")
	}

	if aiVisibilityArticleDeliverable("   ") {
		t.Fatal("blank article body must not be treated as a delivery")
	}
	if !aiVisibilityArticleDeliverable("正文") {
		t.Fatal("non-empty article body should be deliverable")
	}
}

// 同步生图的 Idempotency-Key 必须规范化成计费层可接受的格式，否则扣量会被
// INVALID_REQUEST 拒掉、图片却已经交付（漏扣）。
func TestImageGenerationIdempotencyKey(t *testing.T) {
	if got := imageGenerationIdempotencyKey("req-123"); got != "content:card-image:req-123" {
		t.Fatalf("key = %q", got)
	}
	if got := imageGenerationIdempotencyKey("  req-456  "); got != "content:card-image:req-456" {
		t.Fatalf("trimmed key = %q", got)
	}
	// 缺失/含空白/非法空段/超长都退回唯一键（仍可扣量）。
	for _, header := range []string{"", "has space", "a::b", strings.Repeat("x", 200)} {
		got := imageGenerationIdempotencyKey(header)
		if !strings.HasPrefix(got, "content:image:") || len(got) > 128 {
			t.Fatalf("header %q -> invalid key %q", header, got)
		}
		if got == imageGenerationIdempotencyKey(header) && header != "" {
			t.Fatalf("unexpected deterministic key for invalid header %q", header)
		}
	}
}
