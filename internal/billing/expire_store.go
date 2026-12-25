package billing

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// listExpiringTenantIDsSQL 选出「有到期合同行」或「有到期额度行」的租户。
//
// 两种到期分开判断：
//
//	· 合同行 expired_on < today：整份合同到期，仍要关闭合同行；
//	· 额度行 period_end < today：即使合同已被续费延长，未勾选产品的旧行也要按行清零。
//
// 只纳入 active/paused 的额度行：已经 cleared/expired 的行不重复处理，避免每天重复写清零流水。
// expired_on 为 NULL 的历史合同行不参与（NULL < date 不成立）。
const listExpiringTenantIDsSQL = `
SELECT tenant_id
FROM (
    SELECT tenant_id
    FROM subscription_periods
    WHERE expired_on < $1::date
      AND status = 'active'
    UNION
    SELECT tenant_id
    FROM product_entitlements
    WHERE period_end < $1::date
      AND status IN ('active', 'paused')
) candidates
ORDER BY tenant_id`

// ListExpiringTenantIDs 返回到期租户 id：合同到期，或存在 period_end 已到期的可用额度行。
func (s *Store) ListExpiringTenantIDs(ctx context.Context, today string) ([]int64, error) {
	rows, err := s.pool.Query(ctx, listExpiringTenantIDsSQL, today)
	if err != nil {
		return nil, fmt.Errorf("query expiring tenants: %w", err)
	}
	defer rows.Close()

	ids := make([]int64, 0, 16)
	for rows.Next() {
		var tenantID int64
		if err := rows.Scan(&tenantID); err != nil {
			return nil, fmt.Errorf("scan expiring tenant: %w", err)
		}
		ids = append(ids, tenantID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expiring tenants: %w", err)
	}
	return ids, nil
}

// lockExpiringEntitlementsSQL 只锁「今天之前已到期」的额度行。
// 锁行顺序与续费任务一致（product, unit, edition, quota_type），避免与续费/扣量成环。
const lockExpiringEntitlementsSQL = `
SELECT product_code,
       '' AS product_name,
       unit,
       edition,
       quota_type,
       granted::text,
       used::text,
       rollover_bal::text,
       balance::text,
       to_char(period_end, 'YYYY-MM-DD'),
       status
FROM product_entitlements
WHERE tenant_id = $1
  AND period_end < $2::date
  AND status IN ('active', 'paused')
ORDER BY product_code, unit, edition, quota_type
FOR UPDATE`

// clearExpiredEntitlementsSQL 只清零按行判断已到期的额度行（不碰仍在有效期内的行）。
const clearExpiredEntitlementsSQL = `
UPDATE product_entitlements
SET granted = 0,
    used = 0,
    rollover_bal = 0,
    balance = 0,
    status = 'cleared',
    updated_at = NOW()
WHERE tenant_id = $1
  AND period_end < $2::date
  AND status IN ('active', 'paused')`

// insertExpiredLedgerSQL 写到期清零流水（usage/expired，不关联订单）。
const insertExpiredLedgerSQL = `
INSERT INTO entitlement_ledger (tenant_id, product_code, unit, type, amount, source, reason, operator)
VALUES ($1, $2, $3, 'usage', $4::numeric, 'expired', $5, $6)`

// lockExpiringEntitlements 锁住并读出该租户已到期的额度行（按行判断，不整户锁）。
func lockExpiringEntitlements(ctx context.Context, tx pgx.Tx, tenantID int64, today string) ([]Entitlement, error) {
	rows, err := tx.Query(ctx, lockExpiringEntitlementsSQL, tenantID, today)
	if err != nil {
		return nil, fmt.Errorf("lock expiring entitlements: %w", err)
	}
	defer rows.Close()

	items := make([]Entitlement, 0, 8)
	for rows.Next() {
		item, err := scanEntitlementRow(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan expiring entitlement: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expiring entitlements: %w", err)
	}
	return items, nil
}

// ExpireTenant 在一个事务里处理一个租户的到期数据，返回被清理的额度行数：
//
//  1. 锁租户行（与开通/续费同一把锁），锁不到说明租户已删除，直接跳过；
//  2. 把 active 且已过期的合同行关闭为 expired（续费已延长的合同行不动）；
//  3. 只锁住「period_end < today 且 active/paused」的额度行，按行生成 usage/expired 流水；
//  4. 只清零这些到期行，其他仍在有效期内的行（如续费勾选的产品）完全不动；
//  5. 提交。
//
// 关键变化：第 2 步命中 0 行（整户合同已被续费延长）不再跳过，继续按第 3 步行级清理——
// 这正是「续费未勾选产品在旧 period_end 后自动失效」的落地方式。
func (s *Store) ExpireTenant(ctx context.Context, tenantID int64, today string) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin expire tenant transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// 租户已被删除，残留订阅不必清额度（没有租户可访问这些额度）。
			return 0, nil
		}
		return 0, err
	}

	// 到期口径：合同行。把 active 合同行关成 expired（并发续费延期时命中 0 行，继续下一步）。
	// 两套分开后不再写 tenant_subscriptions（老产品数据）。
	if _, err := tx.Exec(ctx, `
UPDATE subscription_periods
SET status = 'expired', updated_at = NOW()
WHERE tenant_id = $1
  AND status = 'active'
  AND expired_on < $2::date`, tenantID, today); err != nil {
		return 0, fmt.Errorf("mark subscription period expired: %w", err)
	}

	// 额度行按自己的 period_end 判断到期；整户合同是否延长不影响这里。
	rows, err := lockExpiringEntitlements(ctx, tx, tenantID, today)
	if err != nil {
		return 0, err
	}
	entries, err := planExpiryLedger(rows)
	if err != nil {
		return 0, err
	}

	if len(rows) > 0 {
		if _, err := tx.Exec(ctx, clearExpiredEntitlementsSQL, tenantID, today); err != nil {
			return 0, fmt.Errorf("clear expired entitlements: %w", err)
		}
		for _, entry := range entries {
			if _, err := tx.Exec(ctx, insertExpiredLedgerSQL,
				tenantID,
				entry.ProductCode,
				entry.Unit,
				entry.Amount.String(),
				reasonSubscriptionExpired,
				expireOperator,
			); err != nil {
				return 0, fmt.Errorf("insert expired ledger %s/%s: %w", entry.ProductCode, entry.Unit, err)
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit expire tenant transaction: %w", err)
	}
	return len(rows), nil
}
