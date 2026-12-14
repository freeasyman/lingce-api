package unitswitch_test

// 折算工具的数据库集成测试：apply → 幂等 → verify → rollback → 再 apply。
//
// 与仓库其它计费集成测试一致：未设置 BILLING_TEST_DATABASE_URL / TEST_DATABASE_URL 时 Skip。
// 用例使用时间戳租户号，不碰其它业务数据；结束按租户清理。

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing/unitswitch"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testDSN() string {
	dsn := strings.TrimSpace(os.Getenv("BILLING_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	return dsn
}

func newTestPool(t *testing.T) (*pgxpool.Pool, int64) {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("set BILLING_TEST_DATABASE_URL (or TEST_DATABASE_URL) for unit switch integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	tenantID := time.Now().UnixNano()%1_000_000_000 + 700_000_000
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = pool.Exec(ctx, `DELETE FROM entitlement_ledger WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(ctx, `DELETE FROM product_entitlements_unit_switch_archive WHERE tenant_id = $1`, tenantID)
		_, _ = pool.Exec(ctx, `DELETE FROM product_entitlements WHERE tenant_id = $1`, tenantID)
	})
	return pool, tenantID
}

// seedEntitlement 建一行额度（金额用字符串，直接落 NUMERIC）。
func seedEntitlement(t *testing.T, pool *pgxpool.Pool, tenantID int64, productCode, unit, edition, quotaType string,
	granted, used, rollover, balance, periodEnd, status string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric, $10::date, $11)`,
		tenantID, productCode, unit, edition, quotaType, granted, used, rollover, balance, periodEnd, status); err != nil {
		t.Fatalf("seed entitlement %s/%s: %v", productCode, unit, err)
	}
}

// entitlementRow 读一行额度。
func entitlementRow(t *testing.T, pool *pgxpool.Pool, tenantID int64, productCode, unit, quotaType string) (granted, used, rollover, balance, status string, found bool) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
SELECT granted::text, used::text, rollover_bal::text, balance::text, status
FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND quota_type = $4`,
		tenantID, productCode, unit, quotaType).Scan(&granted, &used, &rollover, &balance, &status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", "", "", "", false
		}
		t.Fatalf("read entitlement %s/%s: %v", productCode, unit, err)
	}
	return granted, used, rollover, balance, status, true
}

func TestUnitSwitchApplyVerifyRollback(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()

	// yingke：12 小时发放用了 2 小时，余 10 小时 → 60 人次余量、72 人次发放。
	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "official", "12.00", "2.00", "0.00", "10.00", "2027-06-30", "active")
	// tingxie：hour 8 小时 + record 5 份 + round 3 轮 → 合并成一行 person。
	seedEntitlement(t, pool, tenantID, "tingxie", "hour", "standard", "official", "8.00", "0.00", "0.00", "8.00", "2027-06-30", "active")
	seedEntitlement(t, pool, tenantID, "tingxie", "record", "standard", "official", "5.00", "0.00", "0.00", "5.00", "2027-06-30", "active")
	seedEntitlement(t, pool, tenantID, "tingxie", "round", "standard", "official", "3.00", "0.00", "0.00", "3.00", "2027-06-30", "paused")
	// 已清零的 hour 行：不折算、保留痕迹。
	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "trial", "0.00", "0.00", "0.00", "0.00", "2026-12-01", "cleared")
	// 客户总监：另案不动。
	seedEntitlement(t, pool, tenantID, "kehu", "hour", "standard", "official", "400.00", "0.00", "0.00", "400.00", "2027-06-30", "active")

	runner, err := unitswitch.NewRunner(pool, "test-batch", "unitswitch-test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	runner = runner.ForTenants(tenantID)

	// ---------- 1. 预演：只读，不写库 ----------
	plan, err := runner.Plan(ctx)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(plan.Groups) != 2 {
		t.Fatalf("应折算 2 组（yingke + tingxie），实际 %d: %+v", len(plan.Groups), plan.Groups)
	}
	if len(plan.Skipped) != 1 {
		t.Fatalf("应跳过 1 条 cleared 行，实际 %d: %+v", len(plan.Skipped), plan.Skipped)
	}
	if _, _, _, _, _, found := entitlementRow(t, pool, tenantID, "yingke", "person", "official"); found {
		t.Fatalf("预演不应写目标额度")
	}

	// ---------- 2. apply ----------
	report, err := runner.Apply(ctx)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if report.Groups != 2 || report.SourceRows != 4 || report.ClearedRows != 4 {
		t.Fatalf("apply 汇总不对: %+v", report)
	}

	granted, used, rollover, balance, status, found := entitlementRow(t, pool, tenantID, "yingke", "person", "official")
	if !found || granted != "72.00" || used != "12.00" || rollover != "0.00" || balance != "60.00" || status != "active" {
		t.Fatalf("yingke.person 折算结果不对: granted=%s used=%s rollover=%s balance=%s status=%s",
			granted, used, rollover, balance, status)
	}
	// 源行：balance 清零、status=cleared、granted/used 原值保留。
	if granted, used, _, balance, status, found := entitlementRow(t, pool, tenantID, "yingke", "hour", "official"); !found ||
		granted != "12.00" || used != "2.00" || balance != "0.00" || status != "cleared" {
		t.Fatalf("yingke.hour 源行应清零保留原值: granted=%s used=%s balance=%s status=%s", granted, used, balance, status)
	}
	// tingxie：granted = 8×6 + 5 + 3 = 56；balance = 56；used = 0；状态 active（有 active 源行）。
	if granted, used, _, balance, status, found := entitlementRow(t, pool, tenantID, "tingxie", "person", "official"); !found ||
		granted != "56.00" || used != "0.00" || balance != "56.00" || status != "active" {
		t.Fatalf("tingxie.person 合并结果不对: granted=%s used=%s balance=%s status=%s", granted, used, balance, status)
	}
	// 客户总监不动。
	if _, _, _, balance, _, found := entitlementRow(t, pool, tenantID, "kehu", "hour", "official"); !found || balance != "400.00" {
		t.Fatalf("客户总监额度不应被折算，实际 balance=%s", balance)
	}
	// 流水：每个源行 1 条 usage + 1 条 grant。
	var ledgerCount int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM entitlement_ledger
WHERE tenant_id = $1 AND source = 'correction' AND idempotency_key LIKE 'switch:%'`, tenantID).Scan(&ledgerCount); err != nil {
		t.Fatalf("读折算流水失败: %v", err)
	}
	if ledgerCount != 8 {
		t.Fatalf("应写 8 条折算流水（4 源行 × usage+grant），实际 %d", ledgerCount)
	}

	// ---------- 3. 幂等：同批次再跑不重复折算 ----------
	if _, err := runner.Apply(ctx); !errors.Is(err, unitswitch.ErrNothingToDo) {
		t.Fatalf("同批次重复 apply 应返回 ErrNothingToDo，实际 %v", err)
	}
	if _, _, _, balance, _, _ := entitlementRow(t, pool, tenantID, "yingke", "person", "official"); balance != "60.00" {
		t.Fatalf("重复 apply 不应改余额，实际 %s", balance)
	}

	// ---------- 4. verify ----------
	verify, err := runner.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verify.InvariantBad != 0 {
		t.Fatalf("折算后额度应满足恒等式，异常行: %+v", verify.UnbalancedRows)
	}
	if verify.ArchiveCount != 4 {
		t.Fatalf("存档应有 4 行，实际 %d", verify.ArchiveCount)
	}
	for _, product := range verify.Products {
		if product.RemainingSources != 0 {
			t.Fatalf("%s 折叠后不应剩活跃源行，实际 %d", product.ProductCode, product.RemainingSources)
		}
	}

	// ---------- 5. rollback：源行原样恢复、目标行删除 ----------
	rollback, err := runner.Rollback(ctx)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if rollback.Restored != 4 || rollback.Groups != 2 {
		t.Fatalf("rollback 汇总不对: %+v", rollback)
	}
	if granted, used, _, balance, status, found := entitlementRow(t, pool, tenantID, "yingke", "hour", "official"); !found ||
		granted != "12.00" || used != "2.00" || balance != "10.00" || status != "active" {
		t.Fatalf("rollback 后 yingke.hour 应原样恢复: granted=%s used=%s balance=%s status=%s", granted, used, balance, status)
	}
	if _, _, _, _, _, found := entitlementRow(t, pool, tenantID, "yingke", "person", "official"); found {
		t.Fatalf("rollback 后本次新建的 yingke.person 应整行删除")
	}
	if _, _, _, balance, _, found := entitlementRow(t, pool, tenantID, "tingxie", "round", "official"); !found || balance != "3.00" {
		t.Fatalf("rollback 后 tingxie.round 应恢复 3 轮，实际 %s", balance)
	}

	// ---------- 6. 回滚后换批次可以重新折算 ----------
	second, err := unitswitch.NewRunner(pool, "test-batch-2", "unitswitch-test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := second.ForTenants(tenantID).Apply(ctx); err != nil {
		t.Fatalf("回滚后重新 apply 失败: %v", err)
	}
	if _, _, _, balance, _, _ := entitlementRow(t, pool, tenantID, "yingke", "person", "official"); balance != "60.00" {
		t.Fatalf("重新 apply 后 yingke.person 余额应为 60，实际 %s", balance)
	}

	// ---------- 7. 目标额度被消耗后禁止原样回滚 ----------
	if _, err := pool.Exec(ctx, `
UPDATE product_entitlements SET balance = balance - 10, used = used + 10
WHERE tenant_id = $1 AND product_code = 'yingke' AND unit = 'person' AND quota_type = 'official'`, tenantID); err != nil {
		t.Fatalf("模拟消耗人次失败: %v", err)
	}
	if _, err := second.ForTenants(tenantID).Rollback(ctx); !errors.Is(err, unitswitch.ErrRollbackBlocked) {
		t.Fatalf("目标额度被消耗后 rollback 应被拒绝，实际 %v", err)
	}
}

// TestUnitSwitchInventory 校验盘点包含全部单位与金额合计。
func TestUnitSwitchInventory(t *testing.T) {
	pool, tenantID := newTestPool(t)
	seedEntitlement(t, pool, tenantID, "hegui", "hour", "standard", "official", "6.00", "1.00", "0.00", "5.00", "2027-06-30", "active")

	runner, err := unitswitch.NewRunner(pool, "inventory", "unitswitch-test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	report, err := runner.Inventory(context.Background())
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	found := false
	for _, row := range report.Rows {
		if row.ProductCode == "hegui" && row.Unit == "hour" && row.QuotaType == "official" {
			found = true
			if row.Balance != "5.00" {
				t.Fatalf("盘点余额不对: %+v", row)
			}
		}
	}
	if !found {
		t.Fatalf("盘点未包含测试数据: %+v", report.Rows)
	}
}

// TestUnitSwitchSkipsHuokeHour 校验：获客旧 hour 不再进入折算（没有规则），
// 源行原样保留、按 A 方案归档作废，绝不折成任何人次/图片额度。
func TestUnitSwitchSkipsHuokeHour(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()

	seedEntitlement(t, pool, tenantID, "huoke", "hour", "standard", "official",
		"10.00", "0.00", "0.00", "10.00", "2027-06-30", "active")

	runner, err := unitswitch.NewRunner(pool, "2027huoke", "test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.Apply(ctx); !errors.Is(err, unitswitch.ErrNothingToDo) {
		t.Fatalf("获客 hour 不应进入折算（应无可折算行），实际 %v", err)
	}

	// 源行原样保留，且没有写任何流水、没有新建任何目标行。
	granted, _, _, balance, status, found := entitlementRow(t, pool, tenantID, "huoke", "hour", "official")
	if !found || granted != "10.00" || balance != "10.00" || status != "active" {
		t.Fatalf("未折算的源行不应被改动: granted=%s balance=%s status=%s", granted, balance, status)
	}
	var ledgerCount, personRows int
	if err := pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM entitlement_ledger WHERE tenant_id = $1),
       (SELECT count(*) FROM product_entitlements WHERE tenant_id = $1 AND unit <> 'hour')`,
		tenantID).Scan(&ledgerCount, &personRows); err != nil {
		t.Fatalf("读取流水/额度行失败: %v", err)
	}
	if ledgerCount != 0 || personRows != 0 {
		t.Fatalf("不应写流水或新建其他单位行: ledger=%d other_units=%d", ledgerCount, personRows)
	}
}

// TestUnitSwitchRollbackBlocksDrift 校验回滚安全阀 2：
// 折算后目标行被别的业务改过（这里模拟运营加量 +100），回滚不能整行删掉别人的额度。
func TestUnitSwitchRollbackBlocksDrift(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()

	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "official",
		"12.00", "2.00", "0.00", "10.00", "2027-06-30", "active")
	runner, err := unitswitch.NewRunner(pool, "2027drift", "test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.Apply(ctx); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	// 模拟折算之后运营又给这个人次行加了 100（加量/赠送/续费都走同一种 upsert）。
	if _, err := pool.Exec(ctx, `
UPDATE product_entitlements
SET granted = granted + 100, balance = balance + 100
WHERE tenant_id = $1 AND product_code = 'yingke' AND unit = 'person'`, tenantID); err != nil {
		t.Fatalf("模拟后续加量失败: %v", err)
	}

	if _, err := runner.Rollback(ctx); !errors.Is(err, unitswitch.ErrRollbackDrifted) {
		t.Fatalf("目标行被后续业务改过后，回滚应被 ErrRollbackDrifted 拒绝，实际 %v", err)
	}
	// 目标行仍然是加量后的值（60 人次 + 100），没有被删掉。
	_, _, _, balance, _, found := entitlementRow(t, pool, tenantID, "yingke", "person", "official")
	if !found {
		t.Fatal("目标人次行不应被删除")
	}
	if balance != "160.00" {
		t.Fatalf("目标行余额应为 60+100=160，实际 %s", balance)
	}
}
