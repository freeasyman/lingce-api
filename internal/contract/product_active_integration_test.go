package contract

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestProductActiveCriteria 在真实 PostgreSQL 上钉死产品有效判定的唯一口径：
// 合同覆盖今天 + active 行 + effective_from 已到 + period_end 未过。
// 余额 0 仍是已开通；cleared/expired/未生效/合同过期都不算；paused 行不再算已开通。
func TestProductActiveCriteria(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("BILLING_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set BILLING_TEST_DATABASE_URL (or TEST_DATABASE_URL) for PostgreSQL integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	defer pool.Close()

	now := time.Now()
	tenantID := 960000000 + now.UnixNano()%1_000_000
	insertTenant := func(id int64, code string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO tenants (id, name, code) VALUES ($1, $2, $3)`,
			id, "ProductActive 测试", code); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM product_entitlements WHERE tenant_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM subscription_periods WHERE tenant_id = $1`, id)
			_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, id)
		})
	}
	insertPeriod := func(tenantID int64) int64 {
		t.Helper()
		var periodID int64
		if err := pool.QueryRow(ctx, `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, contract_type)
VALUES ($1, CURRENT_DATE - 10, CURRENT_DATE + 10, 'active', 'formal')
RETURNING id`, tenantID).Scan(&periodID); err != nil {
			t.Fatalf("seed period: %v", err)
		}
		return periodID
	}
	insertEntitlement := func(tenantID, periodID int64, product, status, balance string, effectiveFrom *time.Time, periodEnd time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance,
     period_end, status, period_id, effective_from)
VALUES ($1, $2, 'person', 'standard', 'official', 100, 100 - $3::numeric, 0, $3::numeric, $4::date, $5, $6, $7::date)`,
			tenantID, product, balance, periodEnd, status, periodID, effectiveFrom); err != nil {
			t.Fatalf("seed entitlement %s: %v", product, err)
		}
	}

	tenantID = 960000000 + now.UnixNano()%1_000_000
	insertTenant(tenantID, fmt.Sprintf("contract-product-active-%d", tenantID))
	periodID := insertPeriod(tenantID)
	future := now.AddDate(0, 0, 1)
	validEnd := now.AddDate(0, 0, 10)

	insertEntitlement(tenantID, periodID, "p_active", "active", "0", nil, validEnd) // 余额 0 仍有效
	insertEntitlement(tenantID, periodID, "p_cleared", "cleared", "100", nil, validEnd)
	insertEntitlement(tenantID, periodID, "p_expired", "expired", "100", nil, validEnd)
	insertEntitlement(tenantID, periodID, "p_future", "active", "100", &future, validEnd)
	insertEntitlement(tenantID, periodID, "p_past_end", "active", "100", nil, now.AddDate(0, 0, -1))
	insertEntitlement(tenantID, periodID, "p_paused", "paused", "100", nil, validEnd)

	cases := []struct {
		product string
		want    bool
	}{
		{"p_active", true},
		{"p_cleared", false},
		{"p_expired", false},
		{"p_future", false},
		{"p_past_end", false},
		{"p_paused", false}, // 旧的 paused 分支必须已删除
		{"p_never", false},
	}
	for _, tc := range cases {
		got, err := ProductActive(ctx, pool, tenantID, tc.product, now)
		if err != nil {
			t.Fatalf("ProductActive(%s): %v", tc.product, err)
		}
		if got != tc.want {
			t.Fatalf("ProductActive(%s) = %v, want %v", tc.product, got, tc.want)
		}
	}
	if got, err := AnyProductActive(ctx, pool, tenantID, now); err != nil || !got {
		t.Fatalf("AnyProductActive = %v, %v; want true", got, err)
	}

	// 只有 trial active 行的机构也算有可用产品（trial 不参与 openedEver，但 ProductActive 不看 quota_type）。
	trialTenantID := tenantID + 1
	insertTenant(trialTenantID, fmt.Sprintf("contract-product-active-trial-%d", trialTenantID))
	trialPeriodID := insertPeriod(trialTenantID)
	if _, err := pool.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance,
     period_end, status, period_id)
VALUES ($1, 'p_trial', 'person', 'trial', 'trial', 10, 0, 0, 10, CURRENT_DATE + 10, 'active', $2)`,
		trialTenantID, trialPeriodID); err != nil {
		t.Fatalf("seed trial entitlement: %v", err)
	}
	if got, err := ProductActive(ctx, pool, trialTenantID, "p_trial", now); err != nil || !got {
		t.Fatalf("trial active ProductActive = %v, %v; want true", got, err)
	}

	// 合同不覆盖今天：即使有 active 行也不能算产品有效。
	if _, err := pool.Exec(ctx, `
UPDATE subscription_periods
SET started_on = CURRENT_DATE - 20, expired_on = CURRENT_DATE - 1
WHERE id = $1`, periodID); err != nil {
		t.Fatalf("expire contract: %v", err)
	}
	if got, err := ProductActive(ctx, pool, tenantID, "p_active", now); err != nil || got {
		t.Fatalf("合同过期后 ProductActive = %v, %v; want false", got, err)
	}
	if got, err := AnyProductActive(ctx, pool, tenantID, now); err != nil || got {
		t.Fatalf("合同过期后 AnyProductActive = %v, %v; want false", got, err)
	}

	// 合同有效但只有 paused/cleared 行：AnyProductActive=false（登录 gate 应拒绝）。
	emptyTenantID := tenantID + 2
	insertTenant(emptyTenantID, fmt.Sprintf("contract-product-active-empty-%d", emptyTenantID))
	emptyPeriodID := insertPeriod(emptyTenantID)
	insertEntitlement(emptyTenantID, emptyPeriodID, "p_paused", "paused", "100", nil, validEnd)
	if got, err := AnyProductActive(ctx, pool, emptyTenantID, now); err != nil || got {
		t.Fatalf("只有 paused 行时 AnyProductActive = %v, %v; want false", got, err)
	}
}
