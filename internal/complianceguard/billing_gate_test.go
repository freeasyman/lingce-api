package complianceguard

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

// 服务暂停/到期/未开通必须阻断合规检查，不能 fail-open。
func TestEnsureCommunicationQuotaBlocksInactiveExpiredNotOpened(t *testing.T) {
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
			fake := newFakeComplianceBilling()
			fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}
			svc := newComplianceTestService(fake)

			err := svc.ensureCommunicationQuota(context.Background(), 7)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ensureCommunicationQuota = %v, want %v", err, tc.want)
			}
			if fake.deductCount() != 0 {
				t.Fatalf("precheck must not deduct")
			}
		})
	}
}

// 拒绝统一客户口径；机构停用文案按创始人口径允许出现「灵策运营」。
func TestWriteComplianceQuotaExhaustedUsesCustomerGate(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{name: "expired", err: billing.ErrSubscriptionExpired, status: http.StatusConflict, code: billing.CodeSubscriptionExpired, message: billing.MessageSubscriptionExpired},
		{name: "inactive", err: billing.ErrTenantInactive, status: http.StatusForbidden, code: billing.CodeTenantInactive, message: billing.MessageTenantInactive},
		{name: "not opened", err: billing.ErrProductNotOpened, status: http.StatusForbidden, code: billing.CodeProductNotOpened, message: billing.MessageProductNotOpened},
		{
			name:    "insufficient",
			err:     &complianceQuotaExhaustedError{insufficient: &billing.InsufficientEntitlementError{Unit: "hour", Current: 0, Required: 1, Shortfall: 1}},
			status:  http.StatusPaymentRequired,
			code:    billing.CodeInsufficientEntitlement,
			message: billing.MessageInsufficientEntitlement,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeComplianceQuotaExhausted(recorder, tc.err)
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
