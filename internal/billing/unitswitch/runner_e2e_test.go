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
	"github.com/freeasyman/lingce-api/internal/contract"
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
		_, _ = pool.Exec(ctx, `DELETE FROM subscription_periods WHERE tenant_id = $1`, tenantID)
	})
	return pool, tenantID
}

// seedPeriod 建一条覆盖今天的 active 合同行，返回 period_id。
func seedPeriod(t *testing.T, pool *pgxpool.Pool, tenantID int64) int64 {
	t.Helper()
	var periodID int64
	if err := pool.QueryRow(context.Background(), `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, source, contract_type)
VALUES ($1, CURRENT_DATE - 30, CURRENT_DATE + 365, 'active', 'manual', 'formal')
RETURNING id`, tenantID).Scan(&periodID); err != nil {
		t.Fatalf("seed subscription period: %v", err)
	}
	return periodID
}

// seedEntitlement 建一行额度（金额用字符串，直接落 NUMERIC）；periodID 为 nil 表示源行没有 period_id。
func seedEntitlement(t *testing.T, pool *pgxpool.Pool, tenantID int64, productCode, unit, edition, quotaType string,
	granted, used, rollover, balance, periodEnd, status string, periodID *int64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status, period_id)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric, $10::date, $11, $12)`,
		tenantID, productCode, unit, edition, quotaType, granted, used, rollover, balance, periodEnd, status, periodID); err != nil {
		t.Fatalf("seed entitlement %s/%s: %v", productCode, unit, err)
	}
}

// entitlementPeriodID 读一行额度的 period_id（NULL 返回 nil）。
func entitlementPeriodID(t *testing.T, pool *pgxpool.Pool, tenantID int64, productCode, unit, quotaType string) *int64 {
	t.Helper()
	var periodID *int64
	err := pool.QueryRow(context.Background(), `
SELECT period_id FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND quota_type = $4`,
		tenantID, productCode, unit, quotaType).Scan(&periodID)
	if err != nil {
		t.Fatalf("read entitlement period_id %s/%s: %v", productCode, unit, err)
	}
	return periodID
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
	periodID := seedPeriod(t, pool, tenantID)

	// yingke：12 小时发放用了 2 小时，余 10 小时 → 60 人次余量、72 人次发放。
	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "official", "12.00", "2.00", "0.00", "10.00", "2027-06-30", "active", &periodID)
	// tingxie：hour 8 小时 + record 5 份 + round 3 轮 → 合并成一行 person。
	seedEntitlement(t, pool, tenantID, "tingxie", "hour", "standard", "official", "8.00", "0.00", "0.00", "8.00", "2027-06-30", "active", &periodID)
	seedEntitlement(t, pool, tenantID, "tingxie", "record", "standard", "official", "5.00", "0.00", "0.00", "5.00", "2027-06-30", "active", &periodID)
	seedEntitlement(t, pool, tenantID, "tingxie", "round", "standard", "official", "3.00", "0.00", "0.00", "3.00", "2027-06-30", "paused", &periodID)
	// 已清零的 hour 行：不折算、保留痕迹。
	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "trial", "0.00", "0.00", "0.00", "0.00", "2026-12-01", "cleared", nil)
	// 客户总监：另案不动。
	seedEntitlement(t, pool, tenantID, "kehu", "hour", "standard", "official", "400.00", "0.00", "0.00", "400.00", "2027-06-30", "active", &periodID)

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
	// 折算新建的行必须继承源行的 period_id；否则 ProductActive 的 JOIN 失败 → 门户 403。
	for _, product := range []string{"yingke", "tingxie"} {
		got := entitlementPeriodID(t, pool, tenantID, product, "person", "official")
		if got == nil || *got != periodID {
			t.Fatalf("%s.person 的 period_id 应继承源行 %d，实际 %v", product, periodID, got)
		}
		active, err := contract.ProductActive(ctx, pool, tenantID, product, time.Now())
		if err != nil {
			t.Fatalf("ProductActive(%s): %v", product, err)
		}
		if !active {
			t.Fatalf("折算后 %s 的 ProductActive 应为 true（period_id 缺失会让产品被判未开通）", product)
		}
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
	if verify.NullPeriodRows != 0 {
		t.Fatalf("不应存在 active/paused 且 period_id 为 NULL 的额度行: %+v", verify.NullPeriodSample)
	}
	if verify.ProductActiveBad != 0 {
		t.Fatalf("受影响 (tenant, product) 的 ProductActive 应全部为 true: %+v", verify.ProductActiveSample)
	}
	if err := verify.Validate(); err != nil {
		t.Fatalf("verify 发布断言应通过: %v", err)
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
	periodID := seedPeriod(t, pool, tenantID)
	seedEntitlement(t, pool, tenantID, "hegui", "hour", "standard", "official", "6.00", "1.00", "0.00", "5.00", "2027-06-30", "active", &periodID)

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

	periodID := seedPeriod(t, pool, tenantID)
	seedEntitlement(t, pool, tenantID, "huoke", "hour", "standard", "official",
		"10.00", "0.00", "0.00", "10.00", "2027-06-30", "active", &periodID)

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

	periodID := seedPeriod(t, pool, tenantID)
	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "official",
		"12.00", "2.00", "0.00", "10.00", "2027-06-30", "active", &periodID)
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

// TestUnitSwitchFallsBackToActivePeriod 校验兜底 2：源行没有 period_id，但租户有当前有效的
// 合同时，目标人次行挂到该租户当前有效的 subscription_periods.id，而不是写 NULL。
func TestUnitSwitchFallsBackToActivePeriod(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()
	periodID := seedPeriod(t, pool, tenantID)

	seedEntitlement(t, pool, tenantID, "suifang", "hour", "standard", "official",
		"10.00", "0.00", "0.00", "10.00", "2027-06-30", "active", nil)

	runner, err := unitswitch.NewRunner(pool, "fallback", "test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.ForTenants(tenantID).Apply(ctx); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	got := entitlementPeriodID(t, pool, tenantID, "suifang", "person", "official")
	if got == nil || *got != periodID {
		t.Fatalf("源行无 period_id 时应兜底挂到租户当前有效合同 %d，实际 %v", periodID, got)
	}
	active, err := contract.ProductActive(ctx, pool, tenantID, "suifang", time.Now())
	if err != nil {
		t.Fatalf("ProductActive: %v", err)
	}
	if !active {
		t.Fatal("兜底挂 period_id 后 ProductActive 应为 true")
	}
}

// TestUnitSwitchRejectsMissingPeriod 校验：源行没有 period_id、租户也没有当前有效合同时，
// 迁移整批拒绝并报错——不产生 NULL period_id 的行、不写流水、不改源行。
func TestUnitSwitchRejectsMissingPeriod(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()

	// 两个产品各一条 hour 行，租户一条 subscription_periods 都没有。
	seedEntitlement(t, pool, tenantID, "hegui", "hour", "standard", "official",
		"6.00", "1.00", "0.00", "5.00", "2027-06-30", "active", nil)
	seedEntitlement(t, pool, tenantID, "tingxie", "hour", "standard", "official",
		"8.00", "0.00", "0.00", "8.00", "2027-06-30", "active", nil)

	runner, err := unitswitch.NewRunner(pool, "noperiod", "test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	runner = runner.ForTenants(tenantID)

	// 预演阶段就应报错（提前暴露，不等到写库）。
	if _, err := runner.Plan(ctx); !errors.Is(err, unitswitch.ErrMissingPeriod) {
		t.Fatalf("Plan 应返回 ErrMissingPeriod，实际 %v", err)
	}
	if _, err := runner.Apply(ctx); !errors.Is(err, unitswitch.ErrMissingPeriod) {
		t.Fatalf("Apply 应整批拒绝并返回 ErrMissingPeriod，实际 %v", err)
	}

	// 源行本来就是 2 条 hour（period_id 为 NULL），拒绝后不应新增任何额度行，
	// 更不应出现 NULL period_id 的非 hour 行（即折算目标行）。
	var totalRows, personRows, nullTargetRows, ledgerRows, archiveRows int
	if err := pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM product_entitlements WHERE tenant_id = $1),
       (SELECT count(*) FROM product_entitlements WHERE tenant_id = $1 AND unit = 'person'),
       (SELECT count(*) FROM product_entitlements WHERE tenant_id = $1 AND period_id IS NULL AND unit <> 'hour'),
       (SELECT count(*) FROM entitlement_ledger WHERE tenant_id = $1),
       (SELECT count(*) FROM product_entitlements_unit_switch_archive WHERE tenant_id = $1)`,
		tenantID).Scan(&totalRows, &personRows, &nullTargetRows, &ledgerRows, &archiveRows); err != nil {
		t.Fatalf("读取拒绝后的库状态失败: %v", err)
	}
	if totalRows != 2 || personRows != 0 || nullTargetRows != 0 {
		t.Fatalf("拒绝后不应产生目标行/NULL period 行：rows=%d person=%d null_target=%d",
			totalRows, personRows, nullTargetRows)
	}
	if ledgerRows != 0 || archiveRows != 0 {
		t.Fatalf("拒绝后不应写流水/存档：ledger=%d archive=%d", ledgerRows, archiveRows)
	}
	// 源行原样保留。
	if granted, _, _, balance, status, found := entitlementRow(t, pool, tenantID, "hegui", "hour", "official"); !found ||
		granted != "6.00" || balance != "5.00" || status != "active" {
		t.Fatalf("拒绝后源行不应被改动: granted=%s balance=%s status=%s", granted, balance, status)
	}
}

// TestUnitSwitchVerifyBlocksNullPeriod 校验 verify 的两条发布断言确实能抓住原缺陷：
// 把折算后的目标行 period_id 改回 NULL（复现 bug 现场），verify 必须报告并阻断。
func TestUnitSwitchVerifyBlocksNullPeriod(t *testing.T) {
	pool, tenantID := newTestPool(t)
	ctx := context.Background()
	periodID := seedPeriod(t, pool, tenantID)

	seedEntitlement(t, pool, tenantID, "yingke", "hour", "standard", "official",
		"12.00", "2.00", "0.00", "10.00", "2027-06-30", "active", &periodID)
	runner, err := unitswitch.NewRunner(pool, "verifygate", "test")
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if _, err := runner.ForTenants(tenantID).Apply(ctx); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// 复现原缺陷现场：新行 period_id 为 NULL。
	if _, err := pool.Exec(ctx, `
UPDATE product_entitlements SET period_id = NULL
WHERE tenant_id = $1 AND product_code = 'yingke' AND unit = 'person'`, tenantID); err != nil {
		t.Fatalf("模拟 period_id 丢失: %v", err)
	}
	// 缺陷现场里 ProductActive 必然为 false（这就是 403 的根因），先确认前提成立。
	if active, err := contract.ProductActive(ctx, pool, tenantID, "yingke", time.Now()); err != nil || active {
		t.Fatalf("前提不成立：period_id 为 NULL 时 ProductActive 应为 false，实际 active=%v err=%v", active, err)
	}

	verify, err := runner.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if verify.NullPeriodRows == 0 {
		t.Fatalf("verify 应报告 period_id 为 NULL 的行: %+v", verify)
	}
	if verify.ProductActiveBad == 0 {
		t.Fatalf("verify 应报告 ProductActive 为 false 的 (tenant, product): %+v", verify)
	}
	if err := verify.Validate(); err == nil {
		t.Fatal("verify.Validate 应返回错误（发布阻断）")
	}
}
