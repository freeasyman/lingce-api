package followup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// 机构停用/到期/未开通必须阻断随访生成，并把客户口径文案写进 run。
func TestEnsureFollowupQuotaBlocksInactiveExpiredNotOpened(t *testing.T) {
	cases := []struct {
		name    string
		reason  billing.GateRejectReason
		want    error
		message string
	}{
		{name: "inactive", reason: billing.GateReasonInactive, want: billing.ErrTenantInactive, message: billing.MessageTenantInactive},
		{name: "expired", reason: billing.GateReasonExpired, want: billing.ErrSubscriptionExpired, message: billing.MessageSubscriptionExpired},
		{name: "not opened", reason: billing.GateReasonNotOpened, want: billing.ErrProductNotOpened, message: billing.MessageProductNotOpened},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeFollowupBilling()
			fake.gateDecision = billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}
			svc := newFollowupTestService(fake)

			err := svc.ensureFollowupQuota(context.Background(), 7)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ensureFollowupQuota = %v, want %v", err, tc.want)
			}
			if err.Error() != tc.message {
				t.Fatalf("message = %q, want %q", err.Error(), tc.message)
			}
			if tc.reason != billing.GateReasonInactive && strings.Contains(err.Error(), "运营") {
				t.Fatalf("客户口径出现内部称呼: %q", err.Error())
			}
			if fake.deductCount() != 0 {
				t.Fatalf("precheck must not deduct")
			}
		})
	}
}

// 额度不足的原生错误文案也统一成客户口径。
func TestFollowupQuotaExhaustedMessageIsCustomerFacing(t *testing.T) {
	if got := ErrFollowupQuotaExhausted.Error(); got != billing.MessageInsufficientEntitlement {
		t.Fatalf("message = %q, want %q", got, billing.MessageInsufficientEntitlement)
	}
	if strings.Contains(ErrFollowupQuotaExhausted.Error(), "运营") {
		t.Fatalf("客户口径出现内部称呼: %q", ErrFollowupQuotaExhausted.Error())
	}
}

// 计费未接入时 gate 是空操作，不能 panic。
func TestEnsureFollowupQuotaWithoutBilling(t *testing.T) {
	if err := newFollowupTestService(nil).ensureFollowupQuota(context.Background(), 7); err != nil {
		t.Fatalf("billing not wired must pass, got %v", err)
	}
}
