package dealexpert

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

// 服务暂停/到期/未开通必须阻断赢客专家分析，不能 fail-open。
func TestEnsureAnalysisQuotaBlocksPausedExpiredNotOpened(t *testing.T) {
	cases := []struct {
		name   string
		reason billing.GateRejectReason
		want   error
	}{
		{name: "paused", reason: billing.GateReasonPaused, want: billing.ErrSubscriptionPaused},
		{name: "expired", reason: billing.GateReasonExpired, want: billing.ErrSubscriptionExpired},
		{name: "not opened", reason: billing.GateReasonNotOpened, want: billing.ErrProductNotOpened},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeDealExpertBilling()
			fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}
			gen := newDealExpertTestGenerator(fake)

			err := gen.ensureAnalysisQuota(context.Background(), 7)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ensureAnalysisQuota = %v, want %v", err, tc.want)
			}
			if fake.deductCount() != 0 {
				t.Fatalf("precheck must not deduct")
			}
		})
	}
}

// 用户侧分析入口的三种拒绝统一成客户口径，文案不含「运营」。
func TestWriteDealGateErrorUsesCustomerGate(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{name: "expired", err: billing.ErrSubscriptionExpired, status: http.StatusConflict, code: billing.CodeSubscriptionExpired, message: billing.MessageSubscriptionExpired},
		{name: "paused", err: billing.ErrSubscriptionPaused, status: http.StatusConflict, code: billing.CodeSubscriptionPaused, message: billing.MessageSubscriptionPaused},
		{name: "not opened", err: billing.ErrProductNotOpened, status: http.StatusForbidden, code: billing.CodeProductNotOpened, message: billing.MessageProductNotOpened},
		{
			name:    "insufficient",
			err:     &dealExpertQuotaExhaustedError{insufficient: &billing.InsufficientEntitlementError{Unit: billing.UnitPerson, Current: 0, Required: 1, Shortfall: 1}},
			status:  http.StatusPaymentRequired,
			code:    billing.CodeInsufficientEntitlement,
			message: billing.MessageInsufficientEntitlement,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			if !writeDealGateError(recorder, tc.err) {
				t.Fatal("gate rejection should be recognized")
			}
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
			if strings.Contains(body.Message, "运营") {
				t.Fatalf("客户口径出现内部称呼: %q", body.Message)
			}
		})
	}

	if writeDealGateError(httptest.NewRecorder(), errors.New("billing db down")) {
		t.Fatal("计费自身故障不应被当成交付拒绝")
	}
}
