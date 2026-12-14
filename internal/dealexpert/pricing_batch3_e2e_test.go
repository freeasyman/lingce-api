package dealexpert

// 第 3 批 C05 的真实 PostgreSQL e2e：赢客专家从 hour 改为 person 1 人次。
// 覆盖：gate 放行 → 成功交付扣 1 人次；重复回调幂等；额度不足由 gate 拒绝且不扣。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestDealExpertPricingSwitchE2E(t *testing.T) {
	env := billingtest.New(t)
	gen := &ConsultationAnalysisGenerator{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("yingke", billing.UnitPerson, "1")

	// 1) gate 放行，分析成功扣 person 1。
	if err := gen.ensureAnalysisQuota(ctx, env.TenantID); err != nil {
		t.Fatalf("gate should allow with 1 person: %v", err)
	}
	gen.chargeAnalysis(ctx, env.TenantID, 42)
	if got := env.UsageCount("yingke", billing.UnitPerson); got != 1 {
		t.Fatalf("usage rows = %d, want 1", got)
	}
	ledger := env.UsageLedger("yingke")
	if ledger[0].Unit != billing.UnitPerson || ledger[0].Amount != "-1.00" ||
		ledger[0].Key != "deal:recording:42:analysis" {
		t.Fatalf("unexpected ledger row: %+v", ledger[0])
	}
	if got := env.Balance("yingke", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance = %s, want 0.00", got)
	}

	// 2) 同一录音重复分析（worker 重投/重试）：幂等命中，不产生第二条流水。
	gen.chargeAnalysis(ctx, env.TenantID, 42)
	if got := env.UsageCount("yingke", billing.UnitPerson); got != 1 {
		t.Fatalf("repeat callback wrote %d usage rows, want 1 (idempotent)", got)
	}

	// 3) 余额 0：gate 报额度不足，不进入扣量。
	err := gen.ensureAnalysisQuota(ctx, env.TenantID)
	if !errors.Is(err, ErrDealExpertQuotaExhausted) {
		t.Fatalf("gate at zero balance = %v, want ErrDealExpertQuotaExhausted", err)
	}

	// 4) 被拒绝的交付不扣：流水条数不变。
	before := env.UsageCount("yingke", "")
	if err := gen.ensureAnalysisQuota(ctx, env.TenantID); err == nil {
		t.Fatal("expected gate rejection")
	}
	if after := env.UsageCount("yingke", ""); after != before {
		t.Fatalf("rejected delivery changed ledger: before=%d after=%d", before, after)
	}

	// 5) 严格计量：余额 0 时新的分析不会把余额扣成负数。
	gen.chargeAnalysis(ctx, env.TenantID, 43)
	if got := env.Balance("yingke", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance after over-quota analysis = %s, want 0.00 (strict)", got)
	}
	if got := env.UsageCount("yingke", ""); got != before {
		t.Fatalf("over-quota analysis wrote usage: %d, want %d", got, before)
	}
}
