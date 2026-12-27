package opsdashboard

import (
	"context"
	"fmt"
	"sort"
)

func (s *Store) costMetrics(ctx context.Context, startDate, endDate string) (*CostSummary, error) {
	cost := &CostSummary{
		ByProduct:  make([]CostProductRow, 0),
		ByFunction: make([]CostFunctionRow, 0),
		TopTenants: make([]CostTenantRow, 0),
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)::int, COALESCE(SUM(total_cost), 0)::float8
		FROM gateway_call_records
		WHERE created_at >= ($1::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		  AND created_at < ($2::date::timestamp AT TIME ZONE 'Asia/Shanghai')
	`, startDate, endDate).Scan(&cost.Calls, &cost.Total); err != nil {
		return nil, fmt.Errorf("ai cost total: %w", err)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(product_code, ''), COALESCE(billing_subject, ''),
		       COALESCE(function_type, ''), COUNT(*)::int, COALESCE(SUM(total_cost), 0)::float8
		FROM gateway_call_records
		WHERE created_at >= ($1::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		  AND created_at < ($2::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		GROUP BY 1, 2, 3
	`, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("ai cost breakdown: %w", err)
	}
	defer rows.Close()

	functionMap := map[string]*CostFunctionRow{}
	productMap := map[string]*CostProductRow{}
	for rows.Next() {
		var productCode, subject, functionType string
		var calls int
		var amount float64
		if err := rows.Scan(&productCode, &subject, &functionType, &calls, &amount); err != nil {
			return nil, err
		}
		label := costLabelFor(productCode, subject, functionType)
		key := label.ProductCode + "|" + label.FunctionKey + "|" + label.FunctionName
		fn, ok := functionMap[key]
		if !ok {
			fn = &CostFunctionRow{
				ProductCode:  label.ProductCode,
				ProductName:  label.ProductName,
				Category:     label.Category,
				FunctionKey:  label.FunctionKey,
				FunctionName: label.FunctionName,
			}
			functionMap[key] = fn
		}
		fn.Calls += calls
		fn.Cost += amount

		productKey := label.ProductCode + "|" + label.ProductName
		prod, ok := productMap[productKey]
		if !ok {
			prod = &CostProductRow{
				ProductCode: label.ProductCode,
				ProductName: label.ProductName,
				Category:    label.Category,
			}
			productMap[productKey] = prod
		}
		prod.Calls += calls
		prod.Cost += amount
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, row := range functionMap {
		cost.ByFunction = append(cost.ByFunction, *row)
	}
	for _, row := range productMap {
		cost.ByProduct = append(cost.ByProduct, *row)
	}
	sort.Slice(cost.ByFunction, func(i, j int) bool {
		if cost.ByFunction[i].Cost == cost.ByFunction[j].Cost {
			return cost.ByFunction[i].FunctionName < cost.ByFunction[j].FunctionName
		}
		return cost.ByFunction[i].Cost > cost.ByFunction[j].Cost
	})
	sort.Slice(cost.ByProduct, func(i, j int) bool {
		if cost.ByProduct[i].Cost == cost.ByProduct[j].Cost {
			return cost.ByProduct[i].ProductName < cost.ByProduct[j].ProductName
		}
		return cost.ByProduct[i].Cost > cost.ByProduct[j].Cost
	})

	tenantRows, err := s.pool.Query(ctx, `
		SELECT g.tenant_id, COALESCE(t.name, '未命名机构'), COUNT(*)::int,
		       COALESCE(SUM(g.total_cost), 0)::float8
		FROM gateway_call_records g
		LEFT JOIN tenants t ON t.id = g.tenant_id
		WHERE g.created_at >= ($1::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		  AND g.created_at < ($2::date::timestamp AT TIME ZONE 'Asia/Shanghai')
		GROUP BY 1, 2
		ORDER BY 4 DESC
		LIMIT 10
	`, startDate, endDate)
	if err != nil {
		return nil, fmt.Errorf("ai cost by tenant: %w", err)
	}
	defer tenantRows.Close()
	for tenantRows.Next() {
		var row CostTenantRow
		if err := tenantRows.Scan(&row.TenantID, &row.TenantName, &row.Calls, &row.Cost); err != nil {
			return nil, err
		}
		cost.TopTenants = append(cost.TopTenants, row)
	}
	return cost, tenantRows.Err()
}

func (s *Store) productMetrics(ctx context.Context, startDate, endDate string) ([]ProductSummary, []ProductRanking, int, int, error) {
	productNamesFromCatalog := map[string]string{}
	if rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (product_code) product_code, product_name
		FROM product_catalog
		WHERE is_active
		ORDER BY product_code, effective_from DESC NULLS LAST, id DESC
	`); err == nil {
		for rows.Next() {
			var code, name string
			if scanErr := rows.Scan(&code, &name); scanErr == nil {
				productNamesFromCatalog[code] = name
			}
		}
		rows.Close()
	}
	nameFor := func(code string) string {
		if name := productNamesFromCatalog[code]; name != "" {
			return name
		}
		if name := productNames[code]; name != "" {
			return name
		}
		return code
	}

	type unitAgg struct {
		unit        string
		used        float64
		balance     float64
		granted     float64
		tenants     int
		usedTenants int
		legacy      bool
	}
	aggs := map[string]*unitAgg{}
	getAgg := func(product, unit string) *unitAgg {
		key := product + "|" + unit
		if agg, ok := aggs[key]; ok {
			return agg
		}
		agg := &unitAgg{unit: unit}
		aggs[key] = agg
		return agg
	}

	// Current catalog units are the units customers can be provisioned with.
	// Anything only present in an older catalog version is legacy usage and must
	// not be shown as a current quota alongside a zero balance.
	catalogLegacy := map[string]bool{}
	catalogRows, err := s.pool.Query(ctx, `
		SELECT DISTINCT ON (product_code, unit) product_code, unit, price_model
		FROM product_catalog_units
		ORDER BY product_code, unit,
		         CASE WHEN price_model = 'legacy' THEN 1 ELSE 0 END,
		         price_version DESC
	`)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("catalog units: %w", err)
	}
	for catalogRows.Next() {
		var product, unit, priceModel string
		if err := catalogRows.Scan(&product, &unit, &priceModel); err != nil {
			catalogRows.Close()
			return nil, nil, 0, 0, err
		}
		catalogLegacy[product+"|"+unit] = priceModel == "legacy"
	}
	catalogRows.Close()
	isLegacy := func(product, unit string) bool {
		legacy, ok := catalogLegacy[product+"|"+unit]
		if !ok {
			return true
		}
		return legacy
	}

	balanceRows, err := s.pool.Query(ctx, `
		SELECT product_code, unit, COALESCE(SUM(balance), 0)::float8,
		       COALESCE(SUM(granted), 0)::float8, COUNT(DISTINCT tenant_id)::int
		FROM product_entitlements
		WHERE status = 'active'
		GROUP BY 1, 2
	`)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("product balances: %w", err)
	}
	for balanceRows.Next() {
		var product, unit string
		var balance, granted float64
		var tenants int
		if err := balanceRows.Scan(&product, &unit, &balance, &granted, &tenants); err != nil {
			balanceRows.Close()
			return nil, nil, 0, 0, err
		}
		agg := getAgg(product, unit)
		agg.balance = balance
		agg.granted = granted
		agg.tenants = tenants
		agg.legacy = isLegacy(product, unit)
	}
	balanceRows.Close()

	usageRows, err := s.pool.Query(ctx, `
		SELECT product_code, unit, COUNT(*)::int, COALESCE(SUM(ABS(amount)), 0)::float8,
		       COUNT(DISTINCT tenant_id)::int
		FROM entitlement_ledger
		WHERE type = 'usage' AND created_at >= $1::date AND created_at < $2::date
		GROUP BY 1, 2
	`, startDate, endDate)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("product usage: %w", err)
	}
	usageCount := 0
	productsWithUsage := map[string]bool{}
	for usageRows.Next() {
		var product, unit string
		var rowsCount, tenants int
		var used float64
		if err := usageRows.Scan(&product, &unit, &rowsCount, &used, &tenants); err != nil {
			usageRows.Close()
			return nil, nil, 0, 0, err
		}
		usageCount += rowsCount
		if used > 0 {
			productsWithUsage[product] = true
		}
		agg := getAgg(product, unit)
		agg.used = used
		agg.usedTenants = tenants
		agg.legacy = isLegacy(product, unit)
	}
	usageRows.Close()

	productsByCode := map[string]map[string]*UnitSummary{}
	for key, agg := range aggs {
		parts := splitKey(key)
		product, unit := parts[0], parts[1]
		if productsByCode[product] == nil {
			productsByCode[product] = map[string]*UnitSummary{}
		}
		label := unitLabels[unit]
		if label == "" {
			label = unit
		}
		productsByCode[product][unit] = &UnitSummary{
			Unit: unit, Label: label, Used: agg.used, Balance: agg.balance,
			Granted: agg.granted, Tenants: agg.tenants, UsedTenants: agg.usedTenants,
			Legacy: agg.legacy,
		}
	}
	products := make([]ProductSummary, 0, len(productsByCode))
	for code, unitMap := range productsByCode {
		units := make([]UnitSummary, 0, len(unitMap))
		for _, unit := range unitMap {
			units = append(units, *unit)
		}
		sort.Slice(units, func(i, j int) bool { return units[i].Unit < units[j].Unit })
		products = append(products, ProductSummary{ProductCode: code, ProductName: nameFor(code), Units: units})
	}
	sort.Slice(products, func(i, j int) bool { return products[i].ProductName < products[j].ProductName })

	rankRows, err := s.pool.Query(ctx, `
		SELECT l.product_code, l.unit, l.tenant_id, COALESCE(t.name, '未命名机构'),
		       COALESCE(SUM(ABS(l.amount)), 0)::float8
		FROM entitlement_ledger l
		LEFT JOIN tenants t ON t.id = l.tenant_id
		WHERE l.type = 'usage' AND l.created_at >= $1::date AND l.created_at < $2::date
		GROUP BY 1, 2, 3, 4
		HAVING COALESCE(SUM(ABS(l.amount)), 0) > 0
	`, startDate, endDate)
	if err != nil {
		return nil, nil, 0, 0, fmt.Errorf("institution ranking: %w", err)
	}
	rankingRows := map[string][]TenantUsage{}
	rankingMeta := map[string]struct {
		productCode string
		unit        string
	}{}
	for rankRows.Next() {
		var product, unit string
		var row TenantUsage
		if err := rankRows.Scan(&product, &unit, &row.TenantID, &row.TenantName, &row.Used); err != nil {
			rankRows.Close()
			return nil, nil, 0, 0, err
		}
		key := product + "|" + unit
		rankingRows[key] = append(rankingRows[key], row)
		rankingMeta[key] = struct {
			productCode string
			unit        string
		}{product, unit}
	}
	rankRows.Close()
	rankings := make([]ProductRanking, 0, len(rankingRows))
	for key, rows := range rankingRows {
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Used == rows[j].Used {
				return rows[i].TenantName < rows[j].TenantName
			}
			return rows[i].Used > rows[j].Used
		})
		top := rows
		if len(top) > 5 {
			top = top[:5]
		}
		bottom := make([]TenantUsage, 0, 5)
		for i := len(rows) - 1; i >= 0 && len(bottom) < 5; i-- {
			bottom = append(bottom, rows[i])
		}
		meta := rankingMeta[key]
		label := unitLabels[meta.unit]
		if label == "" {
			label = meta.unit
		}
		rankings = append(rankings, ProductRanking{
			ProductCode: meta.productCode, ProductName: nameFor(meta.productCode),
			Unit: meta.unit, UnitLabel: label, Legacy: isLegacy(meta.productCode, meta.unit),
			Top: top, Bottom: bottom,
		})
	}
	sort.Slice(rankings, func(i, j int) bool {
		if rankings[i].ProductName == rankings[j].ProductName {
			return rankings[i].Unit < rankings[j].Unit
		}
		return rankings[i].ProductName < rankings[j].ProductName
	})
	return products, rankings, usageCount, len(productsWithUsage), nil
}

func splitKey(key string) [2]string {
	for i := 0; i < len(key); i++ {
		if key[i] == '|' {
			return [2]string{key[:i], key[i+1:]}
		}
	}
	return [2]string{key, ""}
}

func (s *Store) institutionMetrics(ctx context.Context, startDate, endDate string) (*InstitutionSummary, error) {
	out := &InstitutionSummary{Statuses: map[string]int{}}
	var total int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM tenants
		WHERE deleted_at IS NULL
	`).Scan(&total); err != nil {
		return nil, fmt.Errorf("institution total: %w", err)
	}
	out.Total = total

	statusRows, err := s.pool.Query(ctx, `
		WITH current_period AS (
			SELECT DISTINCT ON (tenant_id) tenant_id, contract_type
			FROM subscription_periods
			WHERE status = 'active'
			  AND started_on <= CURRENT_DATE AND expired_on >= CURRENT_DATE
			ORDER BY tenant_id,
			         CASE contract_type WHEN 'formal' THEN 0 WHEN 'trial' THEN 1 ELSE 2 END,
			         expired_on DESC
		),
		classified AS (
			SELECT t.id,
			       CASE
			         WHEN NOT (lower(COALESCE(t.is_active::text, 'true')) IN ('1','t','true','yes')) THEN 'inactive'
			         WHEN cp.contract_type = 'trial' THEN 'trial'
			         WHEN cp.contract_type = 'formal' THEN 'formal'
			         WHEN EXISTS (
			           SELECT 1 FROM subscription_periods sp
			           WHERE sp.tenant_id = t.id AND sp.status IN ('expired', 'terminated')
			         ) THEN 'expired'
			         ELSE 'unopened'
			       END AS status
			FROM tenants t
			LEFT JOIN current_period cp ON cp.tenant_id = t.id
			WHERE t.deleted_at IS NULL
		)
		SELECT status, COUNT(*)::int FROM classified GROUP BY 1
	`)
	if err != nil {
		return nil, fmt.Errorf("institution status: %w", err)
	}
	for statusRows.Next() {
		var status string
		var count int
		if err := statusRows.Scan(&status, &count); err != nil {
			statusRows.Close()
			return nil, err
		}
		out.Statuses[status] = count
	}
	statusRows.Close()

	if err := s.pool.QueryRow(ctx, `
		WITH current_period AS (
			SELECT DISTINCT ON (tenant_id) tenant_id, contract_type
			FROM subscription_periods
			WHERE status = 'active'
			  AND started_on <= CURRENT_DATE AND expired_on >= CURRENT_DATE
			ORDER BY tenant_id,
			         CASE contract_type WHEN 'formal' THEN 0 WHEN 'trial' THEN 1 ELSE 2 END,
			         expired_on DESC
		)
		SELECT
			COUNT(*)::int,
			COUNT(*) FILTER (WHERE cp.contract_type = 'trial')::int,
			COUNT(*) FILTER (WHERE cp.contract_type = 'formal')::int
		FROM tenants t
		LEFT JOIN current_period cp ON cp.tenant_id = t.id
		WHERE t.created_at >= $1::date AND t.created_at < $2::date
		  AND t.deleted_at IS NULL
	`, startDate, endDate).Scan(&out.NewCount, &out.NewTrial, &out.NewFormal); err != nil {
		return nil, fmt.Errorf("institution new counts: %w", err)
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(DISTINCT tenant_id)::int
		FROM subscription_periods
		WHERE status = 'active' AND expired_on >= CURRENT_DATE AND expired_on <= CURRENT_DATE + 7
	`).Scan(&out.Expiring7d); err != nil {
		return nil, fmt.Errorf("institution expiring: %w", err)
	}
	return out, nil
}
