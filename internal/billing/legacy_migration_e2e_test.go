package billing_test

// 存量客户迁移集成测试（真实 PostgreSQL）。
//
// 覆盖：旧订阅读取（含缺列回退口径由单测 SQL 表达式保证）→ 迁移（合同行日期=旧日期、
// 额度=折算值、流水幂等键、同一次调用勾多产品）→ 迁移后再调 migrate-legacy
// （同产品/新产品）均 409「该机构已完成迁移，如需增加产品请使用加产品」且数据不动 →
// 正常开通的 formal active 再迁同样 409 → 开通正式被拦 409 →
// 试用中/暂停中/旧订阅过期分别 409 → 旧系统（tenant_subscriptions / tenants.valid_*）不被改动。

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// todayUTC 与 service 的 today() 同口径（UTC 零点），避免跨午夜跑挂。
func todayUTC() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// seedLegacySubscription 给租户写一条旧系统订阅（started_on/expired_on + 旧列同值）。
// tenant_subscriptions.plan_id 有外键：先补一条本用例专属套餐行，结束随用例清理。
func (e *billingTestEnv) seedLegacySubscription(tenantID int64, startedOn, expiredOn string) {
	e.t.Helper()
	var planID int64
	if err := e.pool.QueryRow(e.ctx, `
INSERT INTO tenant_subscription_plans (code, name, duration_days, created_at, updated_at)
VALUES ($1, $1, 365, NOW(), NOW())
ON CONFLICT (code) DO UPDATE SET updated_at = NOW()
RETURNING id`, "legacy-migration-plan-"+e.suffix).Scan(&planID); err != nil {
		e.t.Fatalf("写入套餐行失败: %v", err)
	}
	e.t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DELETE FROM tenant_subscription_plans WHERE code = $1`, "legacy-migration-plan-"+e.suffix)
	})
	if _, err := e.pool.Exec(e.ctx, `
INSERT INTO tenant_subscriptions (tenant_id, plan_id, status, started_on, expired_on, start_date, end_date, created_at, updated_at)
SELECT $1, $2, 'active', $3::date, $4::date, $3::timestamp, $4::timestamp, NOW(), NOW()`,
		tenantID, planID, startedOn, expiredOn); err != nil {
		e.t.Fatalf("写入旧系统订阅失败: %v", err)
	}
}

func TestLegacyMigrationLifecycle(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx

	channelName, salesName := env.seedChannelWithSales("迁移")
	institution := env.createInstitution("迁移测试门诊", "口腔", []string{"口腔科"}, channelName, salesName)

	today := todayUTC()
	legacyStart := "2026-03-15"
	legacyEnd := today.AddDate(0, 0, 94).Format("2006-01-02") // 剩余 94 + 1 = 95 天

	// 1. 无旧订阅 → GET null
	legacy, err := env.svc.GetLegacySubscription(ctx, institution.ID, env.adminID)
	if err != nil {
		t.Fatalf("读旧订阅失败: %v", err)
	}
	if legacy != nil {
		t.Fatalf("没有旧订阅应返回 null，实际 %+v", legacy)
	}
	// 无旧订阅 → 迁移 409
	if _, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{ProductCodes: []string{"tingxie"}}, env.adminID); err == nil {
		t.Fatal("没有旧订阅时迁移应被拒绝")
	} else if !strings.Contains(err.Error(), "旧系统订阅不存在或已到期") {
		t.Fatalf("无旧订阅的报错文案不对: %v", err)
	}

	// 2. 写入旧订阅（起 2026-03-15 止 今天+94）
	env.seedLegacySubscription(institution.ID, legacyStart, legacyEnd)
	legacy, err = env.svc.GetLegacySubscription(ctx, institution.ID, env.adminID)
	if err != nil {
		t.Fatalf("读旧订阅失败: %v", err)
	}
	if legacy == nil || legacy.StartedOn != legacyStart || legacy.ExpiredOn != legacyEnd {
		t.Fatalf("旧订阅读回不对: %+v（期望 %s ~ %s）", legacy, legacyStart, legacyEnd)
	}
	// 迁移前的 tenants.valid_to（建档默认值），迁移后必须保持不变。
	var validToBefore *string
	if err := env.pool.QueryRow(ctx, `SELECT to_char(valid_to,'YYYY-MM-DD') FROM tenants WHERE id = $1`, institution.ID).Scan(&validToBefore); err != nil {
		t.Fatalf("读 tenants.valid_to 失败: %v", err)
	}

	// 3. 迁移 tingxie + yingke：95 天折算
	//    tingxie: record 2500→651, round 5000→1301, hour 400→104
	//    yingke:  hour 400→104
	migrated, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{
		ProductCodes: []string{"tingxie", "yingke"},
	}, env.adminID)
	if err != nil {
		t.Fatalf("存量迁移失败: %v", err)
	}
	if !migrated.Open || migrated.Mode != "formal" {
		t.Fatalf("迁移后应已开通正式: open=%v mode=%s", migrated.Open, migrated.Mode)
	}
	if migrated.Start != legacyStart || migrated.End != legacyEnd {
		t.Fatalf("迁移后有效期应与旧系统一致: %s ~ %s（实际 %s ~ %s）", legacyStart, legacyEnd, migrated.Start, migrated.End)
	}
	if got := string(migrated.Products["tingxie"]["record"].Granted); got != "651.00" {
		t.Fatalf("tingxie.record 应发 651（2500×95/365 四舍五入），实际 %s", got)
	}
	if got := string(migrated.Products["tingxie"]["round"].Granted); got != "1301.00" {
		t.Fatalf("tingxie.round 应发 1301（5000×95/365 四舍五入），实际 %s", got)
	}
	if got := string(migrated.Products["tingxie"]["hour"].Granted); got != "104.00" {
		t.Fatalf("tingxie.hour 应发 104（400×95/365 四舍五入），实际 %s", got)
	}
	if got := string(migrated.Products["yingke"]["hour"].Granted); got != "104.00" {
		t.Fatalf("yingke.hour 应发 104，实际 %s", got)
	}
	if len(migrated.Receivables) != 0 {
		t.Fatalf("迁移不建订单、不应有应收，实际 %+v", migrated.Receivables)
	}

	// 4. 数据库核对：合同行日期=旧日期、额度行、流水幂等键、不建订单
	var periodType, periodStatus, periodStarted, periodEnded, periodSource string
	if err := env.pool.QueryRow(ctx, `
SELECT contract_type, status, to_char(started_on,'YYYY-MM-DD'), to_char(expired_on,'YYYY-MM-DD'), source
FROM subscription_periods WHERE tenant_id = $1 AND status = 'active'`, institution.ID).
		Scan(&periodType, &periodStatus, &periodStarted, &periodEnded, &periodSource); err != nil {
		t.Fatalf("读迁移合同行失败: %v", err)
	}
	if periodType != "formal" || periodStatus != "active" || periodStarted != legacyStart || periodEnded != legacyEnd || periodSource != "legacy_migration" {
		t.Fatalf("迁移合同行不对: type=%s status=%s %s~%s source=%s", periodType, periodStatus, periodStarted, periodEnded, periodSource)
	}
	var orderCount int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM billing_orders WHERE tenant_id = $1`, institution.ID).Scan(&orderCount); err != nil {
		t.Fatalf("读订单数失败: %v", err)
	}
	if orderCount != 0 {
		t.Fatalf("迁移不应建订单，实际 %d 张", orderCount)
	}
	var ledgerCount int
	if err := env.pool.QueryRow(ctx, `
SELECT count(*) FROM entitlement_ledger
WHERE tenant_id = $1 AND type = 'grant' AND source = 'legacy_migration'`, institution.ID).Scan(&ledgerCount); err != nil {
		t.Fatalf("读迁移流水数失败: %v", err)
	}
	if ledgerCount != 4 {
		t.Fatalf("迁移应写 4 条流水（tingxie 3 单位 + yingke 1 单位），实际 %d", ledgerCount)
	}
	var keyExists bool
	if err := env.pool.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM entitlement_ledger
    WHERE tenant_id = $1 AND idempotency_key = $2
)`, institution.ID, "legacy:"+itoa(institution.ID)+":tingxie:record").Scan(&keyExists); err != nil {
		t.Fatalf("读幂等键失败: %v", err)
	}
	if !keyExists {
		t.Fatalf("流水幂等键应为 legacy:<租户>:<产品>:<单位>")
	}
	var reason string
	if err := env.pool.QueryRow(ctx, `
SELECT reason FROM entitlement_ledger
WHERE tenant_id = $1 AND idempotency_key = $2`, institution.ID, "legacy:"+itoa(institution.ID)+":tingxie:record").Scan(&reason); err != nil {
		t.Fatalf("读流水原因失败: %v", err)
	}
	if reason != "存量迁移（剩余 95 天）" {
		t.Fatalf("流水原因应为「存量迁移（剩余 95 天）」，实际 %q", reason)
	}
	var entitlementUsed, entitlementPeriodEnd string
	if err := env.pool.QueryRow(ctx, `
SELECT used::text, to_char(period_end,'YYYY-MM-DD') FROM product_entitlements
WHERE tenant_id = $1 AND product_code = 'tingxie' AND unit = 'record'
  AND edition = 'standard' AND quota_type = 'official'`, institution.ID).Scan(&entitlementUsed, &entitlementPeriodEnd); err != nil {
		t.Fatalf("读额度行失败: %v", err)
	}
	if entitlementUsed != "0.00" || entitlementPeriodEnd != legacyEnd {
		t.Fatalf("额度行不对: used=%s period_end=%s（期望 used=0 period_end=%s）", entitlementUsed, entitlementPeriodEnd, legacyEnd)
	}

	// 5. 旧系统只读：tenant_subscriptions / tenants.valid_* 未被改动
	var subExpired, tenantValidTo *string
	if err := env.pool.QueryRow(ctx, `
SELECT to_char(expired_on,'YYYY-MM-DD') FROM tenant_subscriptions WHERE tenant_id = $1`, institution.ID).Scan(&subExpired); err != nil {
		t.Fatalf("读 tenant_subscriptions 失败: %v", err)
	}
	if subExpired == nil || *subExpired != legacyEnd {
		t.Fatalf("迁移不应改 tenant_subscriptions.expired_on: %v", subExpired)
	}
	if err := env.pool.QueryRow(ctx, `SELECT to_char(valid_to,'YYYY-MM-DD') FROM tenants WHERE id = $1`, institution.ID).Scan(&tenantValidTo); err != nil {
		t.Fatalf("读 tenants.valid_to 失败: %v", err)
	}
	if (tenantValidTo == nil) != (validToBefore == nil) ||
		(tenantValidTo != nil && *tenantValidTo != *validToBefore) {
		t.Fatalf("迁移不应改 tenants.valid_to：%v → %v", ptrText(validToBefore), ptrText(tenantValidTo))
	}

	// 6. 重复迁移同一产品 → 409（迁移是一次性动作，不允许 0 元补迁）
	//    且数据保持原样：额度不重复加、流水不重复写、合同行不重建。
	again, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{
		ProductCodes: []string{"tingxie", "yingke"},
	}, env.adminID)
	if err == nil {
		t.Fatalf("重复迁移同一产品应被拒绝，实际成功: %+v", again)
	}
	if !strings.Contains(err.Error(), "该机构已完成迁移，如需增加产品请使用加产品") {
		t.Fatalf("重复迁移的报错文案不对: %v", err)
	}
	if got := string(migrated.Products["tingxie"]["record"].Granted); got != "651.00" {
		t.Fatalf("重复迁移不应重复加额度，tingxie.record 应为 651，实际 %s", got)
	}
	var ledgerAfterRepeat int
	if err := env.pool.QueryRow(ctx, `
SELECT count(*) FROM entitlement_ledger
WHERE tenant_id = $1 AND source = 'legacy_migration'`, institution.ID).Scan(&ledgerAfterRepeat); err != nil {
		t.Fatalf("读重复迁移后流水数失败: %v", err)
	}
	if ledgerAfterRepeat != ledgerCount {
		t.Fatalf("重复迁移不应新增流水: %d → %d", ledgerCount, ledgerAfterRepeat)
	}
	var periodCount int
	if err := env.pool.QueryRow(ctx, `
SELECT count(*) FROM subscription_periods
WHERE tenant_id = $1 AND contract_type = 'formal'`, institution.ID).Scan(&periodCount); err != nil {
		t.Fatalf("读合同行数失败: %v", err)
	}
	if periodCount != 1 {
		t.Fatalf("重复迁移不应新建合同行，实际 %d 条", periodCount)
	}

	// 7. 再迁新产品 → 同样 409：之后加产品一律走「加产品」，不存在 0 元补迁。
	third, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{
		ProductCodes: []string{"suifang"},
	}, env.adminID)
	if err == nil {
		t.Fatalf("再迁新产品应被拒绝，实际成功: %+v", third)
	}
	if !strings.Contains(err.Error(), "该机构已完成迁移，如需增加产品请使用加产品") {
		t.Fatalf("再迁新产品的报错文案不对: %v", err)
	}
	var suifangCount int
	if err := env.pool.QueryRow(ctx, `
SELECT count(*) FROM product_entitlements
WHERE tenant_id = $1 AND product_code = 'suifang'`, institution.ID).Scan(&suifangCount); err != nil {
		t.Fatalf("读 suifang 额度失败: %v", err)
	}
	if suifangCount != 0 {
		t.Fatalf("被拒绝的补迁不应发额度，suifang 额度行 %d 条", suifangCount)
	}

	// 8. 正常开通（非迁移来源）的 formal active 机构再迁 → 同样 409（统一防呆文案）。
	otherChannel, otherSales := env.seedChannelWithSales("正常开通")
	otherInstitution := env.createInstitution("正常开通门诊", "口腔", []string{"口腔科"}, otherChannel, otherSales)
	env.seedLegacySubscription(otherInstitution.ID, legacyStart, legacyEnd)
	env.activateFormalUnpaid(otherInstitution.ID, "yingke")
	if _, err := env.svc.MigrateLegacy(ctx, otherInstitution.ID, billing.MigrateLegacyRequest{
		ProductCodes: []string{"kehu"},
	}, env.adminID); err == nil {
		t.Fatal("已在新系统生效（正常开通）的机构再迁移应被拒绝")
	} else if !strings.Contains(err.Error(), "该机构已完成迁移，如需增加产品请使用加产品") {
		t.Fatalf("正常开通机构的报错文案不对: %v", err)
	}

	// 9. 对已迁移机构走开通正式 → 409（防呆）
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"kehu"},
		EndDate:      today.AddDate(1, 0, 0).Format("2006-01-02"),
		Payment:      billing.ActivationPayment{Mode: "unpaid"},
	}, env.adminID); err == nil {
		t.Fatal("已迁移机构走开通正式应被拦截")
	} else if !strings.Contains(err.Error(), "该机构已有生效中的正式合同，请使用续期或加产品") {
		t.Fatalf("开通正式防呆文案不对: %v", err)
	}
}

func TestLegacyMigrationGuards(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx

	today := todayUTC()

	t.Run("旧订阅已过期", func(t *testing.T) {
		channelName, salesName := env.seedChannelWithSales("过期")
		institution := env.createInstitution("过期订阅门诊", "口腔", []string{"口腔科"}, channelName, salesName)
		env.seedLegacySubscription(institution.ID, "2026-01-01", today.AddDate(0, 0, -1).Format("2006-01-02"))
		legacy, err := env.svc.GetLegacySubscription(ctx, institution.ID, env.adminID)
		if err != nil {
			t.Fatalf("读旧订阅失败: %v", err)
		}
		if legacy != nil {
			t.Fatalf("旧订阅已到期应返回 null，实际 %+v", legacy)
		}
		if _, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{ProductCodes: []string{"tingxie"}}, env.adminID); err == nil {
			t.Fatal("旧订阅已到期迁移应被拒绝")
		} else if !strings.Contains(err.Error(), "旧系统订阅不存在或已到期") {
			t.Fatalf("旧订阅到期的报错文案不对: %v", err)
		}
	})

	t.Run("试用中", func(t *testing.T) {
		channelName, salesName := env.seedChannelWithSales("试用")
		institution := env.createInstitution("试用门诊", "口腔", []string{"口腔科"}, channelName, salesName)
		env.seedLegacySubscription(institution.ID, "2026-03-15", today.AddDate(0, 0, 30).Format("2006-01-02"))
		if _, err := env.svc.ActivateTrial(ctx, institution.ID, billing.TrialActivationRequest{
			ProductCodes: []string{"tingxie"}, Days: 14,
		}, env.adminID); err != nil {
			t.Fatalf("开通试用失败: %v", err)
		}
		if _, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{ProductCodes: []string{"tingxie"}}, env.adminID); err == nil {
			t.Fatal("试用中机构迁移应被拒绝")
		} else if !strings.Contains(err.Error(), "试用中的机构请先转正式") {
			t.Fatalf("试用中机构的报错文案不对: %v", err)
		}
	})

	t.Run("已暂停", func(t *testing.T) {
		channelName, salesName := env.seedChannelWithSales("暂停")
		institution := env.createInstitution("暂停门诊", "口腔", []string{"口腔科"}, channelName, salesName)
		env.seedLegacySubscription(institution.ID, "2026-03-15", today.AddDate(0, 0, 30).Format("2006-01-02"))
		env.activateFormalUnpaid(institution.ID, "tingxie")
		if _, err := env.svc.SuspendInstitution(ctx, institution.ID, billing.SuspendRequest{Reason: "测试暂停"}, env.adminID); err != nil {
			t.Fatalf("暂停失败: %v", err)
		}
		if _, err := env.svc.MigrateLegacy(ctx, institution.ID, billing.MigrateLegacyRequest{ProductCodes: []string{"tingxie"}}, env.adminID); err == nil {
			t.Fatal("暂停中机构迁移应被拒绝")
		} else if !strings.Contains(err.Error(), "暂停中的机构请先恢复") {
			t.Fatalf("暂停中机构的报错文案不对: %v", err)
		}
	})
}

// itoa 只是 int64 → string 的简写（测试断言幂等键用）。
func itoa(value int64) string {
	return strconv.FormatInt(value, 10)
}

// ptrText 把 *string 转成可打印文本（断言对比用）。
func ptrText(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}
