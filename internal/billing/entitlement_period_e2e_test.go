package billing_test

// 回归测试（真实 PostgreSQL）：订单开通 / 续费写入的额度行必须挂到合同行（period_id）上。
//
// 缺陷背景：order_store.go 的 upsertGrantEntitlementSQL 与 renew_store.go 的
// upsertRenewedEntitlementSQL 原来都不写 period_id，提交后新增行是 active + NULL period；
// contract.ProductActive 用 `JOIN subscription_periods p ON p.id = e.period_id` 判产品开通，
// JOIN 不上就判「未开通」→ 门户 token 访问产品 API 一律 403。
//
// 运行方式（与仓库其它 PG 集成测试一致，未设置 DSN 时 Skip）：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang:billing_local_test@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestBillingEntitlementPeriodAttachment -count=1 -v
//
// 每个子用例自建独立租户（时间戳 id），结束只清理本租户数据，不碰其它业务数据。
// 断言口径：
//  1. 额度行 period_id 非空，且等于本次开通/续费创建或复用的 subscription_periods.id；
//  2. 提交后 contract.ProductActive = true；
//  3. 租户内不存在 active/paused + period_id IS NULL 的行，也不存在指向不存在合同期的行。

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestBillingEntitlementPeriodAttachment(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("BILLING_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set BILLING_TEST_DATABASE_URL (or TEST_DATABASE_URL) for billing PostgreSQL integration tests")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect billing test database: %v", err)
	}
	t.Cleanup(pool.Close)
	ensureStandardPlan(t, ctx, pool)

	t.Run("订单开通：额度行 period_id = 激活创建的合同行", func(t *testing.T) {
		tenantID := seedPeriodTestTenant(t, ctx, pool)
		svc := billing.NewService(billing.NewStore(pool))

		order := createAndSettleStandardOrder(t, ctx, svc, tenantID)
		if _, err := svc.ActivateOrder(ctx, order.ID, 1); err != nil {
			t.Fatalf("开通失败: %v", err)
		}

		periodID := assertSingleActivePeriod(t, ctx, pool, tenantID)
		assertEntitlementsUsePeriod(t, ctx, pool, tenantID, periodID)
		assertNoNullPeriodEntitlements(t, ctx, pool, tenantID)
		assertProductActive(t, ctx, pool, tenantID, "tingxie")
	})

	t.Run("续费：额度行 period_id = 本次续费复用的合同行", func(t *testing.T) {
		tenantID := seedPeriodTestTenant(t, ctx, pool)
		svc := billing.NewService(billing.NewStore(pool))

		order := createAndSettleStandardOrder(t, ctx, svc, tenantID)
		if _, err := svc.ActivateOrder(ctx, order.ID, 1); err != nil {
			t.Fatalf("开通失败: %v", err)
		}
		activatedPeriodID := assertSingleActivePeriod(t, ctx, pool, tenantID)

		renewOrder := createAndSettleStandardOrder(t, ctx, svc, tenantID)
		if _, err := svc.ActivateOrderWithMode(ctx, renewOrder.ID, 1, billing.ActivateModeRenew); err != nil {
			t.Fatalf("续费失败: %v", err)
		}

		// 续费复用当前 active 合同行（只顺延日期），period_id 不应改变；
		// 若实现改成「新建一条合同行」，这里会拿到新的 id，同样要求额度行跟着它。
		renewedPeriodID := assertSingleActivePeriod(t, ctx, pool, tenantID)
		if renewedPeriodID != activatedPeriodID {
			t.Logf("续费新建了合同行：开通=%d 续费=%d", activatedPeriodID, renewedPeriodID)
		}
		assertEntitlementsUsePeriod(t, ctx, pool, tenantID, renewedPeriodID)
		assertNoNullPeriodEntitlements(t, ctx, pool, tenantID)
		assertProductActive(t, ctx, pool, tenantID, "tingxie")
	})

	t.Run("续费老租户：没有合同行时新建并在同事务补齐历史 NULL 行", func(t *testing.T) {
		tenantID := seedPeriodTestTenant(t, ctx, pool)
		svc := billing.NewService(billing.NewStore(pool))

		// 模拟旧链路留下的脏数据：有 tenant_subscriptions + 额度行，但没有合同行，
		// 且额度行 period_id 为 NULL。
		if _, err := pool.Exec(ctx, `
INSERT INTO tenant_subscriptions (tenant_id, plan_id, status, started_on, expired_on)
VALUES ($1, (SELECT id FROM tenant_subscription_plans WHERE lower(code)='standard' ORDER BY id LIMIT 1),
        'active', CURRENT_DATE, (CURRENT_DATE + INTERVAL '12 months' - INTERVAL '1 day')::date)`,
			tenantID); err != nil {
			t.Fatalf("seed tenant_subscriptions: %v", err)
		}
		if _, err := pool.Exec(ctx, `
INSERT INTO product_entitlements (tenant_id, product_code, unit, edition, quota_type,
                                  granted, used, rollover_bal, balance, period_end, status, period_id)
VALUES ($1, 'tingxie', 'hour', 'standard', 'official', 5, 0, 0, 5,
        (CURRENT_DATE + INTERVAL '12 months' - INTERVAL '1 day')::date, 'active', NULL)`,
			tenantID); err != nil {
			t.Fatalf("seed legacy entitlement: %v", err)
		}

		renewOrder := createAndSettleStandardOrder(t, ctx, svc, tenantID)
		if _, err := svc.ActivateOrderWithMode(ctx, renewOrder.ID, 1, billing.ActivateModeRenew); err != nil {
			t.Fatalf("续费失败: %v", err)
		}

		periodID := assertSingleActivePeriod(t, ctx, pool, tenantID)
		assertEntitlementsUsePeriod(t, ctx, pool, tenantID, periodID)
		assertNoNullPeriodEntitlements(t, ctx, pool, tenantID)
		assertProductActive(t, ctx, pool, tenantID, "tingxie")
	})
}

// ---------- fixture ----------

var periodTestTenantSeq int

// seedPeriodTestTenant 建一个独立租户，并在 Cleanup 时删除它名下的计费数据。
func seedPeriodTestTenant(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	periodTestTenantSeq++
	tenantID := 780000000 + time.Now().UnixNano()%10_000_000 + int64(periodTestTenantSeq)
	if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, name, code) VALUES ($1, $2, $3)`,
		tenantID, "合同行归属回归租户", fmt.Sprintf("period-regression-%d", tenantID)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, statement := range []string{
			`DELETE FROM system_action_logs WHERE tenant_id = $1`,
			`DELETE FROM entitlement_ledger WHERE tenant_id = $1`,
			`DELETE FROM product_entitlements WHERE tenant_id = $1`,
			`DELETE FROM billing_orders WHERE tenant_id = $1`,
			`DELETE FROM subscription_periods WHERE tenant_id = $1`,
			`DELETE FROM tenant_subscriptions WHERE tenant_id = $1`,
			`DELETE FROM tenants WHERE id = $1`,
		} {
			if _, err := pool.Exec(cleanupCtx, statement, tenantID); err != nil {
				t.Logf("cleanup tenant %d (%s): %v", tenantID, statement, err)
			}
		}
	})
	return tenantID
}

// createAndSettleStandardOrder 录一笔 tingxie 标准单并全额回款（单产品订单只有 settled 能开通）。
func createAndSettleStandardOrder(t *testing.T, ctx context.Context, svc *billing.Service, tenantID int64) billing.Order {
	t.Helper()
	order, err := svc.CreateOrder(ctx, billing.CreateOrderRequest{
		TenantID:  tenantID,
		OrderType: billing.OrderTypeSingle,
		Items: []billing.CreateOrderItem{{
			ProductCode: "tingxie",
			Edition:     billing.EditionStandard,
			QuotaType:   billing.QuotaTypeOfficial,
			Quotas:      billing.QuantityInputs{"hour": "10", "record": "5"},
		}},
	})
	if err != nil {
		t.Fatalf("录单失败: %v", err)
	}
	paid := order.PayableAmount
	settled, err := svc.SettleOrder(ctx, order.ID, billing.SettleOrderRequest{PaidAmount: &paid}, 1)
	if err != nil {
		t.Fatalf("回款确认失败: %v", err)
	}
	return settled
}

// ---------- 断言 ----------

// assertSingleActivePeriod 断言租户恰有一条 active 合同行并返回其 id。
func assertSingleActivePeriod(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID int64) int64 {
	t.Helper()
	rows, err := pool.Query(ctx, `
SELECT id, to_char(started_on,'YYYY-MM-DD'), to_char(expired_on,'YYYY-MM-DD')
FROM subscription_periods
WHERE tenant_id = $1 AND status = 'active'`, tenantID)
	if err != nil {
		t.Fatalf("查询 active 合同行失败: %v", err)
	}
	defer rows.Close()
	var (
		ids   []int64
		dates []string
	)
	for rows.Next() {
		var (
			id            int64
			startedOn     string
			expiredOnText string
		)
		if err := rows.Scan(&id, &startedOn, &expiredOnText); err != nil {
			t.Fatalf("扫描 active 合同行失败: %v", err)
		}
		ids = append(ids, id)
		dates = append(dates, startedOn+"~"+expiredOnText)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 active 合同行失败: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("租户 %d 应恰有 1 条 active 合同行，实际 %d 条 %v %v", tenantID, len(ids), ids, dates)
	}
	return ids[0]
}

// assertEntitlementsUsePeriod 断言租户所有参与准入判定的额度行都指向给定合同行，
// 且该合同行的到期日与额度行 period_end 一致（服务期口径统一）。
func assertEntitlementsUsePeriod(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID, periodID int64) {
	t.Helper()
	var (
		rows        int
		wrongRows   int
		nullRows    int
		endMismatch int
	)
	if err := pool.QueryRow(ctx, `
SELECT count(*),
       count(*) FILTER (WHERE e.period_id IS DISTINCT FROM $2),
       count(*) FILTER (WHERE e.period_id IS NULL),
       count(*) FILTER (WHERE e.period_end IS DISTINCT FROM p.expired_on)
FROM product_entitlements e
LEFT JOIN subscription_periods p ON p.id = $2
WHERE e.tenant_id = $1
  AND (e.status = 'active' OR (e.status = 'paused' AND e.granted > 0))`,
		tenantID, periodID).Scan(&rows, &wrongRows, &nullRows, &endMismatch); err != nil {
		t.Fatalf("检查额度行 period_id 失败: %v", err)
	}
	if rows == 0 {
		t.Fatalf("租户 %d 没有可判定准入的额度行，回归用例没有覆盖到写额度路径", tenantID)
	}
	if nullRows != 0 {
		t.Fatalf("租户 %d 有 %d 行 active/paused 额度 period_id 为 NULL（应为 0）", tenantID, nullRows)
	}
	if wrongRows != 0 {
		t.Fatalf("租户 %d 有 %d 行额度 period_id 不等于合同行 %d（应为 0）", tenantID, wrongRows, periodID)
	}
	if endMismatch != 0 {
		t.Fatalf("租户 %d 有 %d 行额度 period_end 与合同行到期日不一致", tenantID, endMismatch)
	}

	// period_id 必须真的指向一条存在的合同行（不能是野指针）。
	var dangling int
	if err := pool.QueryRow(ctx, `
SELECT count(*)
FROM product_entitlements e
LEFT JOIN subscription_periods p ON p.id = e.period_id
WHERE e.tenant_id = $1 AND e.period_id IS NOT NULL AND p.id IS NULL`, tenantID).Scan(&dangling); err != nil {
		t.Fatalf("检查 period_id 指向失败: %v", err)
	}
	if dangling != 0 {
		t.Fatalf("租户 %d 有 %d 行 period_id 指向不存在的合同行", tenantID, dangling)
	}
}

// assertNoNullPeriodEntitlements 断言不存在 active/paused + period_id IS NULL 的额度行。
func assertNoNullPeriodEntitlements(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID int64) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM product_entitlements
WHERE tenant_id = $1
  AND status IN ('active', 'paused')
  AND period_id IS NULL`, tenantID).Scan(&count); err != nil {
		t.Fatalf("检查 NULL period 行失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("租户 %d 存在 %d 行 active/paused 且 period_id 为 NULL", tenantID, count)
	}
}

// assertProductActive 断言 contract.ProductActive 在提交后为 true（门户准入不再 403）。
func assertProductActive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, tenantID int64, productCode string) {
	t.Helper()
	active, err := contract.ProductActive(ctx, pool, tenantID, productCode, time.Now())
	if err != nil {
		t.Fatalf("contract.ProductActive 失败: %v", err)
	}
	if !active {
		t.Fatalf("租户 %d 产品 %s 提交后 ProductActive=false（额度行没挂上合同行）", tenantID, productCode)
	}
}
