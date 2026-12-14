package billing

// 改价服务：在现有价目基础上追加一个新版本，不动历史版本。
//
// 生效规则：
//   - price_version 由 effectiveFrom 派生（同一天多次改价加序号），effective_from 落库；
//   - 价目选择只看「已到生效日」的版本，未来版本提前录入也不会提前生效；
//   - 老订单的金额在录单时已写入 billing_orders，改价不会回写，历史订单不受影响。

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// CreateCatalogVersionWithApproval 新增价目版本（改价）。
func (s *InstitutionService) CreateCatalogVersionWithApproval(
	ctx context.Context,
	req CreateCatalogVersionV2Request,
	adminID int64,
) (*CatalogItem, error) {
	normalized, err := req.normalize()
	if err != nil {
		return nil, err
	}

	items, err := s.service.repo.ListCatalog(ctx, CatalogFilter{ProductCode: normalized.ProductCode, Edition: EditionStandard})
	if err != nil {
		return nil, fmt.Errorf("load catalog for price change: %w", err)
	}
	// 以「当前已生效」的版本为基线复制额度/增量规格；已排期但未生效的版本不能被提前引用。
	versions := effectiveCatalogVersions(items, s.today())
	if len(versions) == 0 {
		return nil, invalidf("产品 %s 不在价目表中", normalized.ProductCode)
	}
	current := versions[0]

	// 按单位价格是 2027 起的唯一事实来源：改价时复制当前版本的单位行，只覆盖被改的那个单位，
	// 再把 JSONB（quotas / increments / increment_price）重新生成为镜像，供旧读法兜底。
	currentUnitRows, err := s.store.ListCatalogUnits(ctx, CatalogUnitFilter{
		ProductCode:  current.ProductCode,
		Edition:      EditionStandard,
		PriceVersion: current.PriceVersion,
	})
	if err != nil {
		return nil, err
	}
	currentUnits := indexedCatalogUnits(currentUnitRows)[catalogUnitKey(current.ProductCode, EditionStandard, current.PriceVersion)]
	unitRows, err := buildVersionUnits(current, currentUnits, normalized)
	if err != nil {
		return nil, err
	}
	if err := ValidateCatalogUnitPricing(current.ProductCode, normalized.AnnualPrice, unitRows); err != nil {
		return nil, err
	}
	quotas, increments, mirrorPrice, err := catalogMirrorsFromUnits(unitRows)
	if err != nil {
		return nil, err
	}

	productName := current.ProductName
	if strings.TrimSpace(productName) == "" {
		productName = normalized.ProductCode
	}
	effective := normalized.EffectiveFrom
	baseVersion := effective.Format("20060102")
	for attempt := 0; attempt < 5; attempt++ {
		priceVersion := baseVersion
		if attempt > 0 {
			priceVersion = fmt.Sprintf("%s-%d", baseVersion, attempt+1)
		}
		for index := range unitRows {
			unitRows[index].ProductCode = normalized.ProductCode
			unitRows[index].Edition = EditionStandard
			unitRows[index].PriceVersion = priceVersion
			unitRows[index].PriceModel = CatalogPricingPerUnit
		}
		item, err := s.store.InsertCatalogVersionWithUnits(ctx, CatalogVersionInput{
			ProductCode:    normalized.ProductCode,
			ProductName:    productName,
			Edition:        EditionStandard,
			PriceVersion:   priceVersion,
			AnnualPrice:    normalized.AnnualPrice,
			Quotas:         quotas,
			IncrementPrice: mirrorPrice,
			Increments:     increments,
			GateMode:       gateModeOrDefault(current.GateMode),
			PricingModel:   CatalogPricingPerUnit,
			EffectiveFrom:  &effective,
			Approver:       normalized.Approver,
			Reason:         normalized.Reason,
		}, unitRows)
		if err == ErrCatalogVersionExists {
			continue
		}
		if err != nil {
			return nil, err
		}
		s.recordCatalogVersionLog(ctx, adminID, current, item, normalized)
		return &item, nil
	}
	return nil, &ConflictError{Sentinel: ErrCatalogVersionExists, Message: "同一天该产品的价目版本已存在，请稍后重试"}
}

// recordCatalogVersionLog 写改价审计日志（平台级操作，tenant_id 为空）。
func (s *InstitutionService) recordCatalogVersionLog(
	ctx context.Context,
	adminID int64,
	before CatalogItem,
	after CatalogItem,
	normalized normalizedCatalogVersion,
) {
	actorName, _ := s.store.GetOperationsAdminName(ctx, adminID)
	err := s.store.InsertSystemActionLog(ctx, institutionActionLog{
		TenantID:   0,
		ActorID:    adminID,
		ActorName:  actorName,
		LogType:    "billing",
		ActionCode: "billing.catalog.version",
		ActionName: "新增价目版本",
		ObjectType: "product_catalog",
		ObjectID:   normalized.ProductCode,
		ObjectName: after.ProductName,
		Before: map[string]any{
			"priceVersion":   before.PriceVersion,
			"annualPrice":    before.AnnualPrice.String(),
			"incrementPrice": before.IncrementPrice.String(),
		},
		After: map[string]any{
			"priceVersion":   after.PriceVersion,
			"annualPrice":    after.AnnualPrice.String(),
			"incrementPrice": after.IncrementPrice.String(),
			"effectiveFrom":  after.EffectiveFrom,
			"unit":           normalized.Unit,
			"incrementSize":  normalized.IncrementSize.String(),
			"approver":       normalized.Approver,
			"reason":         normalized.Reason,
		},
	})
	if err != nil {
		// 审计失败不回滚已生效的价目版本，但必须留痕方便排查。
		slog.Warn("record catalog version audit log failed",
			"product_code", normalized.ProductCode, "actor_id", adminID, "error", err)
	}
}

// CreateBillingCatalogVersion 是 POST /ops/billing/catalog/versions 的 HTTP handler。
func (h *Handler) CreateBillingCatalogVersion(w http.ResponseWriter, r *http.Request) {
	adminID, ok := requireAdminActor(w, r)
	if !ok {
		return
	}
	var req CreateCatalogVersionV2Request
	if err := decodeInstitutionBody(r, &req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	item, err := h.institutions.CreateCatalogVersionWithApproval(r.Context(), req, adminID)
	if err != nil {
		writeInstitutionError(w, err)
		return
	}
	httputil.WriteJSON(w, http.StatusCreated, item)
}

// buildVersionUnits 以当前版本的单位行（或旧 JSONB）为基线，生成新价目版本的单位行。
//
// 规则：
//   - 只覆盖被改单位（unit）的增量包规格/包价，其余单位原样复制；
//   - 年价变化时：单单位产品按「年价 ÷ 基础量」反算 unit_price（4 位小数）；
//     多单位产品拒绝，因为无法从总额反推每个单位该分多少钱（运营后台第 5 批按单位录入）。
func buildVersionUnits(current CatalogItem, currentUnits CatalogUnitSet, normalized normalizedCatalogVersion) ([]CatalogUnit, error) {
	units := make([]CatalogUnit, 0, len(currentUnits)+1)
	if len(currentUnits) > 0 {
		for _, unit := range orderedUnitKeys(currentUnits) {
			row := currentUnits[unit]
			row.ProductCode = current.ProductCode
			row.Edition = EditionStandard
			row.PriceVersion = current.PriceVersion
			units = append(units, row)
		}
	} else {
		// 兼容只写了 JSONB 的旧价目：从镜像反推一行/单位，包价统一用 increment_price。
		quotas, err := parseQuotaMap(current.Quotas)
		if err != nil {
			return nil, fmt.Errorf("catalog %s quotas: %w", current.ProductCode, err)
		}
		increments, err := parseQuotaMap(current.Increments)
		if err != nil {
			return nil, fmt.Errorf("catalog %s increments: %w", current.ProductCode, err)
		}
		baseByUnit := make(map[string]Decimal, len(quotas))
		for _, pair := range quotas {
			baseByUnit[normalizeEnum(pair.Unit)] = pair.Amount
		}
		sizeByUnit := make(map[string]Decimal, len(increments))
		for _, pair := range increments {
			sizeByUnit[normalizeEnum(pair.Unit)] = pair.Amount
		}
		seen := make(map[string]struct{}, len(baseByUnit)+len(sizeByUnit))
		for _, pair := range append(append([]quotaPair{}, quotas...), increments...) {
			unit := normalizeEnum(pair.Unit)
			if _, exists := seen[unit]; exists {
				continue
			}
			seen[unit] = struct{}{}
			units = append(units, CatalogUnit{
				ProductCode: current.ProductCode, Edition: EditionStandard, PriceVersion: current.PriceVersion,
				Unit: unit, PriceModel: CatalogPricingLegacy,
				BaseQuota: baseByUnit[unit], UnitPrice: "0",
				IncrementSize: sizeByUnit[unit], IncrementPrice: current.IncrementPrice,
			})
		}
	}

	overridden := false
	for index := range units {
		if normalizeEnum(units[index].Unit) != normalized.Unit {
			continue
		}
		units[index].IncrementSize = normalized.IncrementSize
		units[index].IncrementPrice = normalized.IncrementPrice
		units[index].PriceModel = CatalogPricingPerUnit
		overridden = true
	}
	if !overridden {
		units = append(units, CatalogUnit{
			ProductCode: current.ProductCode, Edition: EditionStandard, PriceVersion: current.PriceVersion,
			Unit: normalized.Unit, PriceModel: CatalogPricingPerUnit,
			BaseQuota: "0", UnitPrice: "0",
			IncrementSize: normalized.IncrementSize, IncrementPrice: normalized.IncrementPrice,
		})
	}

	annualCents, err := parseAmountCents(normalized.AnnualPrice)
	if err != nil {
		return nil, invalidf("年价 %s", err)
	}
	baseUnits := make([]int, 0, 1)
	baseTotalCents := int64(0)
	for index, row := range units {
		baseCents, err := parseEntitlementCents("base_quota", row.BaseQuota)
		if err != nil {
			return nil, invalidf("基础量 %s", err)
		}
		if baseCents > 0 {
			baseUnits = append(baseUnits, index)
			baseTotalCents += baseCents
		}
	}
	currentAnnualCents, err := parseAmountCents(current.AnnualPrice)
	if err != nil {
		return nil, fmt.Errorf("catalog %s annual_price: %w", current.ProductCode, err)
	}
	if annualCents != currentAnnualCents && baseTotalCents > 0 {
		if len(baseUnits) != 1 {
			return nil, invalidf("产品 %s 有多个计费单位，改订阅价请按单位录入单价（当前接口只支持单单位产品）",
				current.ProductCode)
		}
		index := baseUnits[0]
		baseCents := int64(0)
		baseCents, err = parseEntitlementCents("base_quota", units[index].BaseQuota)
		if err != nil {
			return nil, err
		}
		// unit_price(4 位小数) = 年价 / 基础量，四舍五入到 1e-4。
		scaled := (annualCents*10000 + baseCents/2) / baseCents
		units[index].UnitPrice = Decimal(formatScaledUnitPrice(scaled))
	}
	return units, nil
}

// formatScaledUnitPrice 把 1e4 缩放的单价格式化成 4 位小数文本。
func formatScaledUnitPrice(scaled int64) string {
	return fmt.Sprintf("%d.%04d", scaled/10000, scaled%10000)
}

// catalogMirrorsFromUnits 把按单位价格重新生成 product_catalog 的 JSONB 镜像：
// quotas={unit:base_quota}、increments={unit:increment_size}、increment_price=最小包价。
func catalogMirrorsFromUnits(units []CatalogUnit) (Quantities, Quantities, Decimal, error) {
	quotaInputs := make(QuantityInputs, len(units))
	incrementInputs := make(QuantityInputs, len(units))
	minPrice := int64(-1)
	for _, row := range units {
		unit := normalizeEnum(row.Unit)
		if cents, err := parseEntitlementCents("base_quota", row.BaseQuota); err == nil && cents > 0 {
			quotaInputs[unit] = row.BaseQuota
		}
		if cents, err := parseEntitlementCents("increment_size", row.IncrementSize); err == nil && cents > 0 {
			incrementInputs[unit] = row.IncrementSize
			priceCents, err := parseAmountCents(row.IncrementPrice)
			if err != nil {
				return nil, nil, "", invalidf("增量包价 %s", err)
			}
			if minPrice < 0 || priceCents < minPrice {
				minPrice = priceCents
			}
		}
	}
	quotas, err := encodeQuotaInputs("quotas", quotaInputs)
	if err != nil {
		return nil, nil, "", err
	}
	increments, err := encodeQuotaInputs("increments", incrementInputs)
	if err != nil {
		return nil, nil, "", err
	}
	if minPrice < 0 {
		minPrice = 0
	}
	return quotas, increments, centsToDecimal(minPrice), nil
}

// encodeQuotaInputs 把 单位→数量 编码成 JSONB（空 map 输出 {}，保持与旧价目一致）。
func encodeQuotaInputs(field string, values QuantityInputs) (Quantities, error) {
	normalized, err := normalizeQuantities(field, values)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}
