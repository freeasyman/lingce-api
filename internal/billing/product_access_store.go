package billing

import (
	"context"
	"fmt"
	"time"

	"github.com/freeasyman/lingce-api/internal/contract"
)

// ListProductAccess 返回租户每个产品的门户状态数据。
//
// Effective 一律调用 contract.ProductActive，避免在 SQL 里复制一份易漂移的口径。
// 其余字段来自一次聚合查询：
//   - opened_ever：存在 official 额度行，或存在非 trial 的发放流水（正式购买/迁移/赠送）；
//     试用行与 trial 发放不算「正式开通」，移除试用产品后该产品为未开通；
//   - balance：仅汇总与 ProductActive 同口径的 active 行（余额 <= 0 只是额度用完，不影响开通）；
//   - pending_effective_from：合同覆盖今天、active 行有效但 effective_from 在未来的最早日期。
//
// 产品范围 = 额度行 ∪ 发放流水 ∪ 价目表产品；没有任何行的产品也会返回一条
// effective=false/opened_ever=false 的记录，前端不必再自行推断「未开通」。
func (s *Store) ListProductAccess(ctx context.Context, tenantID int64, product string, now time.Time) ([]ProductAccess, error) {
	rows, err := s.pool.Query(ctx, listProductAccessSQL, tenantID, now, normalizeEnum(product))
	if err != nil {
		return nil, fmt.Errorf("query product access: %w", err)
	}
	items := make([]ProductAccess, 0, 8)
	for rows.Next() {
		var item ProductAccess
		var balance string
		if err := rows.Scan(&item.ProductCode, &item.OpenedEver, &balance, &item.PendingEffectiveFrom); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan product access: %w", err)
		}
		item.Balance = Decimal(balance)
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate product access: %w", err)
	}
	for index := range items {
		effective, err := contract.ProductActive(ctx, s.pool, tenantID, items[index].ProductCode, now)
		if err != nil {
			return nil, fmt.Errorf("product active %s: %w", items[index].ProductCode, err)
		}
		items[index].Effective = effective
	}
	return items, nil
}

const listProductAccessSQL = `
WITH products AS (
    SELECT DISTINCT product_code FROM product_entitlements WHERE tenant_id = $1
    UNION
    SELECT DISTINCT product_code FROM entitlement_ledger
    WHERE tenant_id = $1 AND type = 'grant'
    UNION
    SELECT DISTINCT product_code FROM product_catalog WHERE COALESCE(product_code, '') <> ''
),
effective_rows AS (
    SELECT e.product_code, e.balance
    FROM product_entitlements e
    JOIN subscription_periods p ON p.id = e.period_id
    WHERE e.tenant_id = $1
      AND e.status = 'active'
      AND (e.effective_from IS NULL OR e.effective_from <= $2::date)
      AND e.period_end >= $2::date
      AND p.status = 'active'
      AND p.started_on <= $2::date
      AND p.expired_on >= $2::date
),
pending_rows AS (
    SELECT e.product_code, e.effective_from
    FROM product_entitlements e
    JOIN subscription_periods p ON p.id = e.period_id
    WHERE e.tenant_id = $1
      AND e.status = 'active'
      AND e.effective_from IS NOT NULL
      AND e.effective_from > $2::date
      AND e.period_end >= $2::date
      AND p.status = 'active'
      AND p.started_on <= $2::date
      AND p.expired_on >= $2::date
)
SELECT p.product_code,
       (EXISTS (
            SELECT 1 FROM product_entitlements e
            WHERE e.tenant_id = $1 AND e.product_code = p.product_code
              AND e.quota_type = 'official'
        ) OR EXISTS (
            SELECT 1 FROM entitlement_ledger l
            WHERE l.tenant_id = $1 AND l.product_code = p.product_code
              AND l.type = 'grant' AND l.source <> 'trial'
        )) AS opened_ever,
       COALESCE((SELECT SUM(b.balance) FROM effective_rows b WHERE b.product_code = p.product_code), 0)::text AS balance,
       COALESCE((SELECT to_char(MIN(b.effective_from), 'YYYY-MM-DD') FROM pending_rows b WHERE b.product_code = p.product_code), '') AS pending_effective_from
FROM products p
WHERE ($3::text = '' OR p.product_code = $3)
ORDER BY p.product_code`
