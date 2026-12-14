package billing

// 按单位的价目（product_catalog_units）与订阅/增量包校验。
//
// 背景：旧 product_catalog 只有一列 increment_price（NUMERIC 单值）与
// increments JSONB（{unit:包规格}），无法表达获客「图 +2,000=3,200 / 篇 +100=300 /
// 脚本 +500=1,500」三包三价。2027 起每单位一行：
//
//	product_catalog_units(product_code, edition, price_version, unit,
//	                      base_quota, unit_price, increment_size, increment_price)
//
// 订阅价由「Σ base_quota × unit_price」算出并校验（定价文 §3 的算式），
// 增量包单价由「increment_price ÷ increment_size」算出并校验「增量 ≥ 订阅」（定价文 §1 ⑥）。

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// CatalogUnit 是 product_catalog_units 的一行。
type CatalogUnit struct {
	ProductCode    string  `json:"product_code"`
	Edition        string  `json:"edition"`
	PriceVersion   string  `json:"price_version"`
	Unit           string  `json:"unit"`
	PriceModel     string  `json:"price_model"`
	BaseQuota      Decimal `json:"base_quota"`
	UnitPrice      Decimal `json:"unit_price"`
	IncrementSize  Decimal `json:"increment_size"`
	IncrementPrice Decimal `json:"increment_price"`
}

// CatalogUnitFilter 是按单位价目的查询条件（全部为空表示所有版本）。
type CatalogUnitFilter struct {
	ProductCode  string
	Edition      string
	PriceVersion string
}

// catalogUnitKey 是「产品 + 档位 + 版本」的索引键。
func catalogUnitKey(productCode, edition, priceVersion string) string {
	return normalizeEnum(productCode) + "\x00" + normalizeEnum(edition) + "\x00" + strings.TrimSpace(priceVersion)
}

// CatalogUnitSet 是一个价目版本下全部单位的价格，按单位键索引。
type CatalogUnitSet map[string]CatalogUnit

// indexedCatalogUnits 把逐单位价目按「产品+档位+版本」分组。
func indexedCatalogUnits(items []CatalogUnit) map[string]CatalogUnitSet {
	sets := make(map[string]CatalogUnitSet, 8)
	for _, item := range items {
		key := catalogUnitKey(item.ProductCode, item.Edition, item.PriceVersion)
		set, ok := sets[key]
		if !ok {
			set = make(CatalogUnitSet, 4)
			sets[key] = set
		}
		set[normalizeEnum(item.Unit)] = item
	}
	return sets
}

// parseScaledDecimal 把十进制文本按 scale 放大成整数（四舍五入到 scale 位）。
//
// 只用于价目校验（金额很小、精度固定），不参与订单金额写库；
// 订单金额仍走 parseAmountCents。返回溢出时给错误，避免静默算错。
func parseScaledDecimal(field, text string, scale int64) (int64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, nil
	}
	value, err := parseDecimalFloat(Decimal(text))
	if err != nil {
		return 0, invalidf("%s must be a decimal number", field)
	}
	if value < 0 {
		return 0, invalidf("%s must not be negative", field)
	}
	scaled := value * float64(scale)
	if scaled > 9.0e18 {
		return 0, invalidf("%s is too large", field)
	}
	return int64(scaled + 0.5), nil
}

// ValidateCatalogUnitPricing 校验一个价目版本的按单位价格：
//
//  1. 订阅价 = Σ(base_quota × unit_price)，与 annual_price 完全一致（差 1 分都算错）；
//  2. 每个增量包：increment_price ÷ increment_size ≥ unit_price（定价文 §1 ⑥「拆着买贵」）；
//  3. 整数单位（人次/张/篇/条）的基础量与包规格必须是整数（缺口 #11：不允许 0.33 人次）。
//
// legacy 版本（unit_price=0）只校验第 3 条，避免历史价目被新规则误伤。
func ValidateCatalogUnitPricing(productCode string, annualPrice Decimal, units []CatalogUnit) error {
	if len(units) == 0 {
		return invalidf("价目缺少按单位的价格行")
	}
	// 金额统一按 1e6 缩放：unit_price 4 位小数 × base_quota 2 位小数。
	totalScaled := int64(0)
	for _, item := range units {
		unit := normalizeEnum(item.Unit)
		if !IsValidUnit(unit) {
			return invalidf("%s 的价目包含不支持的单位 %q", productCode, item.Unit)
		}
		baseQuota, err := parseScaledDecimal("base_quota", item.BaseQuota.String(), 100)
		if err != nil {
			return err
		}
		if baseQuota > 0 && UnitIsIntegerOnly(unit) && baseQuota%100 != 0 {
			return invalidf("%s/%s 的订阅基础量 %s 不是整数（%s 只允许整数）",
				productCode, unit, item.BaseQuota.String(), UnitLabel(unit))
		}
		unitPrice, err := parseScaledDecimal("unit_price", item.UnitPrice.String(), 10000)
		if err != nil {
			return err
		}
		if unitPrice > 0 && baseQuota > 0 {
			lineScaled, ok := mulChecked(unitPrice, baseQuota)
			if !ok {
				return invalidf("%s/%s 的订阅金额超出可校验范围", productCode, unit)
			}
			if totalScaled > math.MaxInt64-lineScaled {
				return invalidf("%s 的订阅金额合计超出可校验范围", productCode)
			}
			totalScaled += lineScaled
		}
		incrementSize, err := parseScaledDecimal("increment_size", item.IncrementSize.String(), 100)
		if err != nil {
			return err
		}
		incrementPrice, err := parseScaledDecimal("increment_price", item.IncrementPrice.String(), 100)
		if err != nil {
			return err
		}
		if incrementSize > 0 && UnitIsIntegerOnly(unit) && incrementSize%100 != 0 {
			return invalidf("%s/%s 的增量包规格 %s 不是整数（%s 只允许整数）",
				productCode, unit, item.IncrementSize.String(), UnitLabel(unit))
		}
		if unitPrice > 0 && incrementSize > 0 {
			// increment_price ≥ unit_price × increment_size
			priceScaled, ok := mulChecked(incrementPrice, 10000)
			if !ok {
				return invalidf("%s/%s 的增量包金额超出可校验范围", productCode, unit)
			}
			requiredScaled, ok := mulChecked(unitPrice, incrementSize)
			if ok && priceScaled < requiredScaled {
				return invalidf("%s/%s 的增量包单价低于订阅单价（增量包 %s / %s < 单价 %s）",
					productCode, unit, item.IncrementPrice.String(), item.IncrementSize.String(), item.UnitPrice.String())
			}
		}
	}
	annualScaled, err := parseScaledDecimal("annual_price", annualPrice.String(), 100)
	if err != nil {
		return err
	}
	// 允许 1 分钱的误差：单价按 4 位小数存储，单价×量的反算可能有末位取整。
	if totalScaled > 0 {
		expected := annualScaled * 10000
		diff := expected - totalScaled
		if diff < 0 {
			diff = -diff
		}
		if diff > 10000 {
			return invalidf("%s 的订阅价 %s 与「Σ 基础量 × 单价」算出的 %s 不一致",
				productCode, annualPrice.String(), formatScaledAmount(totalScaled))
		}
	}
	return nil
}

// DeriveSubscriptionPrice 按「标准订阅费 = Σ(基础量 × 单价)」算出订阅价（D18）。
//
// 这是订阅价的唯一算法：product_catalog.annual_price 只是同一算式的落库镜像，
// 读价与算钱都必须以本函数为准（两者不一致时调用方应报错，不能静默按任一值收钱）。
// 只对有按单位价目的 per_unit 版本有意义；legacy 版本（unit_price=0）返回 false。
func DeriveSubscriptionPrice(units CatalogUnitSet) (Decimal, bool, error) {
	totalScaled := int64(0) // 1e6 缩放（元 × 1e6）：base_quota 2 位 × unit_price 4 位
	for _, unit := range orderedUnitKeys(units) {
		item := units[unit]
		baseCents, err := parseScaledDecimal("base_quota", item.BaseQuota.String(), 100)
		if err != nil {
			return "", false, err
		}
		priceScaled, err := parseScaledDecimal("unit_price", item.UnitPrice.String(), 10000)
		if err != nil {
			return "", false, err
		}
		if baseCents <= 0 || priceScaled <= 0 {
			continue
		}
		lineScaled, ok := mulChecked(baseCents, priceScaled)
		if !ok || totalScaled > math.MaxInt64-lineScaled {
			return "", false, invalidf("%s 的订阅金额超出可计算范围", item.ProductCode)
		}
		totalScaled += lineScaled
	}
	if totalScaled <= 0 {
		return "", false, nil
	}
	// 1e6 → 分：四舍五入到 1 分。
	cents := (totalScaled + 5000) / 10000
	return centsToDecimal(cents), true, nil
}

// formatScaledAmount 把 1e6 缩放的金额还原成「元」文本（仅用于错误提示）。
func formatScaledAmount(scaled int64) string {
	whole := scaled / 1_000_000
	remainder := scaled % 1_000_000
	if remainder == 0 {
		return fmt.Sprintf("%d", whole)
	}
	text := fmt.Sprintf("%d.%06d", whole, remainder)
	return strings.TrimRight(text, "0")
}

// subscriptionQuotasFromUnits 把按单位价目转成订阅基础量（单位→数量），顺序与 Units 一致。
func subscriptionQuotasFromUnits(units CatalogUnitSet) []quotaPair {
	pairs := make([]quotaPair, 0, len(units))
	for _, unit := range orderedUnitKeys(units) {
		item := units[unit]
		if cents, err := parseEntitlementCents("base_quota", item.BaseQuota); err != nil || cents <= 0 {
			continue
		}
		pairs = append(pairs, quotaPair{Unit: unit, Amount: item.BaseQuota})
	}
	return pairs
}

// incrementQuotasFromUnits 把按单位价目转成增量包规格（单位→每包数量）。
func incrementQuotasFromUnits(units CatalogUnitSet) []quotaPair {
	pairs := make([]quotaPair, 0, len(units))
	for _, unit := range orderedUnitKeys(units) {
		item := units[unit]
		if cents, err := parseEntitlementCents("increment_size", item.IncrementSize); err != nil || cents <= 0 {
			continue
		}
		pairs = append(pairs, quotaPair{Unit: unit, Amount: item.IncrementSize})
	}
	return pairs
}

// orderedUnitKeys 返回单位键的稳定顺序：先按 Units 声明顺序，未知单位按字典序。
func orderedUnitKeys(units CatalogUnitSet) []string {
	keys := make([]string, 0, len(units))
	for unit := range units {
		keys = append(keys, unit)
	}
	sortStringsByUnitOrder(keys)
	return keys
}

// sortStringsByUnitOrder 按 Units 声明顺序排序（未知单位排最后，保持字典序）。
func sortStringsByUnitOrder(units []string) {
	sort.SliceStable(units, func(left, right int) bool {
		return unitOrderIndex(units[left]) < unitOrderIndex(units[right])
	})
}

// mulChecked 做 int64 乘法并报告溢出。
func mulChecked(left, right int64) (int64, bool) {
	if left == 0 || right == 0 {
		return 0, true
	}
	if left > math.MaxInt64/right {
		return 0, false
	}
	return left * right, true
}
