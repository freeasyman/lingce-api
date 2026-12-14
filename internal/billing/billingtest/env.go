// Package billingtest 提供真实 PostgreSQL 上的计费测试环境，仅供测试使用。
//
// 第 3 批的 e2e 需要「产品扣费点 + 真实 billing.Service + 真实额度/流水表」一起跑：
// 产品包不能反向依赖 billing 的测试文件，所以把建租户、发额度、读流水这几步收敛到
// 这个窄包里，避免每个产品包各写一份 SQL。
//
// 未设置 BILLING_TEST_DATABASE_URL / TEST_DATABASE_URL 时 New 直接 Skip。
package billingtest

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Env 是一次 e2e 的隔离环境：独立租户 + 真实 Service + 连接池。
type Env struct {
	T        *testing.T
	Ctx      context.Context
	Pool     *pgxpool.Pool
	Service  *billing.Service
	TenantID int64
}

var tenantSeq atomic.Int64

// New 连接测试库、建一个独立租户，并在 Cleanup 时删除该租户的全部数据。
func New(t *testing.T) *Env {
	t.Helper()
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

	tenantID := 900000000 + time.Now().UnixNano()%1_000_000 + tenantSeq.Add(1)
	if _, err := pool.Exec(ctx, `
INSERT INTO tenants (id, name, code) VALUES ($1, $2, $3)`,
		tenantID, "第3批扣费点e2e租户", fmt.Sprintf("batch3-e2e-%d", tenantID)); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	env := &Env{T: t, Ctx: ctx, Pool: pool, Service: billing.NewService(billing.NewStore(pool)), TenantID: tenantID}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, sql := range []string{
			`DELETE FROM system_action_logs WHERE tenant_id = $1`,
			`DELETE FROM entitlement_ledger WHERE tenant_id = $1`,
			`DELETE FROM product_entitlements WHERE tenant_id = $1`,
			`DELETE FROM subscription_periods WHERE tenant_id = $1`,
			`DELETE FROM tenants WHERE id = $1`,
		} {
			if _, err := pool.Exec(ctx, sql, tenantID); err != nil {
				t.Logf("cleanup tenant %d: %v", tenantID, err)
			}
		}
	})
	return env
}

// SeedEntitlement 给租户发一行正式额度（balance = granted），返回该行 id。
func (e *Env) SeedEntitlement(productCode, unit, granted string) {
	e.T.Helper()
	if _, err := e.Pool.Exec(e.Ctx, `
INSERT INTO product_entitlements (tenant_id, product_code, unit, edition, quota_type,
                                  granted, used, rollover_bal, balance, period_end, status)
VALUES ($1, $2, $3, 'standard', 'official', $4::numeric, 0, 0, $4::numeric, DATE '2027-12-31', 'active')`,
		e.TenantID, productCode, unit, granted); err != nil {
		e.T.Fatalf("seed entitlement %s/%s: %v", productCode, unit, err)
	}
}

// Balance 读回某产品某单位的余额字符串（NUMERIC 文本，便于精确断言）。
func (e *Env) Balance(productCode, unit string) string {
	e.T.Helper()
	var balance string
	if err := e.Pool.QueryRow(e.Ctx, `
SELECT balance::text FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3`,
		e.TenantID, productCode, unit).Scan(&balance); err != nil {
		e.T.Fatalf("read balance %s/%s: %v", productCode, unit, err)
	}
	return balance
}

// LedgerEntry 是一条 usage 流水的关键字段（足够断言单位、金额、幂等键）。
type LedgerEntry struct {
	Unit   string
	Amount string
	Key    string
}

// UsageLedger 返回该租户某产品的全部扣量流水（按写入顺序）。
func (e *Env) UsageLedger(productCode string) []LedgerEntry {
	e.T.Helper()
	rows, err := e.Pool.Query(e.Ctx, `
SELECT unit, amount::text, COALESCE(idempotency_key, '')
FROM entitlement_ledger
WHERE tenant_id = $1 AND product_code = $2 AND type = 'usage'
ORDER BY id`, e.TenantID, productCode)
	if err != nil {
		e.T.Fatalf("query usage ledger %s: %v", productCode, err)
	}
	defer rows.Close()
	entries := make([]LedgerEntry, 0, 4)
	for rows.Next() {
		var entry LedgerEntry
		if err := rows.Scan(&entry.Unit, &entry.Amount, &entry.Key); err != nil {
			e.T.Fatalf("scan usage ledger: %v", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		e.T.Fatalf("iterate usage ledger: %v", err)
	}
	return entries
}

// UsageCount 返回该租户某产品（可按单位过滤）的 usage 流水条数。
func (e *Env) UsageCount(productCode, unit string) int {
	e.T.Helper()
	query := `SELECT count(*) FROM entitlement_ledger WHERE tenant_id = $1 AND product_code = $2 AND type = 'usage'`
	args := []any{e.TenantID, productCode}
	if strings.TrimSpace(unit) != "" {
		query += ` AND unit = $3`
		args = append(args, unit)
	}
	var count int
	if err := e.Pool.QueryRow(e.Ctx, query, args...).Scan(&count); err != nil {
		e.T.Fatalf("count usage ledger: %v", err)
	}
	return count
}

// TotalUsageAmount 返回某产品某单位的 usage 金额合计（负数是扣减）。
func (e *Env) TotalUsageAmount(productCode, unit string) string {
	e.T.Helper()
	var total string
	if err := e.Pool.QueryRow(e.Ctx, `
SELECT COALESCE(SUM(amount), 0)::text FROM entitlement_ledger
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND type = 'usage'`,
		e.TenantID, productCode, unit).Scan(&total); err != nil {
		e.T.Fatalf("sum usage ledger: %v", err)
	}
	return total
}
