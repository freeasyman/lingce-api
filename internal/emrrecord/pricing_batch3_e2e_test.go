package emrrecord

// 第 3 批 C02/C03 的真实 PostgreSQL e2e：听写病历从 record + hour 改为 person 1
// 人次接诊；质控改为白送（不查额度、不扣费）。
// 覆盖：gate 放行 → 成功交付扣 1 人次；重复回调幂等；额度不足由 gate 拒绝且不扣；
// 质控只查开通且不产生任何扣量。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestEMRPricingSwitchE2E(t *testing.T) {
	env := billingtest.New(t)
	handler := &InternalHandler{billing: env.Service}
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("tingxie", billing.UnitPerson, "1")

	// 1) gate 放行，草稿交付成功扣 person 1。
	if err := handler.ensureDraftQuota(ctx, env.TenantID); err != nil {
		t.Fatalf("gate should allow with 1 person: %v", err)
	}
	handler.chargeGeneratedDraft(ctx, EmrWorkerRequest{TenantID: env.TenantID, RecordingID: 42}, &Record{ID: "rec-e2e"})
	if got := env.UsageCount("tingxie", billing.UnitPerson); got != 1 {
		t.Fatalf("usage rows = %d, want 1", got)
	}
	ledger := env.UsageLedger("tingxie")
	if ledger[0].Unit != billing.UnitPerson || ledger[0].Amount != "-1.00" ||
		ledger[0].Key != "emr:record:rec-e2e:draft" {
		t.Fatalf("unexpected ledger row: %+v", ledger[0])
	}
	if got := env.Balance("tingxie", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance = %s, want 0.00", got)
	}

	// 2) 同一病历重复生成：幂等命中，不产生第二条流水。
	handler.chargeGeneratedDraft(ctx, EmrWorkerRequest{TenantID: env.TenantID, RecordingID: 42}, &Record{ID: "rec-e2e"})
	if got := env.UsageCount("tingxie", billing.UnitPerson); got != 1 {
		t.Fatalf("repeat callback wrote %d usage rows, want 1 (idempotent)", got)
	}

	// 3) 余额 0：gate 报额度不足，不进入扣量。
	err := handler.ensureDraftQuota(ctx, env.TenantID)
	if !errors.Is(err, ErrEMRQuotaExhausted) {
		t.Fatalf("gate at zero balance = %v, want ErrEMRQuotaExhausted", err)
	}
	var insufficient *billing.InsufficientEntitlementError
	if !errors.As(err, &insufficient) || insufficient.Unit != billing.UnitPerson {
		t.Fatalf("insufficient details = %#v, want unit person", err)
	}

	// 4) 被拒绝的交付不扣：流水条数不变。
	before := env.UsageCount("tingxie", "")
	if err := handler.ensureDraftQuota(ctx, env.TenantID); err == nil {
		t.Fatal("expected gate rejection")
	}
	if after := env.UsageCount("tingxie", ""); after != before {
		t.Fatalf("rejected delivery changed ledger: before=%d after=%d", before, after)
	}

	// 5) 质控白送：只查开通 + 有效期，不产生扣量（C03）。
	if degradation := svc.qualityRoundSkip(ctx, env.TenantID); degradation != nil {
		t.Fatalf("opened product must run quality, got %+v", degradation)
	}
	if got := env.UsageCount("tingxie", ""); got != before {
		t.Fatalf("quality must not deduct: usage rows %d -> %d", before, got)
	}

	// 6) 严格计量：余额 0 时新的病历草稿不会把余额扣成负数。
	handler.chargeGeneratedDraft(ctx, EmrWorkerRequest{TenantID: env.TenantID, RecordingID: 43}, &Record{ID: "rec-e2e-2"})
	if got := env.Balance("tingxie", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance after over-quota draft = %s, want 0.00 (strict)", got)
	}
	if got := env.UsageCount("tingxie", ""); got != before {
		t.Fatalf("over-quota draft wrote usage: %d, want %d", got, before)
	}
}
