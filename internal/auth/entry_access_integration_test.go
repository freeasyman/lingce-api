package auth

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestCheckEntryAccessGate 用真实 PostgreSQL 验证门户登录 gate：
// is_active + 合同覆盖今天 + 至少 1 个 ProductActive；老产品入口行为不变。
func TestCheckEntryAccessGate(t *testing.T) {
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
	svc := &Service{store: NewStore(pool)}

	now := time.Now()
	baseID := 970000000 + now.UnixNano()%1_000_000
	nextTenant := func(active bool, withPeriod bool, periodStatus string, addProduct bool) int64 {
		t.Helper()
		baseID++
		tenantID := baseID
		activeValue := 0
		if active {
			activeValue = 1
		}
		if _, err := pool.Exec(ctx, `
INSERT INTO tenants (id, name, code, is_active) VALUES ($1, $2, $3, $4)`,
			tenantID, "入口校验测试", "entry-gate-"+time.Now().Format("150405.000000"), activeValue); err != nil {
			t.Fatalf("seed tenant: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM product_entitlements WHERE tenant_id = $1`, tenantID)
			_, _ = pool.Exec(context.Background(), `DELETE FROM subscription_periods WHERE tenant_id = $1`, tenantID)
			_, _ = pool.Exec(context.Background(), `DELETE FROM tenants WHERE id = $1`, tenantID)
		})
		if withPeriod {
			var periodID int64
			startedOn, expiredOn := "CURRENT_DATE - 10", "CURRENT_DATE + 10"
			if periodStatus == "expired" {
				startedOn, expiredOn = "CURRENT_DATE - 20", "CURRENT_DATE - 1"
			}
			if err := pool.QueryRow(ctx, `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, contract_type)
VALUES ($1, `+startedOn+`, `+expiredOn+`, $2, 'formal')
RETURNING id`, tenantID, periodStatus).Scan(&periodID); err != nil {
				t.Fatalf("seed period: %v", err)
			}
			if addProduct {
				if _, err := pool.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance,
     period_end, status, period_id)
VALUES ($1, 'tingxie', 'person', 'standard', 'official', 100, 100, 0, 0, CURRENT_DATE + 10, 'active', $2)`,
					tenantID, periodID); err != nil {
					t.Fatalf("seed entitlement: %v", err)
				}
			}
		}
		tenant, err := svc.store.GetTenantByID(ctx, tenantID)
		if err != nil {
			t.Fatalf("GetTenantByID: %v", err)
		}
		return tenant.ID
	}
	tenant := func(id int64) *Tenant {
		t.Helper()
		item, err := svc.store.GetTenantByID(ctx, id)
		if err != nil {
			t.Fatalf("GetTenantByID: %v", err)
		}
		return item
	}

	// 门户：合同覆盖今天 + 至少 1 个 active 产品（余额 0 也算）→ 放行。
	okTenantID := nextTenant(true, true, "active", true)
	if authErr := svc.checkEntryAccess(ctx, tenant(okTenantID), now, auth.EntryPortal); authErr != nil {
		t.Fatalf("有效产品应放行门户登录，实际 %+v", authErr)
	}

	// 门户：合同覆盖今天但没有可用产品 → NO_ACTIVE_PRODUCT。
	noProductTenantID := nextTenant(true, true, "active", false)
	authErr := svc.checkEntryAccess(ctx, tenant(noProductTenantID), now, auth.EntryPortal)
	if authErr == nil || authErr.Code != "NO_ACTIVE_PRODUCT" || authErr.Status != 401 {
		t.Fatalf("无可用产品应返回 401 NO_ACTIVE_PRODUCT，实际 %+v", authErr)
	}
	if !strings.Contains(authErr.Message, "当前没有可用产品") {
		t.Fatalf("NO_ACTIVE_PRODUCT 文案不对: %q", authErr.Message)
	}

	// 门户：is_active=false（即使有有效产品）→ TENANT_INACTIVE。
	inactiveTenantID := nextTenant(false, true, "active", true)
	authErr = svc.checkEntryAccess(ctx, tenant(inactiveTenantID), now, auth.EntryPortal)
	if authErr == nil || authErr.Code != "TENANT_INACTIVE" || authErr.Message != "机构已停用，请联系灵策运营或您的专属顾问" {
		t.Fatalf("停用机构应返回 TENANT_INACTIVE + 统一文案，实际 %+v", authErr)
	}

	// 门户：从未开通（无合同行）→ NEW_PRODUCT_NOT_OPENED。
	neverTenantID := nextTenant(true, false, "", false)
	authErr = svc.checkEntryAccess(ctx, tenant(neverTenantID), now, auth.EntryPortal)
	if authErr == nil || authErr.Code != "NEW_PRODUCT_NOT_OPENED" {
		t.Fatalf("未开通机构应返回 NEW_PRODUCT_NOT_OPENED，实际 %+v", authErr)
	}

	// 门户：合同存在但已过期 → SUBSCRIPTION_EXPIRED。
	expiredTenantID := nextTenant(true, true, "expired", true)
	authErr = svc.checkEntryAccess(ctx, tenant(expiredTenantID), now, auth.EntryPortal)
	if authErr == nil || authErr.Code != "SUBSCRIPTION_EXPIRED" {
		t.Fatalf("到期合同应返回 SUBSCRIPTION_EXPIRED，实际 %+v", authErr)
	}

	// 老产品入口：新机构（无合同）不被产品 gate 拦截，与旧版一致。
	if authErr := svc.checkEntryAccess(ctx, tenant(neverTenantID), now, auth.EntryInstitution); authErr != nil {
		t.Fatalf("老产品入口不应因无产品被拒，实际 %+v", authErr)
	}
	// 老产品入口：合同覆盖今天但没有产品 → 放行。
	if authErr := svc.checkEntryAccess(ctx, tenant(noProductTenantID), now, auth.EntryInstitution); authErr != nil {
		t.Fatalf("老产品入口只看合同，实际 %+v", authErr)
	}
	// 老产品入口：停用机构同样拒绝。
	authErr = svc.checkEntryAccess(ctx, tenant(inactiveTenantID), now, auth.EntryInstitution)
	if authErr == nil || authErr.Code != "TENANT_INACTIVE" {
		t.Fatalf("老产品入口停用机构应返回 TENANT_INACTIVE，实际 %+v", authErr)
	}

	// 直接验证合同判定的口径与 gate 一致。
	if ok, err := contract.ProductActive(ctx, pool, okTenantID, "tingxie", now); err != nil || !ok {
		t.Fatalf("ProductActive(tingxie) = %v, %v; want true", ok, err)
	}
}
