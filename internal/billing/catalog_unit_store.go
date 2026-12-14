package billing

// product_catalog_units（按单位的价目）数据访问。
//
// 只追加、不 UPDATE：价目变更走「新增 price_version」，
// 历史版本的行随价目版本删除而级联删除（R06 回滚 = 删 2027 版本行）。

import (
	"context"
	"fmt"
)

// catalogUnitColumns 是 product_catalog_units 的公共列，金额统一转 text 由 Decimal 承载。
const catalogUnitColumns = `product_code, edition, price_version, unit, price_model,
       base_quota::text, unit_price::text, increment_size::text, increment_price::text`

// ListCatalogUnits 按条件读取按单位的价目；结果按产品/档位/版本/单位稳定排序。
func (s *Store) ListCatalogUnits(ctx context.Context, filter CatalogUnitFilter) ([]CatalogUnit, error) {
	rows, err := s.pool.Query(ctx, `
SELECT `+catalogUnitColumns+`
FROM product_catalog_units
WHERE ($1::text = '' OR product_code = $1)
  AND ($2::text = '' OR edition = $2)
  AND ($3::text = '' OR price_version = $3)
ORDER BY product_code, edition, price_version DESC, unit`, filter.ProductCode, filter.Edition, filter.PriceVersion)
	if err != nil {
		return nil, fmt.Errorf("query product catalog units: %w", err)
	}
	defer rows.Close()

	items := make([]CatalogUnit, 0, 32)
	for rows.Next() {
		var item CatalogUnit
		if err := rows.Scan(&item.ProductCode, &item.Edition, &item.PriceVersion, &item.Unit, &item.PriceModel,
			&item.BaseQuota, &item.UnitPrice, &item.IncrementSize, &item.IncrementPrice); err != nil {
			return nil, fmt.Errorf("scan product catalog unit: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate product catalog units: %w", err)
	}
	return items, nil
}

// insertCatalogUnitSQL 写入一行按单位价目；已存在则忽略（幂等）。
const insertCatalogUnitSQL = `
INSERT INTO product_catalog_units
    (product_code, edition, price_version, unit, price_model,
     base_quota, unit_price, increment_size, increment_price)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric)
ON CONFLICT (product_code, edition, price_version, unit) DO NOTHING`
