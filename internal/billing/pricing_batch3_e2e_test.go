package billing_test

// 第 3 批 C12/C13 的真实 PostgreSQL e2e：
//   - 人次型四产品的 person 软计量：余额为负不置 paused、不报错、流水照记；
//   - 台账导出：unit_label / unit_generation 两列对 hour 与 person 分代。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestStrictMeteringPersonE2E(t *testing.T) {
	env := billingtest.New(t)
	ctx := context.Background()
	env.SeedEntitlement("tingxie", billing.UnitPerson, "1")

	// 1) 余额 1 扣 1：允许扣到 0，额度行保持 active（余额 0 = 额度用完）。
	first, err := env.Service.Deduct(ctx, billing.DeductInput{
		TenantID:       env.TenantID,
		ProductCode:    "tingxie",
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: "emr:record:e2e-strict:draft",
		Reason:         "e2e 严格计量",
	})
	if err != nil {
		t.Fatalf("deduct within balance: %v", err)
	}
	if !first.Paused {
		t.Fatal("balance reached 0: exhausted flag must be true (strict metering, no soft overdraft)")
	}
	if got := env.Balance("tingxie", billing.UnitPerson); got != "0.00" {
		t.Fatalf("balance = %s, want 0.00", got)
	}
	var status string
	if err := env.Pool.QueryRow(ctx, `
SELECT status FROM product_entitlements WHERE tenant_id = $1 AND product_code = 'tingxie' AND unit = 'person'`,
		env.TenantID).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "active" {
		t.Fatalf("status = %s, want active (exhausted row keeps active)", status)
	}

	// 2) 余额 0 再扣：一律 INSUFFICIENT，不允许负余额、不允许继续记账。
	_, err = env.Service.Deduct(ctx, billing.DeductInput{
		TenantID:       env.TenantID,
		ProductCode:    "tingxie",
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: "emr:record:e2e-strict-2:draft",
		Reason:         "e2e 严格计量",
	})
	if !errors.Is(err, billing.ErrInsufficientEntitlement) {
		t.Fatalf("deduct at zero balance = %v, want ErrInsufficientEntitlement", err)
	}
	if got := env.Balance("tingxie", billing.UnitPerson); got != "0.00" {
		t.Fatalf("rejected deduct changed balance: %s", got)
	}
	if got := env.UsageCount("tingxie", billing.UnitPerson); got != 1 {
		t.Fatalf("rejected deduct wrote %d usage rows, want 1", got)
	}

	// 3) gate 同样严格：余额 0 → REJECTED{insufficient}（不是放行）。
	decision, err := env.Service.CheckGate(ctx, billing.GateRequest{
		TenantID:   env.TenantID,
		ActionCode: "emr.visit",
	})
	if err != nil {
		t.Fatalf("check gate: %v", err)
	}
	if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonInsufficient {
		t.Fatalf("gate at zero balance = %s/%s, want REJECTED/insufficient", decision.State, decision.Reason)
	}
	if decision.Allow {
		t.Fatal("gate at zero balance must not allow")
	}
}

func TestLedgerExportUnitGenerationE2E(t *testing.T) {
	env := billingtest.New(t)
	ctx := context.Background()
	env.SeedEntitlement("yingke", billing.UnitPerson, "10")

	// 直接写一条历史 hour 流水（生产里已有 663 行，只读可查），模拟旧口径行。
	if _, err := env.Pool.Exec(ctx, `
INSERT INTO entitlement_ledger (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key)
VALUES ($1, 'yingke', 'hour', 'usage', -1.50, 'purchase', '历史 hour 流水', 'legacy:hour:e2e')`,
		env.TenantID); err != nil {
		t.Fatalf("seed legacy hour ledger: %v", err)
	}
	// 再走一次真实扣量，产生新口径 person 流水。
	if _, err := env.Service.Deduct(ctx, billing.DeductInput{
		TenantID:       env.TenantID,
		ProductCode:    "yingke",
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: "deal:recording:e2e-export:analysis",
		Reason:         "e2e 导出口径",
	}); err != nil {
		t.Fatalf("deduct person: %v", err)
	}

	export, err := env.Service.ExportLedger(ctx, billing.LedgerQuery{TenantID: env.TenantID})
	if err != nil {
		t.Fatalf("export ledger: %v", err)
	}
	if len(export.Rows) != 2 {
		t.Fatalf("export rows = %d, want 2: %+v", len(export.Rows), export.Rows)
	}
	byUnit := map[string]billing.LedgerExportRow{}
	for _, row := range export.Rows {
		byUnit[row.Unit] = row
	}
	hour := byUnit["hour"]
	if hour.UnitLabel != "小时" || hour.UnitGeneration != "legacy" {
		t.Fatalf("hour row label/generation = %q/%q, want 小时/legacy", hour.UnitLabel, hour.UnitGeneration)
	}
	person := byUnit["person"]
	if person.UnitLabel != "人次成交分析" || person.UnitGeneration != "current" {
		t.Fatalf("person row label/generation = %q/%q, want 人次成交分析/current", person.UnitLabel, person.UnitGeneration)
	}
}
