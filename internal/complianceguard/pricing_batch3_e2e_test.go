package complianceguard

// 第 3 批 C04 的真实 PostgreSQL e2e：合规卫士从 hour 改为 person 1 人次。
// 覆盖：gate 放行 → 成功交付扣 1 人次；重复回调幂等；额度不足由 gate 拒绝且不扣。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestCompliancePricingSwitchE2E(t *testing.T) {
	env := billingtest.New(t)
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("hegui", billing.UnitPerson, "1")

	// 1) gate 放行，检查成功扣 person 1。
	if err := svc.ensureCommunicationQuota(ctx, env.TenantID); err != nil {
		t.Fatalf("gate should allow with 1 person: %v", err)
	}
	svc.chargeCommunicationCheck(ctx, env.TenantID, "run-e2e")
	if got := env.UsageCount("hegui", billing.UnitPerson); got != 1 {
		t.Fatalf("usage rows = %d, want 1", got)
	}
	ledger := env.UsageLedger("hegui")
	if ledger[0].Unit != billing.UnitPerson || ledger[0].Amount != "-1.00" ||
		ledger[0].Key != "compliance:run:run-e2e:check" {
		t.Fatalf("unexpected ledger row: %+v", ledger[0])
	}
	if got := env.Balance("hegui", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance = %s, want 0.00", got)
	}

	// 2) 同一 run 重复回调（worker 重试）：幂等命中，不产生第二条流水。
	svc.chargeCommunicationCheck(ctx, env.TenantID, "run-e2e")
	if got := env.UsageCount("hegui", billing.UnitPerson); got != 1 {
		t.Fatalf("repeat callback wrote %d usage rows, want 1 (idempotent)", got)
	}

	// 3) 余额 0：gate 报额度不足，不进入扣量。
	err := svc.ensureCommunicationQuota(ctx, env.TenantID)
	if !errors.Is(err, ErrComplianceQuotaExhausted) {
		t.Fatalf("gate at zero balance = %v, want ErrComplianceQuotaExhausted", err)
	}

	// 4) 被拒绝的交付不扣：流水条数不变。
	before := env.UsageCount("hegui", "")
	if err := svc.ensureCommunicationQuota(ctx, env.TenantID); err == nil {
		t.Fatal("expected gate rejection")
	}
	if after := env.UsageCount("hegui", ""); after != before {
		t.Fatalf("rejected delivery changed ledger: before=%d after=%d", before, after)
	}

	// 5) 严格计量：余额 0 时新的 run 不会把余额扣成负数。
	svc.chargeCommunicationCheck(ctx, env.TenantID, "run-e2e-2")
	if got := env.Balance("hegui", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance after over-quota check = %s, want 0.00 (strict)", got)
	}
	if got := env.UsageCount("hegui", ""); got != before {
		t.Fatalf("over-quota check wrote usage: %d, want %d", got, before)
	}
}
