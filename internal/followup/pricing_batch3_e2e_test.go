package followup

// 第 3 批 C01 的真实 PostgreSQL e2e：随访顾问扣费点从 hour 改为 person 1 人次。
// 覆盖：gate 放行 → 成功交付扣 1 人次；重复回调幂等；额度不足由 gate 拒绝且不扣；
// 被拒绝的交付不写流水。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestFollowupPricingSwitchE2E(t *testing.T) {
	env := billingtest.New(t)
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("suifang", billing.UnitPerson, "1")

	// 1) gate 放行，交付成功扣 person 1。
	if err := svc.ensureFollowupQuota(ctx, env.TenantID); err != nil {
		t.Fatalf("gate should allow with 1 person: %v", err)
	}
	svc.chargeFollowupAnalysis(ctx, env.TenantID, 42)
	if got := env.UsageCount("suifang", billing.UnitPerson); got != 1 {
		t.Fatalf("usage rows = %d, want 1", got)
	}
	ledger := env.UsageLedger("suifang")
	if ledger[0].Unit != billing.UnitPerson || ledger[0].Amount != "-1.00" ||
		ledger[0].Key != "followup:recording:42:analysis" {
		t.Fatalf("unexpected ledger row: %+v", ledger[0])
	}
	if got := env.Balance("suifang", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance = %s, want 0.00", got)
	}

	// 2) 同一交付重复回调：幂等命中，不产生第二条流水。
	svc.chargeFollowupAnalysis(ctx, env.TenantID, 42)
	if got := env.UsageCount("suifang", billing.UnitPerson); got != 1 {
		t.Fatalf("repeat callback wrote %d usage rows, want 1 (idempotent)", got)
	}

	// 3) 余额 0：gate 报额度不足，不进入扣量。
	err := svc.ensureFollowupQuota(ctx, env.TenantID)
	if !errors.Is(err, ErrFollowupQuotaExhausted) {
		t.Fatalf("gate at zero balance = %v, want ErrFollowupQuotaExhausted", err)
	}

	// 4) 被拒绝的交付不扣：流水条数不变。
	before := env.UsageCount("suifang", "")
	if err := svc.ensureFollowupQuota(ctx, env.TenantID); err == nil {
		t.Fatal("expected gate rejection")
	}
	if after := env.UsageCount("suifang", ""); after != before {
		t.Fatalf("rejected delivery changed ledger: before=%d after=%d", before, after)
	}

	// 5) 严格计量：余额 0 时新的交付（不同录音）也不会把余额扣成负数。
	svc.chargeFollowupAnalysis(ctx, env.TenantID, 43)
	if got := env.Balance("suifang", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance after over-quota delivery = %s, want 0.00 (strict, no overdraft)", got)
	}
	if got := env.UsageCount("suifang", ""); got != before {
		t.Fatalf("over-quota delivery wrote usage: %d, want %d", got, before)
	}
}
