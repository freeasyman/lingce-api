package billing_test

// 死额度「归档作废」的数据库测试（A 方案）：
//   · 只挑「产品有按单位价目、但额度单位不在价目里」的行；
//   · 归档表逐行留存原值 + 作废原因；额度清零并置 voided；写一条 usage 流水；
//   · 幂等：重复执行 no-op；正常单位与归档单位（hour/round/prompt）不动。

import (
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

func TestVoidDeadQuotaArchive(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	store := billing.NewStore(env.pool)

	// 造一个租户：huoke/person 是死额度（获客 2027 只有 shot/record/video_script），
	// huoke/shot 是正常额度，huoke/hour 是归档数据（不该被动）。
	tenantID := int64(910000000 + time.Now().UnixNano()%1000000)
	var periodID int64
	if err := env.pool.QueryRow(ctx, `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, source, contract_type)
VALUES ($1, CURRENT_DATE, CURRENT_DATE + 30, 'active', 'manual', 'formal')
RETURNING id`, tenantID).Scan(&periodID); err != nil {
		t.Fatalf("建服务期失败: %v", err)
	}
	t.Cleanup(func() {
		_, _ = env.pool.Exec(ctx, `DELETE FROM entitlement_ledger WHERE tenant_id = $1`, tenantID)
		_, _ = env.pool.Exec(ctx, `DELETE FROM product_entitlements_archive WHERE tenant_id = $1`, tenantID)
		_, _ = env.pool.Exec(ctx, `DELETE FROM product_entitlements WHERE tenant_id = $1`, tenantID)
		_, _ = env.pool.Exec(ctx, `DELETE FROM subscription_periods WHERE tenant_id = $1`, tenantID)
	})
	seed := func(unit, granted, used, balance, quotaType, status string) {
		if _, err := env.pool.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status, period_id)
VALUES ($1, 'huoke', $2, 'standard', $3, $4::numeric, $5::numeric, 0, $6::numeric, CURRENT_DATE + 30, $7, $8)`,
			tenantID, unit, quotaType, granted, used, balance, status, periodID); err != nil {
			t.Fatalf("seed %s/%s: %v", unit, quotaType, err)
		}
	}
	seed("person", "2400", "5", "2395", "official", "active")
	seed("person", "100", "0", "100", "trial", "active")
	seed("shot", "5000", "0", "5000", "official", "active")
	seed("hour", "400", "0", "400", "official", "active")

	// 1. 盘点：只挑出两条 huoke/person，且按租户/产品过滤可收窄。
	rows, err := store.ListDeadQuotaRows(ctx, billing.VoidFilter{TenantIDs: []int64{tenantID}})
	if err != nil {
		t.Fatalf("盘点失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应只挑出 2 条获客 person 死额度，实际 %d 条：%+v", len(rows), rows)
	}
	for _, row := range rows {
		if row.ProductCode != "huoke" || row.Unit != "person" {
			t.Fatalf("挑错了行: %+v", row)
		}
	}

	// 2. 作废。
	report, err := store.VoidDeadQuota(ctx, billing.VoidInput{
		Batch: "deadquota-test", Reason: "获客旧小时折算产生的死额度", Operator: "test:void",
		Filter: billing.VoidFilter{TenantIDs: []int64{tenantID}},
	})
	if err != nil {
		t.Fatalf("作废失败: %v", err)
	}
	if report.Archived != 2 || report.Voided != 2 || money(report.VoidedTotal) != "2495.00" {
		t.Fatalf("作废结果不对: %+v", report)
	}

	// 3. 归档留痕：原值 + 原因 + 状态。
	var archived int
	var reason, sourceStatus, archivedBalance string
	if err := env.pool.QueryRow(ctx, `
SELECT count(*), max(void_reason), max(status), sum(balance)::text
FROM product_entitlements_archive WHERE tenant_id = $1 AND batch = 'deadquota-test'`,
		tenantID).Scan(&archived, &reason, &sourceStatus, &archivedBalance); err != nil {
		t.Fatalf("读取归档失败: %v", err)
	}
	if archived != 2 || reason != "获客旧小时折算产生的死额度" || sourceStatus != "active" || money(archivedBalance) != "2495.00" {
		t.Fatalf("归档内容不对: count=%d reason=%q status=%s balance=%s", archived, reason, sourceStatus, archivedBalance)
	}

	// 4. 额度清零并置 voided；恒等式保持；流水留痕。
	var voided, balance, used string
	if err := env.pool.QueryRow(ctx, `
SELECT count(*)::text, sum(balance)::text, sum(used)::text
FROM product_entitlements
WHERE tenant_id = $1 AND unit = 'person'`, tenantID).Scan(&voided, &balance, &used); err != nil {
		t.Fatalf("读取额度失败: %v", err)
	}
	if voided != "2" || money(balance) != "0.00" || money(used) != "2500.00" {
		t.Fatalf("作废后额度不对: rows=%s balance=%s used=%s", voided, balance, used)
	}
	var status string
	if err := env.pool.QueryRow(ctx, `
SELECT max(status) FROM product_entitlements
WHERE tenant_id = $1 AND unit = 'person'`, tenantID).Scan(&status); err != nil {
		t.Fatalf("读取状态失败: %v", err)
	}
	if status != "voided" {
		t.Fatalf("作废后状态应为 voided，实际 %s", status)
	}
	var ledgerRows int
	var ledgerSum string
	if err := env.pool.QueryRow(ctx, `
SELECT count(*), sum(amount)::text FROM entitlement_ledger
WHERE tenant_id = $1 AND idempotency_key LIKE 'void:deadquota-test:%'`, tenantID).Scan(&ledgerRows, &ledgerSum); err != nil {
		t.Fatalf("读取作废流水失败: %v", err)
	}
	if ledgerRows != 2 || money(ledgerSum) != "-2495.00" {
		t.Fatalf("作废流水不对: rows=%d sum=%s", ledgerRows, ledgerSum)
	}

	// 5. 正常单位与归档单位不动。
	var shotBalance, hourBalance string
	if err := env.pool.QueryRow(ctx, `
SELECT
  COALESCE((SELECT balance::text FROM product_entitlements WHERE tenant_id = $1 AND unit = 'shot'), ''),
  COALESCE((SELECT balance::text FROM product_entitlements WHERE tenant_id = $1 AND unit = 'hour'), '')`,
		tenantID).Scan(&shotBalance, &hourBalance); err != nil {
		t.Fatalf("读取其他单位失败: %v", err)
	}
	if money(shotBalance) != "5000.00" || money(hourBalance) != "400.00" {
		t.Fatalf("非死额度行不应被动: shot=%s hour=%s", shotBalance, hourBalance)
	}

	// 6. 幂等：再跑一次没有可作废的行。
	if _, err := store.VoidDeadQuota(ctx, billing.VoidInput{
		Batch: "deadquota-test", Reason: "重复执行", Operator: "test:void",
		Filter: billing.VoidFilter{TenantIDs: []int64{tenantID}},
	}); err == nil || !strings.Contains(err.Error(), "no dead-quota") {
		t.Fatalf("重复作废应为 no-op，实际 %v", err)
	}
}
