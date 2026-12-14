package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// maxGiftPacks 防止手误输入过大的包数：包数只会是从价目表规格整除推导出来的整数，
// 超过上限基本可以判定为录错，直接 400 比写入一个天文数字额度更安全。
const maxGiftPacks = 999

// GiftPreviewRequest 是 POST /api/v1/ops/orders/gift/preview 的请求体。
//
// tenant_id 只用于校验调用方意图（运营在哪个租户上预览），不参与算价；
// packs 是"增量包个数"，系统按价目表的 increments × packs 算出要发的额度。
// unit 可选：多单位产品（获客三件套）传了只预览该单位，不传按旧口径预览全部单位。
type GiftPreviewRequest struct {
	TenantID    int64  `json:"tenant_id"`
	ProductCode string `json:"product_code"`
	Edition     string `json:"edition"`
	Unit        string `json:"unit"`
	Packs       int    `json:"packs"`
}

// GiftPreviewItem 是预览里一个计量单位的总额度（单包规格 × 包数）。
type GiftPreviewItem struct {
	Unit   string  `json:"unit"`
	Quotas Decimal `json:"quotas"`
}

// GiftPreviewResponse 是赠送预览的响应体：
// 说"送 2 个包"，系统直接给出"相当于 5,000 元"以及每个单位总共要下发多少额度。
type GiftPreviewResponse struct {
	ProductCode      string            `json:"product_code"`
	ProductName      string            `json:"product_name"`
	Edition          string            `json:"edition"`
	Unit             string            `json:"unit,omitempty"`
	Packs            int               `json:"packs"`
	PackPrice        Decimal           `json:"pack_price"`
	EquivalentAmount Decimal           `json:"equivalent_amount"`
	Items            []GiftPreviewItem `json:"items"`
	NeedsApproval    bool              `json:"needs_approval"`
}

// giftPreviewInput 是校验并归一化后的预览入参。
type giftPreviewInput struct {
	TenantID    int64
	ProductCode string
	Edition     string
	Unit        string
	Packs       int
}

// incrementPack 是一个可售增量包：单位 + 每包数量 + 每包价格。
//
// 2027 起每个单位独立定价（获客三包三价）；旧价目没有按单位价格，
// 退回「每个增量单位一个包、包价统一取 product_catalog.increment_price」。
type incrementPack struct {
	Unit  string
	Size  Decimal
	Price Decimal
}

// PreviewGift 计算赠送挂包的额度与等价金额（E1）。
//
// 规则：pack_price / increments 取 product_catalog 里该产品+档位的最新生效版本
// （product_catalog_units 有按单位价格时优先用按单位价格）；
// 等价金额 = 包数 × 所选单位包价之和；needs_approval = 包数 > 1。
func (s *Service) PreviewGift(ctx context.Context, req GiftPreviewRequest) (*GiftPreviewResponse, error) {
	input, err := req.normalize()
	if err != nil {
		return nil, err
	}

	// 价目表按 product+edition 过滤后仍可能是多个版本，统一取最新已生效版本（与录单一致）。
	catalogItems, err := s.repo.ListCatalog(ctx, CatalogFilter{
		ProductCode: input.ProductCode,
		Edition:     input.Edition,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve gift catalog: %w", err)
	}
	catalogItem, found := findEffectiveCatalogItem(catalogItems, input.ProductCode, input.Edition, s.clock())
	if !found {
		return nil, invalidf("product %s edition %s not found in price list", input.ProductCode, input.Edition)
	}

	unitRows, err := s.repo.ListCatalogUnits(ctx, CatalogUnitFilter{
		ProductCode:  catalogItem.ProductCode,
		Edition:      catalogItem.Edition,
		PriceVersion: catalogItem.PriceVersion,
	})
	if err != nil {
		return nil, fmt.Errorf("resolve gift catalog units: %w", err)
	}
	packs, err := incrementPacksOf(catalogItem, indexedCatalogUnits(unitRows)[catalogUnitKey(catalogItem.ProductCode, catalogItem.Edition, catalogItem.PriceVersion)])
	if err != nil {
		return nil, err
	}
	if input.Unit != "" {
		filtered := make([]incrementPack, 0, 1)
		for _, pack := range packs {
			if pack.Unit == input.Unit {
				filtered = append(filtered, pack)
			}
		}
		if len(filtered) == 0 {
			return nil, invalidf("产品 %s 没有单位 %s 的增量包", catalogItem.ProductCode, input.Unit)
		}
		packs = filtered
	}
	items, err := giftItemsForPacks(packs, input.Packs)
	if err != nil {
		return nil, err
	}
	equivalentCents, err := giftEquivalentCents(packs, input.Packs, catalogItem.PricingModel == CatalogPricingPerUnit)
	if err != nil {
		return nil, err
	}
	packPriceCents, err := parseAmountCents(packs[0].Price)
	if err != nil {
		return nil, invalidf("price list increment_price for %s edition %s %s",
			catalogItem.ProductCode, catalogItem.Edition, err)
	}

	return &GiftPreviewResponse{
		ProductCode:      catalogItem.ProductCode,
		ProductName:      catalogItem.ProductName,
		Edition:          catalogItem.Edition,
		Unit:             input.Unit,
		Packs:            input.Packs,
		PackPrice:        Decimal(centsToDecimal(packPriceCents)),
		EquivalentAmount: Decimal(centsToDecimal(equivalentCents)),
		Items:            items,
		// 赠量一律走审批流（提交 → 审批 → 发放），不存在「免审批」的包数。
		NeedsApproval: true,
	}, nil
}

// normalize 校验赠送预览入参并归一化枚举。
func (r GiftPreviewRequest) normalize() (giftPreviewInput, error) {
	if r.TenantID < 0 {
		return giftPreviewInput{}, invalidf("tenant_id must be a positive integer")
	}
	productCode := strings.TrimSpace(r.ProductCode)
	if productCode == "" {
		return giftPreviewInput{}, invalidf("product_code is required")
	}
	if len(productCode) > 32 {
		return giftPreviewInput{}, invalidf("product_code must be at most 32 characters")
	}
	edition := normalizeEnum(r.Edition)
	if edition == "" {
		edition = EditionStandard
	}
	if !IsValidEdition(edition) {
		return giftPreviewInput{}, invalidf("edition must be one of %s", strings.Join(Editions, "/"))
	}
	unit := normalizeEnum(r.Unit)
	if unit != "" && !IsValidUnit(unit) {
		return giftPreviewInput{}, invalidf("unit must be one of %s", strings.Join(Units, "/"))
	}
	if r.Packs <= 0 {
		return giftPreviewInput{}, invalidf("packs must be a positive integer")
	}
	if r.Packs > maxGiftPacks {
		return giftPreviewInput{}, invalidf("packs must not exceed %d", maxGiftPacks)
	}
	return giftPreviewInput{
		TenantID:    r.TenantID,
		ProductCode: productCode,
		Edition:     edition,
		Unit:        unit,
		Packs:       r.Packs,
	}, nil
}

// findEffectiveCatalogItem 在价目表快照里按产品+档位找「截至 today 已生效」的最新版本。
//
// 旧实现用 latestCatalogVersions（不看生效日），未来版本会被提前用于赠送算价。
func findEffectiveCatalogItem(items []CatalogItem, productCode, edition string, today time.Time) (CatalogItem, bool) {
	wantKey := catalogKey(productCode, edition)
	for _, item := range effectiveCatalogVersions(items, today) {
		if catalogKey(item.ProductCode, item.Edition) == wantKey {
			return item, true
		}
	}
	return CatalogItem{}, false
}

// parseGiftIncrements 解析旧价目表的增量包规格（单位 → 每包数量）。
// 仅用于没有 product_catalog_units 行的历史价目。
func parseGiftIncrements(catalog CatalogItem) (map[string]Decimal, error) {
	raw := make(map[string]Decimal)
	if len(catalog.Increments) > 0 {
		if err := json.Unmarshal(catalog.Increments, &raw); err != nil {
			return nil, invalidf("price list increments for %s edition %s is not a valid object",
				catalog.ProductCode, catalog.Edition)
		}
	}
	if len(raw) == 0 {
		return nil, invalidf("price list has no increment packs for %s edition %s",
			catalog.ProductCode, catalog.Edition)
	}

	increments := make(map[string]Decimal, len(raw))
	for rawUnit, value := range raw {
		unit := normalizeEnum(rawUnit)
		if !IsValidUnit(unit) {
			return nil, invalidf("price list increments contains unsupported unit %q, allowed: %s", rawUnit, strings.Join(Units, "/"))
		}
		if _, exists := increments[unit]; exists {
			return nil, invalidf("price list increments contains duplicate unit %q", unit)
		}
		cents, err := parseEntitlementCents("increments."+unit, value)
		if err != nil {
			return nil, invalidf("price list increments.%s %s", unit, err)
		}
		if cents <= 0 {
			return nil, invalidf("price list increments.%s must be greater than 0", unit)
		}
		increments[unit] = value
	}
	return increments, nil
}

// incrementPacksOf 返回一个价目版本的可售增量包（按单位）。
//
// 优先用 product_catalog_units 的按单位包价；没有按单位行时退回旧单值价目：
// 每个增量单位一个包，包价统一取 increment_price。
func incrementPacksOf(catalog CatalogItem, units CatalogUnitSet) ([]incrementPack, error) {
	if len(units) > 0 {
		return incrementPacksFromPrices(units, nil, "")
	}
	increments, err := parseGiftIncrements(catalog)
	if err != nil {
		return nil, err
	}
	pairs := make([]quotaPair, 0, len(increments))
	for _, unit := range orderedIncrementUnits(increments) {
		pairs = append(pairs, quotaPair{Unit: unit, Amount: increments[unit]})
	}
	return incrementPacksFromPrices(nil, pairs, catalog.IncrementPrice)
}

// incrementPacksFromPrices 组装可售增量包：
//   - units 非空（按单位价目）：一个单位一个包，包价取该单位的 increment_price；
//   - units 为空（旧单值价目）：一个单位一个包，包价统一取 singlePrice。
func incrementPacksFromPrices(units CatalogUnitSet, increments []quotaPair, singlePrice Decimal) ([]incrementPack, error) {
	if len(units) > 0 {
		packs := make([]incrementPack, 0, len(units))
		for _, unit := range orderedUnitKeys(units) {
			item := units[unit]
			sizeCents, err := parseEntitlementCents("increment_size", item.IncrementSize)
			if err != nil {
				return nil, invalidf("price list increment_size.%s %s", unit, err)
			}
			if sizeCents <= 0 {
				continue
			}
			if _, err := parseAmountCents(item.IncrementPrice); err != nil {
				return nil, invalidf("price list increment_price.%s %s", unit, err)
			}
			packs = append(packs, incrementPack{Unit: unit, Size: item.IncrementSize, Price: item.IncrementPrice})
		}
		if len(packs) == 0 {
			return nil, invalidf("price list has no increment packs")
		}
		return packs, nil
	}

	packs := make([]incrementPack, 0, len(increments))
	for _, pair := range increments {
		unit := normalizeEnum(pair.Unit)
		if !IsValidUnit(unit) {
			return nil, invalidf("price list increments contains unsupported unit %q, allowed: %s",
				pair.Unit, strings.Join(Units, "/"))
		}
		sizeCents, err := parseEntitlementCents("increments."+unit, pair.Amount)
		if err != nil {
			return nil, invalidf("price list increments.%s %s", unit, err)
		}
		if sizeCents <= 0 {
			continue
		}
		packs = append(packs, incrementPack{Unit: unit, Size: pair.Amount, Price: singlePrice})
	}
	if len(packs) == 0 {
		return nil, invalidf("price list has no increment packs")
	}
	return packs, nil
}

// orderedIncrementUnits 按展示顺序排列增量单位。
func orderedIncrementUnits(increments map[string]Decimal) []string {
	units := make([]string, 0, len(increments))
	for unit := range increments {
		units = append(units, unit)
	}
	sort.SliceStable(units, func(left, right int) bool {
		return giftUnitRank(units[left]) < giftUnitRank(units[right])
	})
	return units
}

// giftUnitDisplayOrder 决定赠送预览 items 的展示顺序：新单位在前，旧单位垫底。
var giftUnitDisplayOrder = []string{UnitPerson, UnitShot, UnitRecord, UnitVideoScript, UnitHour}

// giftItemsForPacks 按"单包规格 × 包数"算出每个单位要下发的总量。
//
// 输出顺序固定（见 giftUnitDisplayOrder），保证同一份价目表每次预览返回的 items
// 顺序稳定，前端可以直接渲染。
func giftItemsForPacks(packs []incrementPack, numPacks int) ([]GiftPreviewItem, error) {
	if numPacks <= 0 {
		return nil, invalidf("packs must be a positive integer")
	}
	items := make([]GiftPreviewItem, 0, len(packs))
	for _, pack := range packs {
		cents, err := parseEntitlementCents("increments."+pack.Unit, pack.Size)
		if err != nil {
			return nil, invalidf("price list increments.%s %s", pack.Unit, err)
		}
		if cents > maxQuotaAmountCents/int64(numPacks) {
			return nil, invalidf("gift quota for unit %s would exceed the maximum quota amount", pack.Unit)
		}
		items = append(items, GiftPreviewItem{
			Unit:   pack.Unit,
			Quotas: centsToQuantity(cents * int64(numPacks)),
		})
	}
	return items, nil
}

// giftPacksByUnit 用 items 里各单位额度反推包数（E1 录单强校验）。
//
// 每个单位独立判定：quota / increment_size 必须整除且商为正整数。
// 不再要求「各单位包数一致」——获客三件套的包规格不同（2,000 张 / 100 篇 / 500 条），
// 强制一致会让「只赠 2,000 张图」永远无法成立（附录 2 缺口 #6）。
//
// 返回 单位→包数 与最大包数（审批阈值按最大包数判）。反推失败返回错误，由上层转 400。
func giftPacksByUnit(quotas Quantities, increments map[string]Decimal) (map[string]int, int, error) {
	values := make(map[string]Decimal)
	if len(quotas) > 0 {
		if err := json.Unmarshal(quotas, &values); err != nil {
			return nil, 0, errors.New("quotas is not a valid object")
		}
	}
	if len(values) == 0 {
		return nil, 0, errors.New("quotas is required")
	}

	units := make([]string, 0, len(values))
	for unit := range values {
		units = append(units, unit)
	}
	sort.SliceStable(units, func(left, right int) bool {
		return giftUnitRank(units[left]) < giftUnitRank(units[right])
	})

	packsByUnit := make(map[string]int, len(units))
	maxPacks := 0
	for _, rawUnit := range units {
		unit := normalizeEnum(rawUnit)
		if !IsValidUnit(unit) {
			return nil, 0, fmt.Errorf("quotas contains unsupported unit %q", rawUnit)
		}
		increment, ok := increments[unit]
		if !ok {
			return nil, 0, fmt.Errorf("quotas.%s is not part of any increment pack", unit)
		}
		incrementCents, err := parseEntitlementCents("increments."+unit, increment)
		if err != nil {
			return nil, 0, fmt.Errorf("price list increments.%s %s", unit, err)
		}
		quotaCents, err := parseEntitlementCents("quotas."+unit, values[rawUnit])
		if err != nil {
			return nil, 0, fmt.Errorf("quotas.%s %s", unit, err)
		}
		if quotaCents <= 0 {
			return nil, 0, fmt.Errorf("quotas.%s must be greater than 0", unit)
		}
		if quotaCents%incrementCents != 0 {
			return nil, 0, fmt.Errorf("quotas.%s = %s is not a whole multiple of the pack size %s",
				unit, values[rawUnit].String(), increment.String())
		}
		// 先在上限内比较商，再转 int，避免超大额度在 32 位 int 上溢出。
		if quotaCents/incrementCents > maxGiftPacks {
			return nil, 0, fmt.Errorf("quotas.%s implies more than %d packs, which exceeds the limit", unit, maxGiftPacks)
		}
		unitPacks := int(quotaCents / incrementCents)
		if unitPacks <= 0 {
			return nil, 0, fmt.Errorf("quotas.%s must be at least one increment pack", unit)
		}
		packsByUnit[unit] = unitPacks
		if unitPacks > maxPacks {
			maxPacks = unitPacks
		}
	}
	return packsByUnit, maxPacks, nil
}

// giftEquivalentCents 计算"相当于多少元"（用整数分运算）。
//
//   - perUnit=true（2027 按单位定价）：包数 × 所选单位包价之和；
//   - perUnit=false（旧单值价目）：一个包同时包含该产品所有增量单位，只按一个包价计一次。
func giftEquivalentCents(packs []incrementPack, numPacks int, perUnit bool) (int64, error) {
	if numPacks <= 0 {
		return 0, invalidf("packs must be a positive integer")
	}
	if len(packs) == 0 {
		return 0, invalidf("price list has no increment packs")
	}
	selected := packs
	if !perUnit {
		selected = packs[:1]
	}
	total := int64(0)
	for _, pack := range selected {
		packCents, err := parseAmountCents(pack.Price)
		if err != nil {
			return 0, invalidf("price list increment_price for unit %s %s", pack.Unit, err)
		}
		if packCents > maxOrderAmountCents/int64(numPacks) {
			return 0, invalidf("equivalent amount for %d packs exceeds the maximum order amount", numPacks)
		}
		line := packCents * int64(numPacks)
		if total > maxOrderAmountCents-line {
			return 0, invalidf("equivalent amount for %d packs exceeds the maximum order amount", numPacks)
		}
		total += line
	}
	return total, nil
}

// giftEquivalentForPacks 按「单位→包数」计算等价金额（录单时各单位的包数可以不同）。
func giftEquivalentForPacks(packs []incrementPack, packsByUnit map[string]int, perUnit bool) (int64, error) {
	total := int64(0)
	selected := packs
	if !perUnit {
		selected = packs[:1]
	}
	for _, pack := range selected {
		numPacks := packsByUnit[pack.Unit]
		if !perUnit {
			// 旧价目：任一份额的包数即整单包数。
			for _, count := range packsByUnit {
				if count > numPacks {
					numPacks = count
				}
			}
		}
		if numPacks <= 0 {
			continue
		}
		packCents, err := parseAmountCents(pack.Price)
		if err != nil {
			return 0, invalidf("price list increment_price for unit %s %s", pack.Unit, err)
		}
		if packCents > maxOrderAmountCents/int64(numPacks) {
			return 0, invalidf("equivalent amount for %d packs exceeds the maximum order amount", numPacks)
		}
		line := packCents * int64(numPacks)
		if total > maxOrderAmountCents-line {
			return 0, invalidf("equivalent amount exceeds the maximum order amount")
		}
		total += line
	}
	return total, nil
}

// unitOrderIndex 返回单位在 Units 里的声明顺序；未知单位排到最后。
func unitOrderIndex(unit string) int {
	for index, candidate := range Units {
		if candidate == unit {
			return index
		}
	}
	return len(Units)
}

// giftUnitRank 返回赠送预览里单位的展示优先级（见 giftUnitDisplayOrder）。
func giftUnitRank(unit string) int {
	for index, candidate := range giftUnitDisplayOrder {
		if candidate == unit {
			return index
		}
	}
	return len(giftUnitDisplayOrder) + unitOrderIndex(unit)
}

// centsToQuantity 把整数分转成"数量"文本：整数不补两位小数（500 而不是 500.00），
// 小数去掉尾随 0（40.50 → 40.5），与价目表 increments 里额度数量的写法一致。
func centsToQuantity(cents int64) Decimal {
	text := string(centsToDecimal(cents))
	if !strings.Contains(text, ".") {
		return Decimal(text)
	}
	text = strings.TrimSuffix(strings.TrimRight(text, "0"), ".")
	return Decimal(text)
}
