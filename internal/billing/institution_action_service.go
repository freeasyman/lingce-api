package billing

// 机构动作：正式开通 / 试用开通 / 加量 / 赠送 / 续期 / 加产品 / 延长试用 / 收款。
//
// 每个动作都在一个事务里完成「锁租户 → 建订单 → 发额度写流水 → 写服务期 →（可选）收款核销」。
// 两套分开后，新产品动作只写 subscription_periods / product_entitlements / tenant_feature_assignments，
// 不再同步 tenants 与 tenant_subscriptions（老产品数据由机构端自己维护）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/freeasyman/lingce-api/internal/permission"
	"github.com/jackc/pgx/v5"
)

// catalogProduct 是价目表里一个产品的标准档快照（开通/加量/续期算价与发放用）。
type catalogProduct struct {
	Code         string
	Name         string
	Annual       Decimal
	IncPrice     Decimal
	GateMode     string
	PricingModel string
	PriceVersion string
	Quotas       []quotaPair
	Increments   []quotaPair
	// Units 是按单位的价目（product_catalog_units）；旧价目没有按单位行时为空。
	Units CatalogUnitSet
}

// incrementPacks 返回该产品的可售增量包（按单位，per-unit 价目优先）。
func (p catalogProduct) incrementPacks() ([]incrementPack, error) {
	return incrementPacksFromPrices(p.Units, p.Increments, p.IncPrice)
}

// selectIncrementPack 按请求单位选出唯一增量包。
//
// 多单位产品必须显式选单位（获客三件套），否则无法判断「加图还是加篇」；
// 单单位产品不传单位时自动选中唯一包（保持旧调用方可用）。
func (p catalogProduct) selectIncrementPack(requestedUnit string) (incrementPack, error) {
	packs, err := p.incrementPacks()
	if err != nil {
		return incrementPack{}, err
	}
	if len(packs) == 0 {
		return incrementPack{}, invalidf("该产品没有可售增量包")
	}
	unit := normalizeEnum(requestedUnit)
	if unit == "" {
		if len(packs) > 1 {
			units := make([]string, 0, len(packs))
			for _, pack := range packs {
				units = append(units, pack.Unit)
			}
			return incrementPack{}, invalidf("产品 %s 有多个增量单位（%s），请选择要加量的单位",
				p.Code, strings.Join(units, "/"))
		}
		return packs[0], nil
	}
	for _, pack := range packs {
		if pack.Unit == unit {
			return pack, nil
		}
	}
	return incrementPack{}, invalidf("产品 %s 没有单位 %s 的增量包", p.Code, unit)
}

// subscriptionQuotas 返回标准订阅包含的基础量（开通与试用共用同一口径，P08）。
func (p catalogProduct) subscriptionQuotas() []quotaPair {
	quotas := make([]quotaPair, len(p.Quotas))
	copy(quotas, p.Quotas)
	return quotas
}

// hasUnit 判断产品「当前价目」里是否有该单位（基础量或增量包）。
//
// 人工调额度、按单位加量/赠量都只认价目里有的单位：价目是唯一事实来源，
// 不在价目里的单位既不能调、也不能发（客户总监 kehu 的价目里仍有 hour，照常可调）。
func (p catalogProduct) hasUnit(unit string) bool {
	unit = normalizeEnum(unit)
	for _, pair := range p.Quotas {
		if normalizeEnum(pair.Unit) == unit {
			return true
		}
	}
	for _, pair := range p.Increments {
		if normalizeEnum(pair.Unit) == unit {
			return true
		}
	}
	return false
}

// unitKeys 返回产品当前价目包含的单位（错误提示用）。
func (p catalogProduct) unitKeys() []string {
	seen := make(map[string]struct{}, len(p.Quotas)+len(p.Increments))
	units := make([]string, 0, len(p.Quotas)+len(p.Increments))
	for _, pair := range append(append([]quotaPair{}, p.Quotas...), p.Increments...) {
		unit := normalizeEnum(pair.Unit)
		if _, exists := seen[unit]; exists {
			continue
		}
		seen[unit] = struct{}{}
		units = append(units, unit)
	}
	sortStringsByUnitOrder(units)
	return units
}

// giftPackValueCents 返回「每单位赠 1 个增量包」的门市价等价金额（赠量计入订单 gift_amount）。
func (p catalogProduct) giftPackValueCents() (int64, error) {
	packs, err := p.incrementPacks()
	if err != nil {
		return 0, err
	}
	total := int64(0)
	for _, pack := range packs {
		cents, err := parseAmountCents(pack.Price)
		if err != nil {
			return 0, err
		}
		if total > maxOrderAmountCents-cents {
			return 0, invalidf("赠量等价金额超出上限")
		}
		total += cents
	}
	return total, nil
}

// loadCatalogProducts 取每个产品最新已生效价目版本的标准档（含按单位价目）。
func (s *InstitutionService) loadCatalogProducts(ctx context.Context) (map[string]catalogProduct, string, error) {
	items, err := s.service.repo.ListCatalog(ctx, CatalogFilter{})
	if err != nil {
		return nil, "", fmt.Errorf("load product catalog: %w", err)
	}
	unitRows, err := s.store.ListCatalogUnits(ctx, CatalogUnitFilter{})
	if err != nil {
		return nil, "", err
	}
	unitSets := indexedCatalogUnits(unitRows)
	products := make(map[string]catalogProduct, 8)
	priceVersion := ""
	for _, item := range effectiveCatalogVersions(items, s.today()) {
		if normalizeEnum(item.Edition) != EditionStandard {
			continue
		}
		units := unitSets[catalogUnitKey(item.ProductCode, EditionStandard, item.PriceVersion)]
		var quotas, increments []quotaPair
		if pricingModelOrDefault(item.PricingModel) == CatalogPricingPerUnit && len(units) > 0 {
			// 2027 起以按单位价目为准：基础量与包规格都从 product_catalog_units 取，
			// product_catalog 的 quotas/increments JSONB 只是镜像。
			quotas = subscriptionQuotasFromUnits(units)
			increments = incrementQuotasFromUnits(units)
		} else {
			quotas, err = parseQuotaMap(item.Quotas)
			if err != nil {
				return nil, "", fmt.Errorf("catalog %s quotas: %w", item.ProductCode, err)
			}
			increments, err = parseQuotaMap(item.Increments)
			if err != nil {
				return nil, "", fmt.Errorf("catalog %s increments: %w", item.ProductCode, err)
			}
		}
		// D18：标准订阅价 = Σ(基础量 × 单价)，派生计算。
		// per_unit 价目一律以派生值为准，并与库里的 annual_price 镜像对账：
		// 两者不一致说明价目被绕过接口改脏了，宁可报错也不能按错价收钱。
		annual := item.AnnualPrice
		if pricingModelOrDefault(item.PricingModel) == CatalogPricingPerUnit && len(units) > 0 {
			derived, ok, err := DeriveSubscriptionPrice(units)
			if err != nil {
				return nil, "", fmt.Errorf("catalog %s 订阅价派生: %w", item.ProductCode, err)
			}
			if ok {
				storedCents, err := parseAmountCents(item.AnnualPrice)
				if err != nil {
					return nil, "", fmt.Errorf("catalog %s annual_price: %w", item.ProductCode, err)
				}
				derivedCents, err := parseAmountCents(derived)
				if err != nil {
					return nil, "", fmt.Errorf("catalog %s 订阅价派生: %w", item.ProductCode, err)
				}
				if storedCents != derivedCents {
					return nil, "", fmt.Errorf(
						"价目不一致：%s %s 的 annual_price=%s，但 Σ 基础量 × 单价 = %s（D18 要求订阅价派生自单位价目）",
						item.ProductCode, item.PriceVersion, item.AnnualPrice, derived)
				}
				annual = derived
			}
		}
		products[normalizeEnum(item.ProductCode)] = catalogProduct{
			Code:         normalizeEnum(item.ProductCode),
			Name:         item.ProductName,
			Annual:       annual,
			IncPrice:     item.IncrementPrice,
			GateMode:     gateModeOrDefault(item.GateMode),
			PricingModel: pricingModelOrDefault(item.PricingModel),
			PriceVersion: item.PriceVersion,
			Quotas:       quotas,
			Increments:   increments,
			Units:        units,
		}
		if comparePriceVersion(item.PriceVersion, priceVersion) > 0 {
			priceVersion = item.PriceVersion
		}
	}
	return products, priceVersion, nil
}

// resolveProducts 按代码取产品；缺失返回 400（不是 404：请求里的产品代码不合法）。
func resolveCatalogProducts(index map[string]catalogProduct, codes []string) ([]catalogProduct, error) {
	products := make([]catalogProduct, 0, len(codes))
	for _, code := range codes {
		product, ok := index[normalizeEnum(code)]
		if !ok {
			return nil, invalidf("产品 %s 不在价目表中", code)
		}
		products = append(products, product)
	}
	return products, nil
}

// catalogOrderItems 把产品快照转成订单行（标准档、正式额度、年价）。
func catalogOrderItems(products []catalogProduct) ([]OrderItem, error) {
	items := make([]OrderItem, 0, len(products))
	for _, product := range products {
		quotas, err := encodeQuotaPairs(product.Quotas)
		if err != nil {
			return nil, err
		}
		items = append(items, OrderItem{
			ProductCode: product.Code,
			Edition:     EditionStandard,
			QuotaType:   QuotaTypeOfficial,
			Quotas:      quotas,
			Price:       product.Annual,
		})
	}
	return items, nil
}

// proratedCatalogOrderItems 把产品快照转成订单行（标准档、正式额度、按天折算门市价）。
// 每个产品的 price = round(年价 × 天数 / 365, 2)，与额度使用同一个 days。
func proratedCatalogOrderItems(products []catalogProduct, days int) ([]OrderItem, error) {
	items := make([]OrderItem, 0, len(products))
	for _, product := range products {
		quotas, err := encodeQuotaPairs(product.Quotas)
		if err != nil {
			return nil, err
		}
		price, err := prorateAnnualPrice(product.Annual, days)
		if err != nil {
			return nil, fmt.Errorf("product %s prorated price: %w", product.Code, err)
		}
		items = append(items, OrderItem{
			ProductCode: product.Code,
			Edition:     EditionStandard,
			QuotaType:   QuotaTypeOfficial,
			Quotas:      quotas,
			Price:       price,
		})
	}
	return items, nil
}

// encodeQuotaPairs 把 单位→数量 转成订单 items 所需的 JSONB 原文。
func encodeQuotaPairs(pairs []quotaPair) (Quantities, error) {
	values := make(map[string]json.Number, len(pairs))
	for _, pair := range pairs {
		unit := normalizeEnum(pair.Unit)
		if unit == "" {
			continue
		}
		values[unit] = json.Number(pair.Amount.String())
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("encode quotas: %w", err)
	}
	return Quantities(encoded), nil
}

// sumOrderItemCents 汇总订单行 price（分），用于校验 items 之和 == 门市价合计。
func sumOrderItemCents(items []OrderItem) (int64, error) {
	total := int64(0)
	for _, item := range items {
		cents, err := parseAmountCents(item.Price)
		if err != nil {
			return 0, fmt.Errorf("order item %s price: %w", item.ProductCode, err)
		}
		total += cents
	}
	return total, nil
}

// sameStringSet 判断两个字符串集合是否相等（忽略顺序与大小写）。
func sameStringSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	normalized := make(map[string]int, len(left))
	for _, item := range left {
		normalized[normalizeEnum(item)]++
	}
	for _, item := range right {
		normalized[normalizeEnum(item)]--
	}
	for _, count := range normalized {
		if count != 0 {
			return false
		}
	}
	return true
}

// orderAttribution 按当前归属决定订单来源与渠道/销售：
// 平台组织算直营，其它组织算渠道。
func (s *InstitutionService) orderAttribution(ctx context.Context, tenantID int64) (string, *int64, *int64) {
	ownership, err := s.store.GetCurrentOwnershipRow(ctx, tenantID)
	if err != nil || ownership == nil {
		return OrderSourceDirect, nil, nil
	}
	source := OrderSourceChannel
	if ownership.OrgID != nil {
		if channel, err := s.store.GetChannelRow(ctx, *ownership.OrgID); err == nil && normalizeEnum(channel.Type) == opsOrgTypePlatform {
			source = OrderSourceDirect
		}
	}
	return source, ownership.OrgID, ownership.SalesAdminID
}

// insertOrderWithRetryTx 写订单，order_no 撞号时换号重试（同一事务内）。
func (s *InstitutionService) insertOrderWithRetryTx(ctx context.Context, tx pgx.Tx, input institutionOrderInput) (Order, error) {
	for attempt := 0; attempt < 5; attempt++ {
		input.OrderNo = s.service.nextOrderNo()
		order, err := s.store.InsertInstitutionOrderTx(ctx, tx, input)
		if errors.Is(err, ErrOrderNoExists) {
			continue
		}
		if err != nil {
			return Order{}, err
		}
		return order, nil
	}
	return Order{}, fmt.Errorf("generate unique order number: %w", ErrOrderNoExists)
}

// requireTenantActive 校验机构未被停用（tenants.is_active=true）。
// 停用是覆盖态：恢复前不允许再开通/续费/加产品/加量等改变服务期的动作。
func requireTenantActive(base institutionBaseRow) error {
	if !base.IsActive {
		return &ConflictError{Sentinel: ErrTenantInactive, Message: MessageTenantInactive}
	}
	return nil
}

// rowActive 判断额度行是否仍处于「已开通/可用」状态（历史空值按 active 处理）。
// cleared/expired/voided 属于失效行，允许重新加产品时复用同一唯一键的行。
func rowActive(status string) bool {
	switch normalizeEnum(status) {
	case "", entitlementStatusActive:
		return true
	default:
		return false
	}
}

// requireOpenInstitution 校验机构已开通（有 active 服务期）。
// requireOpenInstitution 校验机构当前有生效中的主体合同（formal/trial 覆盖今天）。
// 唯一口径：合同行；不再读 PeriodID/status 与 account_mode。
func requireOpenInstitution(base institutionBaseRow, today time.Time) error {
	if primaryCoveringType(base, today) == "" {
		return ErrInstitutionNotOpened
	}
	return nil
}

// requireFormalInstitution 校验机构主体合同是正式（试用机构不能加量/赠送/续期）。
func requireFormalInstitution(base institutionBaseRow) error {
	if base.PeriodID != nil && normalizeEnum(base.PrimaryType) == string(contract.Trial) {
		return &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "试用机构请先转正式后再操作"}
	}
	return nil
}

// statusAfterPayment 按已收金额推导订单状态：收满 settled，部分收 paid，未收 created。
func statusAfterPayment(paid, payable Decimal) string {
	paidCents, err := parseAmountCents(paid)
	if err != nil {
		paidCents = 0
	}
	payableCents, err := parseAmountCents(payable)
	if err != nil {
		payableCents = 0
	}
	switch {
	case paidCents <= 0:
		return OrderStatusCreated
	case paidCents >= payableCents:
		return OrderStatusSettled
	default:
		return OrderStatusPaid
	}
}

// ---------------------------------------------------------------------------
// 正式开通
// ---------------------------------------------------------------------------

const (
	// formalActivationMinDays 是正式开通允许的最短服务期（结束日期 ≥ 今天 + 7 天）。
	formalActivationMinDays = 7
	// formalActivationMaxMonths 是正式开通允许的最长服务期（结束日期 ≤ 今天 + 36 个月）。
	formalActivationMaxMonths = 36
	// formalQuotaBaseDays 是额度折算基准：一年按 365 天发整份标准量。
	formalQuotaBaseDays = 365
)

// ActivateFormal 正式开通：写服务期 → 按产品发额度 → 记应收（订单）→ 可选记收款并核销。
//
// 额度按结束日期折算：每单位额度 = round(标准基础量 × 剩余天数 / 365)，最少 1；
// 剩余天数 = 结束日期 - 今天（今天算第 1 天、结束日当天不计），所以
// endDate = 今天 + 365 天时恰好原样发整年标准量，不会出现「一年差一」。
// 结束日期超过一年时，默认 annual 只延长有效期（发标准年量、收年价），
// 销售显式传 prorated 才按实际天数同比例增加额度与门市价。
func (s *InstitutionService) ActivateFormal(ctx context.Context, tenantID int64, req FormalActivationRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if err := requireTenantActive(base); err != nil {
		return nil, err
	}
	// 防呆（调研 R1）：已有生效中的正式合同时禁止再走「开通正式」，
	// 避免误操作把存量迁移/现有服务期整体覆盖；续期或加产品才是正确入口。
	// 不影响：未开通 / 已过期 / 试用（转正式走 FromTrial，主体合同是 trial）。
	if primaryCoveringType(base, s.today()) == string(contract.Formal) {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "该机构已有生效中的正式合同，请使用续期或加产品"}
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	endDate, err := parseDateOnly(req.EndDate)
	if err != nil {
		return nil, invalidf("到期日必须是 YYYY-MM-DD")
	}
	today := s.today()
	if !endDate.After(today) {
		return nil, invalidf("到期日需晚于今天")
	}
	// 剩余天数（今天算第 1 天、结束日不计）：365 天 = 整年标准量。
	days := daysUntil(endDate, today)
	if days < formalActivationMinDays {
		return nil, invalidf("结束日期至少为今天起 %d 天", formalActivationMinDays)
	}
	if endDate.After(today.AddDate(0, formalActivationMaxMonths, 0)) {
		return nil, invalidf("结束日期最长为今天起 %d 个月", formalActivationMaxMonths)
	}

	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	products, err := resolveCatalogProducts(index, req.ProductCodes)
	if err != nil {
		return nil, err
	}
	if err := validateSubscriptions(req.subscriptions, products); err != nil {
		return nil, err
	}
	// P12 / D8：赢客只服务咨询师，无咨询师岗位的机构默认不允许开通赢客。
	if err := s.requireConsultantForYingke(ctx, tenantID, products, req.AllowNoConsultant); err != nil {
		return nil, err
	}

	var bundle *BundleDefinition
	if req.BundleKey != "" {
		item, err := s.store.GetBundle(ctx, req.BundleKey)
		if err != nil {
			if errors.Is(err, ErrPeerNotFound) {
				return nil, invalidf("套餐不存在")
			}
			return nil, err
		}
		if !sameStringSet(item.Items, req.ProductCodes) {
			return nil, &ValidationError{Message: "套餐与勾选的产品不一致"}
		}
		bundle = &item
	}

	// 结束日期超过一年时的二选一（创始人拍板）：
	//   annual（默认）→ 只延长有效期，额度发标准年量、门市价收年价；
	//   prorated     → 额度与门市价都按 days/365 同比例增加。
	// days ≤ 365 时一律按天折算，忽略 quotaBasis（365 天与标准年等价）。
	prorated := days <= formalQuotaBaseDays || req.QuotaBasis == QuotaBasisProrated
	var items []OrderItem
	if prorated {
		// 门市价与额度同一口径：每个产品按同一个 days 折算年价，门市价合计 = Σ items。
		items, err = proratedCatalogOrderItems(products, days)
	} else {
		items, err = catalogOrderItems(products)
	}
	if err != nil {
		return nil, err
	}
	totalCents, err := sumOrderItemCents(items)
	if err != nil {
		return nil, err
	}
	orderType := OrderTypeSingle
	if bundle != nil {
		bundleCents, err := parseAmountCents(bundle.Price)
		if err != nil {
			return nil, fmt.Errorf("bundle price: %w", err)
		}
		totalCents = bundleCents
		orderType = OrderTypeBundle
	}
	// 门市价（totalCents，按天折算）不因折扣变化；折扣走销售政策，基数仍是
	// 折算后的门市价，应收 = 门市价 - 折扣。
	discountCents, policyReason, err := s.resolveActivationDiscount(ctx, totalCents, req, today)
	if err != nil {
		return nil, err
	}
	payableCents := totalCents - discountCents
	giftCents := int64(0)
	if req.FromTrial && req.GiftNewcomer {
		for _, product := range products {
			value, err := product.giftPackValueCents()
			if err != nil {
				return nil, fmt.Errorf("赠量等价金额 %s: %w", product.Code, err)
			}
			giftCents += value
		}
	}

	paidCents := int64(0)
	if req.Payment.Mode == "paid" {
		paidCents, err = parseAmountCents(req.Payment.Amount)
		if err != nil {
			return nil, invalidf("实收金额 %s", err)
		}
		if paidCents > payableCents {
			return nil, invalidf("实收金额不能大于应收金额")
		}
	}
	paidAt := today
	if req.Payment.Date != "" {
		parsed, err := parseDateOnly(req.Payment.Date)
		if err != nil {
			return nil, invalidf("到账日必须是 YYYY-MM-DD")
		}
		paidAt = parsed
	}

	total := centsToDecimal(totalCents)
	if err := distributeItemPrices(items, total); err != nil {
		return nil, err
	}
	// 分位精确：items 之和必须等于门市价合计（正常路径逐产品折算相加，
	// 分配器只在套餐等总额与单项相加不一致时兜底；这里再钉一次不变量）。
	itemTotalCents, err := sumOrderItemCents(items)
	if err != nil {
		return nil, err
	}
	if itemTotalCents != totalCents {
		return nil, fmt.Errorf("开通订单 items 合计 %s 与门市价合计 %s 不一致",
			centsToDecimal(itemTotalCents), total)
	}
	source, channelID, salesmanID := s.orderAttribution(ctx, tenantID)
	operator := s.service.resolveOperator(ctx, adminID)

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin formal activation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	order, err := s.insertOrderWithRetryTx(ctx, tx, institutionOrderInput{
		TenantID:         tenantID,
		OrderType:        orderType,
		Items:            items,
		TotalAmount:      total,
		PayableAmount:    centsToDecimal(payableCents),
		ListAmount:       total,
		DiscountAmount:   centsToDecimal(discountCents),
		GiftAmount:       centsToDecimal(giftCents),
		PolicyNo:         req.PolicyNo,
		PolicyReason:     policyReason,
		Source:           source,
		SalesmanID:       salesmanID,
		ChannelID:        channelID,
		PriceListVersion: priceVersion,
		Status:           OrderStatusCreated,
		Reason:           s.activationReason(req),
		PaidAmount:       "0",
		ActivatedBy:      &adminID,
	})
	if err != nil {
		return nil, err
	}

	// 试用转正式：先作废这些产品的试用额度（界面与通知函都承诺"试用额度作废"）。
	if req.FromTrial {
		codes := make([]string, 0, len(products))
		for _, product := range products {
			codes = append(codes, product.Code)
		}
		if err := s.store.clearTrialEntitlementsTx(ctx, tx, tenantID, codes, operator); err != nil {
			return nil, err
		}
	}

	reason := s.activationReason(req) + "（订单 " + order.OrderNo + "）"
	// annual 超过一年时额度不随天数放大：用 365 天让 activationGrants 发标准年量。
	grantDays := days
	if !prorated {
		grantDays = formalQuotaBaseDays
	}
	for _, product := range products {
		grants, err := s.activationGrants(product, req.FromTrial && req.GiftNewcomer, grantDays)
		if err != nil {
			return nil, err
		}
		for _, grant := range grants {
			if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteSet, tenantID,
				product.Code, grant.Unit, EditionStandard, QuotaTypeOfficial, grant.Amount, formatDateOnly(endDate)); err != nil {
				return nil, err
			}
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, grant.Unit,
				grant.Amount, LedgerSourcePurchase, reason, &order.ID, operator); err != nil {
				return nil, err
			}
		}
	}

	if err := s.store.CloseActivePeriodTx(ctx, tx, tenantID, PeriodStatusTerminated); err != nil {
		return nil, err
	}
	periodID, err := s.store.InsertActivePeriodTx(ctx, tx, tenantID, today, endDate, PeriodSourceActivation, string(contract.Formal))
	if err != nil {
		return nil, err
	}
	if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
		return nil, err
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeFormal); err != nil {
		return nil, err
	}

	if paidCents > 0 {
		if _, err := s.createPaymentAndAllocateTx(ctx, tx, paymentAllocationInput{
			TenantID:    tenantID,
			Payer:       firstNonEmpty(base.Legal, base.Name),
			Amount:      centsToDecimal(paidCents),
			ReceivedOn:  paidAt,
			Method:      req.Payment.Method,
			Note:        "开通收款（订单 " + order.OrderNo + "）",
			ActorID:     adminID,
			OrderID:     order.ID,
			OrderAmount: centsToDecimal(paidCents),
		}); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit formal activation transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// activationGrants 返回正式开通要发放的逐单位额度：
// 标准档按结束日期折算（round(标准量 × 天数 / 365)，最少 1；天数=365 时原样发放整年量；
// 超过一年且选择 annual 时调用方传 365，这里同样发标准年量），
// 试用转正式且勾选新客包时，每产品 1 个增量包按原样赠送（赠量不按天折算）。
// 同一单位在标准档与增量包里都出现时先相加再写库，避免 set 语义把前面的额度覆盖掉。
func (s *InstitutionService) activationGrants(product catalogProduct, giftNewcomer bool, days int) ([]quotaPair, error) {
	amounts := make(map[string]Decimal, len(product.Quotas)+len(product.Increments))
	order := make([]string, 0, len(product.Quotas)+len(product.Increments))
	appendAmount := func(unit string, amount Decimal) {
		unit = normalizeEnum(unit)
		if unit == "" {
			return
		}
		if _, exists := amounts[unit]; !exists {
			order = append(order, unit)
			amounts[unit] = amount
			return
		}
		amounts[unit] = sumDecimal(amounts[unit], amount)
	}
	for _, quota := range product.Quotas {
		amount := quota.Amount
		// 天数恰好 365 时直接发标准量，避免浮点折算让「开一年」差一。
		if days != formalQuotaBaseDays {
			scaled, err := scaleQuotaWhole(quota.Amount, int64(days), formalQuotaBaseDays)
			if err != nil {
				return nil, fmt.Errorf("formal quota %s/%s: %w", product.Code, quota.Unit, err)
			}
			amount = scaled
		}
		appendAmount(quota.Unit, amount)
	}
	if giftNewcomer {
		for _, inc := range product.Increments {
			appendAmount(inc.Unit, inc.Amount)
		}
	}
	pairs := make([]quotaPair, 0, len(order))
	for _, unit := range order {
		pairs = append(pairs, quotaPair{Unit: unit, Amount: amounts[unit]})
	}
	return pairs, nil
}

// validateSubscriptions 校验「选产品 + 选订阅」：每个产品都必须选中一个存在的订阅。
//
// 当前每个产品只有一个 standard 订阅（D4 无能力费名目、无档位），
// 这里仍显式校验，避免前端传了不存在的订阅码却静默按标准档开通。
func validateSubscriptions(subscriptions map[string]string, products []catalogProduct) error {
	for _, product := range products {
		subscription := strings.TrimSpace(subscriptions[product.Code])
		if subscription == "" {
			subscription = StandardSubscriptionCode
		}
		if subscription != StandardSubscriptionCode {
			return invalidf("产品 %s 没有订阅 %s（当前只有 standard 订阅）", product.Code, subscription)
		}
	}
	return nil
}

// requireConsultantForYingke 校验「医生不做销售分析」：开通/试用赢客要求机构存在咨询师岗位。
//
// allow=true 是超管显式放行（记录在订单原因/审计里），用于存量机构或特殊商务场景。
func (s *InstitutionService) requireConsultantForYingke(
	ctx context.Context, tenantID int64, products []catalogProduct, allow bool,
) error {
	selected := false
	for _, product := range products {
		if product.Code == "yingke" {
			selected = true
			break
		}
	}
	if !selected || allow {
		return nil
	}
	has, err := s.store.TenantHasRole(ctx, tenantID, "consultant")
	if err != nil {
		return err
	}
	if !has {
		return invalidf("该机构还没有咨询师岗位。赢客专家只服务咨询师，请先在员工管理里添加咨询师；" +
			"确需先开通请由主管显式放行")
	}
	return nil
}

// resolveActivationDiscount 解析并校验开通时的折扣（销售政策）。
//
// 返回折扣额（分）与订单上的政策说明；门市价不动，应收 = 门市价 - 折扣。
func (s *InstitutionService) resolveActivationDiscount(
	ctx context.Context, listCents int64, req FormalActivationRequest, today time.Time,
) (int64, string, error) {
	discountCents := int64(0)
	if strings.TrimSpace(string(req.DiscountAmount)) != "" {
		cents, err := parseAmountCents(req.DiscountAmount)
		if err != nil {
			return 0, "", invalidf("折扣金额 %s", err)
		}
		discountCents = cents
	}
	if discountCents > listCents {
		return 0, "", invalidf("折扣金额不能大于门市价 %s 元", centsToDecimal(listCents))
	}
	if req.PolicyNo == "" {
		if discountCents > 0 {
			return 0, "", invalidf("有折扣时必须填销售政策号")
		}
		return 0, "", nil
	}

	policy, err := s.store.GetSalesPolicy(ctx, req.PolicyNo)
	if errors.Is(err, ErrSalesPolicyNotFound) {
		return 0, "", invalidf("销售政策号 %s 不存在，请先在销售政策里登记", req.PolicyNo)
	}
	if err != nil {
		return 0, "", err
	}
	if err := policy.ValidateWindow(today); err != nil {
		return 0, "", err
	}
	if discountCents > 0 {
		if err := policy.ValidateDiscount(listCents, discountCents); err != nil {
			return 0, "", err
		}
	}
	if req.FromTrial && req.GiftNewcomer && !policy.CoversGift() {
		return 0, "", invalidf("销售政策 %s 不适用于赠量（类型 %s）", policy.PolicyNo, policy.PolicyType)
	}
	reason := req.PolicyReason
	if reason == "" {
		reason = policy.Name
	}
	return discountCents, reason, nil
}

func (s *InstitutionService) activationReason(req FormalActivationRequest) string {
	if req.FromTrial {
		return "试用转正式"
	}
	return "开通"
}

// ---------------------------------------------------------------------------
// 试用开通
// ---------------------------------------------------------------------------

// ActivateTrial 试用开通：额度 = 标准档 × 试用天数 ÷ 365（每单位最少 1），收款恒为 0。
func (s *InstitutionService) ActivateTrial(ctx context.Context, tenantID int64, req TrialActivationRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	// 试用重开规则：当前没有「生效中的主体合同」即可开通（未开通/已过期均可），
	// 到期日一律从今天起算；生效中的机构请走延长试用或体验，不覆盖生效合同。
	if !base.IsActive {
		return nil, &ConflictError{Sentinel: ErrTenantInactive, Message: MessageTenantInactive}
	}
	if primaryCoveringType(base, s.today()) != "" {
		return nil, &ConflictError{
			Sentinel: ErrPeerConflict,
			Message:  "该机构当前有生效中的服务期，不能重复开通试用；试用续期请用「延长试用」",
		}
	}
	// 业务规则：最多免费试用 2 次；第 3 次起需要主管权限（平台/超管）。
	trialCount, err := s.store.CountTrialContracts(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if trialCount >= 2 {
		scope, scopeErr := s.store.GetAdminScope(ctx, adminID)
		if scopeErr != nil {
			return nil, scopeErr
		}
		if !scope.CanSeeAll {
			return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: fmt.Sprintf("该机构已试用 %d 次，再次开通试用需要主管权限", trialCount)}
		}
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	products, err := resolveCatalogProducts(index, req.ProductCodes)
	if err != nil {
		return nil, err
	}
	if err := s.requireConsultantForYingke(ctx, tenantID, products, req.AllowNoConsultant); err != nil {
		return nil, err
	}

	// 开通试用前先补齐机构基础权限（管理员默认菜单 + 标准角色默认菜单 + 管理员产品权限），
	// 兜住手工建档/历史机构，避免试用开完但账号仍然 403。幂等。
	if err := s.ensureInstitutionAccessBaseline(ctx, tenantID); err != nil {
		return nil, err
	}

	today := s.today()
	days := int64(req.Days)
	// 「N 天试用」按含首尾计算：今天算第 1 天，到期日 = 今天 + N - 1。
	// 否则 14 天试用实际跨 15 天，和通知函上「共 14 天」对不上。
	endDate := addDaysDate(today, int(req.Days)-1)
	quotasByProduct := make(map[string][]quotaPair, len(products))
	for _, product := range products {
		baseQuotas := product.subscriptionQuotas()
		quotas := make([]quotaPair, 0, len(baseQuotas))
		for _, quota := range baseQuotas {
			// 试用额度按天折算后取整（最少 1），保证存储/页面/PDF 三处一致。
			amount, err := scaleQuotaWhole(quota.Amount, days, 365)
			if err != nil {
				return nil, fmt.Errorf("trial quota %s/%s: %w", product.Code, quota.Unit, err)
			}
			quotas = append(quotas, quotaPair{Unit: quota.Unit, Amount: amount})
		}
		quotasByProduct[product.Code] = quotas
	}

	items := make([]OrderItem, 0, len(products))
	for _, product := range products {
		quotas, err := encodeQuotaPairs(quotasByProduct[product.Code])
		if err != nil {
			return nil, err
		}
		items = append(items, OrderItem{
			ProductCode: product.Code,
			Edition:     EditionTrial,
			QuotaType:   QuotaTypeTrial,
			Quotas:      quotas,
			Price:       "0",
		})
	}
	source, channelID, salesmanID := s.orderAttribution(ctx, tenantID)
	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("试用开通 %d 天", req.Days)

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin trial activation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	order, err := s.insertOrderWithRetryTx(ctx, tx, institutionOrderInput{
		TenantID:         tenantID,
		OrderType:        OrderTypeTrial,
		Items:            items,
		TotalAmount:      "0",
		PayableAmount:    "0",
		Source:           source,
		SalesmanID:       salesmanID,
		ChannelID:        channelID,
		PriceListVersion: priceVersion,
		Status:           OrderStatusCreated,
		Reason:           reason,
		PaidAmount:       "0",
		ActivatedBy:      &adminID,
	})
	if err != nil {
		return nil, err
	}

	for _, product := range products {
		for _, quota := range quotasByProduct[product.Code] {
			if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteSet, tenantID,
				product.Code, quota.Unit, EditionTrial, QuotaTypeTrial, quota.Amount, formatDateOnly(endDate)); err != nil {
				return nil, err
			}
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, quota.Unit,
				quota.Amount, LedgerSourceTrial, reason+"（订单 "+order.OrderNo+"）", &order.ID, operator); err != nil {
				return nil, err
			}
		}
	}

	closeStatus := PeriodStatusTerminated
	if base.ExpiredOn != nil {
		if end, parseErr := parseDateOnly(*base.ExpiredOn); parseErr == nil && end.Before(s.today()) {
			closeStatus = PeriodStatusExpired
		}
	}
	if err := s.store.CloseActivePeriodTx(ctx, tx, tenantID, closeStatus); err != nil {
		return nil, err
	}
	periodID, err := s.store.InsertActivePeriodTx(ctx, tx, tenantID, today, endDate, PeriodSourceTrial, string(contract.Trial))
	if err != nil {
		return nil, err
	}
	if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
		return nil, err
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeTrial); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit trial activation transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// SetTrialProducts 调整试用期的产品集合：新增产品发试用额度，移除产品暂停，
// 不改服务期、不生成订单、不产生应收。
func (s *InstitutionService) SetTrialProducts(ctx context.Context, tenantID int64, req SetTrialProductsRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, err
	}
	if normalizeEnum(base.PrimaryType) != string(contract.Trial) {
		return nil, &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "只有试用机构可以调整试用产品"}
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	index, _, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	products, err := resolveCatalogProducts(index, req.ProductCodes)
	if err != nil {
		return nil, err
	}
	today := s.today()
	endDate := today
	if base.ExpiredOn != nil {
		if parsed, err := parseDateOnly(*base.ExpiredOn); err == nil {
			endDate = parsed
		}
	}
	days := daysUntil(endDate, today)
	if days < 1 {
		days = 1
	}
	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("调整试用产品（保留 %d 天，免费）", days)
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin set trial products transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	activeTrial := make(map[string]struct{})
	for _, row := range rows {
		if normalizeEnum(row.QuotaType) == QuotaTypeTrial && normalizeEnum(row.Status) == entitlementStatusActive {
			activeTrial[normalizeEnum(row.ProductCode)] = struct{}{}
		}
	}
	for _, product := range products {
		if _, exists := activeTrial[product.Code]; exists {
			continue
		}
		for _, quota := range product.Quotas {
			amount, err := scaleQuotaWhole(quota.Amount, int64(days), 365)
			if err != nil {
				return nil, err
			}
			if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteSet, tenantID,
				product.Code, quota.Unit, EditionTrial, QuotaTypeTrial, amount, formatDateOnly(endDate)); err != nil {
				return nil, err
			}
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, quota.Unit,
				amount, LedgerSourceTrial, reason, nil, operator); err != nil {
				return nil, err
			}
		}
	}
	if err := s.store.DeactivateTrialProductsTx(ctx, tx, tenantID, req.ProductCodes, operator); err != nil {
		return nil, err
	}
	if base.PeriodID != nil {
		if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, *base.PeriodID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit set trial products transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// MigrateTrial 存量客户迁移试用：保留租户/账号/业务数据，按请求天数发放试用额度，
// 不生成订单、不产生应收、不发新客包；正式客户拒绝降级。默认天数由运营端选择（通常 14/30 天）。
func (s *InstitutionService) MigrateTrial(ctx context.Context, tenantID int64, req TrialActivationRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if err := requireTenantActive(base); err != nil {
		return nil, err
	}
	if normalizeEnum(base.PrimaryType) == string(contract.Formal) {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "正式客户不能降级为迁移试用，请单独处理"}
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	index, _, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	products, err := resolveCatalogProducts(index, req.ProductCodes)
	if err != nil {
		return nil, err
	}

	today := s.today()
	days := int64(req.Days)
	endDate := addDaysDate(today, int(days)-1)
	quotasByProduct := make(map[string][]quotaPair, len(products))
	for _, product := range products {
		baseQuotas := product.subscriptionQuotas()
		quotas := make([]quotaPair, 0, len(baseQuotas))
		for _, quota := range baseQuotas {
			amount, err := scaleQuotaWhole(quota.Amount, days, 365)
			if err != nil {
				return nil, fmt.Errorf("migration trial quota %s/%s: %w", product.Code, quota.Unit, err)
			}
			quotas = append(quotas, quotaPair{Unit: quota.Unit, Amount: amount})
		}
		quotasByProduct[product.Code] = quotas
	}

	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("存量迁移试用 %d 天（保留租户与账号，不收款）", days)
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin migration trial transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	for _, product := range products {
		for _, quota := range quotasByProduct[product.Code] {
			if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteSet, tenantID,
				product.Code, quota.Unit, EditionTrial, QuotaTypeTrial, quota.Amount, formatDateOnly(endDate)); err != nil {
				return nil, err
			}
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, quota.Unit,
				quota.Amount, LedgerSourceTrial, reason, nil, operator); err != nil {
				return nil, err
			}
		}
	}
	if err := s.store.CloseActivePeriodTx(ctx, tx, tenantID, PeriodStatusTerminated); err != nil {
		return nil, err
	}
	periodID, err := s.store.InsertActivePeriodTx(ctx, tx, tenantID, today, endDate, PeriodSourceTrial, string(contract.Trial))
	if err != nil {
		return nil, err
	}
	if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
		return nil, err
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeTrial); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit migration trial transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// ---------------------------------------------------------------------------
// 加量 / 赠送
// ---------------------------------------------------------------------------

// AddIncrement 加量：给已有产品追加增量包（按包计价，生成应收）。
func (s *InstitutionService) AddIncrement(ctx context.Context, tenantID int64, req IncrementRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, err
	}
	if err := requireFormalInstitution(base); err != nil {
		return nil, err
	}
	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	product, ok := index[req.Code]
	if !ok {
		return nil, invalidf("产品 %s 不在价目表中", req.Code)
	}
	pack, err := product.selectIncrementPack(req.Unit)
	if err != nil {
		return nil, err
	}
	unitPriceCents, err := parseAmountCents(pack.Price)
	if err != nil {
		return nil, fmt.Errorf("product %s increment_price.%s: %w", product.Code, pack.Unit, err)
	}
	totalCents := unitPriceCents * int64(req.Packs)
	amount, err := multiplyQuotaAmount(pack.Size, int64(req.Packs))
	if err != nil {
		return nil, err
	}
	grants := []quotaPair{{Unit: pack.Unit, Amount: amount}}

	return s.applyIncrement(ctx, tenantID, incrementActionInput{
		Product:      product,
		Grants:       grants,
		OrderType:    OrderTypeIncrement,
		Total:        centsToDecimal(totalCents),
		Reason:       fmt.Sprintf("加量：%s %s × %d 包", product.Name, UnitLabel(pack.Unit), req.Packs),
		LedgerSource: LedgerSourcePurchase,
		PriceVersion: priceVersion,
		AdminID:      adminID,
	})
}

// incrementActionInput 是加量与赠送共用的落库入参。
type incrementActionInput struct {
	Product   catalogProduct
	Grants    []quotaPair
	OrderType string
	// Total 是应收金额（加量=包价合计；赠送=0）。
	Total Decimal
	// Equivalent 是门市价等价金额：加量=Total；赠送=包价合计（记 gift_amount）。
	Equivalent   Decimal
	Reason       string
	LedgerSource string
	PriceVersion string
	AdminID      int64
	ApprovedBy   *int64
}

// applyIncrement 执行加量/赠送的共同事务：校验产品已开通 → 建订单 → 累加额度。
func (s *InstitutionService) applyIncrement(ctx context.Context, tenantID int64, input incrementActionInput) (*Institution, error) {
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin increment transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := s.applyIncrementTx(ctx, tx, tenantID, input); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit increment transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// applyIncrementTx 是加量/赠送的事务体（调用方负责提交/回滚）。
//
// 赠量审批流的「发放」也要复用这段逻辑：把订单与额度写在同一个事务里，
// 单据状态回填也在同一个事务内完成（见 gift_request_service.go）。
func (s *InstitutionService) applyIncrementTx(
	ctx context.Context, tx pgx.Tx, tenantID int64, input incrementActionInput,
) (Order, error) {
	today := s.today()
	source, channelID, salesmanID := s.orderAttribution(ctx, tenantID)
	operator := s.service.resolveOperator(ctx, input.AdminID)

	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return Order{}, err
	}
	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return Order{}, err
	}
	productRows := make([]Entitlement, 0, 4)
	for _, row := range rows {
		if normalizeEnum(row.ProductCode) == input.Product.Code && normalizeEnum(row.QuotaType) == QuotaTypeOfficial {
			productRows = append(productRows, row)
		}
	}
	if len(productRows) == 0 {
		return Order{}, ErrProductNotActive
	}
	periodEnd := productRows[0].PeriodEnd
	if periodEnd == "" {
		periodEnd = formatDateOnly(today)
	}

	items := []OrderItem{{
		ProductCode: input.Product.Code,
		Edition:     EditionStandard,
		QuotaType:   QuotaTypeOfficial,
		Quotas:      mustEncodeQuotas(input.Grants),
		Price:       incrementItemPrice(input),
	}}
	order, err := s.insertOrderWithRetryTx(ctx, tx, institutionOrderInput{
		TenantID:         tenantID,
		OrderType:        input.OrderType,
		Items:            items,
		TotalAmount:      incrementListAmount(input),
		PayableAmount:    input.Total,
		ListAmount:       incrementListAmount(input),
		GiftAmount:       incrementGiftAmount(input),
		DiscountAmount:   "0",
		Source:           source,
		SalesmanID:       salesmanID,
		ChannelID:        channelID,
		PriceListVersion: input.PriceVersion,
		Status:           OrderStatusCreated,
		Reason:           input.Reason,
		ApprovedBy:       input.ApprovedBy,
		PaidAmount:       "0",
		ActivatedBy:      &input.AdminID,
	})
	if err != nil {
		return Order{}, err
	}

	reason := input.Reason + "（订单 " + order.OrderNo + "）"
	for _, grant := range input.Grants {
		if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteAdd, tenantID,
			input.Product.Code, grant.Unit, EditionStandard, QuotaTypeOfficial, grant.Amount, periodEnd); err != nil {
			return Order{}, err
		}
		if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, input.Product.Code, grant.Unit,
			grant.Amount, input.LedgerSource, reason, &order.ID, operator); err != nil {
			return Order{}, err
		}
	}
	// 加量/赠送针对已开通产品：已有额度行由 ON CONFLICT 保留原 period_id，
	// 但如果本单新增了单位行，新行会是 active + NULL period（准入 JOIN 不上）。
	// 同一事务内把仍为 NULL 的行挂到当前 active 合同行，提交后不允许 NULL 行漏出。
	if err := attachTenantEntitlementsToActivePeriodTx(ctx, tx, tenantID); err != nil {
		return Order{}, err
	}
	return order, nil
}

// giftSinglePackValueCents 计算赠送 n 个同单位增量包的门市价等价金额。
func giftSinglePackValueCents(pack incrementPack, packs int) (int64, error) {
	if packs <= 0 {
		return 0, invalidf("包数至少 1")
	}
	cents, err := parseAmountCents(pack.Price)
	if err != nil {
		return 0, invalidf("增量包价 %s", err)
	}
	if cents > maxOrderAmountCents/int64(packs) {
		return 0, invalidf("赠量等价金额超出上限")
	}
	return cents * int64(packs), nil
}

// incrementItemPrice 返回加量/赠送订单行的门市价金额：
// 加量 = 包价合计；赠送 = 等价金额（订单应收仍为 0）。
func incrementItemPrice(input incrementActionInput) Decimal {
	if strings.TrimSpace(string(input.Equivalent)) != "" {
		return input.Equivalent
	}
	return input.Total
}

// incrementListAmount 返回加量/赠送订单的门市价：赠送不产生应收，门市价为 0，
// 等价金额记 gift_amount，避免被财务当成应收。
func incrementListAmount(input incrementActionInput) Decimal {
	if input.OrderType == OrderTypeGift {
		return "0"
	}
	return input.Total
}

// incrementGiftAmount 返回赠量等价金额（只有赠送单有值）。
func incrementGiftAmount(input incrementActionInput) Decimal {
	if input.OrderType == OrderTypeGift {
		return incrementItemPrice(input)
	}
	return "0"
}

// mustEncodeQuotas 编码额度对象；失败时退化为空对象（调用前的数据都来自库里，正常不会失败）。
func mustEncodeQuotas(pairs []quotaPair) Quantities {
	encoded, err := encodeQuotaPairs(pairs)
	if err != nil {
		return Quantities("{}")
	}
	return encoded
}

// ---------------------------------------------------------------------------
// 续期
// ---------------------------------------------------------------------------

// RenewInstitution 续期：延长服务期 + 发新增天数对应额度 + 上期余额结转一次。
//   - 整年续：新到期日 = 续费起点 + 12 个月 - 1 天；
//   - 按天续：新到期日 = 指定日期；
//   - 额度与价格口径与开通一致：addedDays > 365 时默认 annual（标准年量、年价）；
//     显式 prorated 才按 addedDays/365 同比例；addedDays ≤ 365 一律按天折算；
//   - 已过期：从今天重新起算（续费起点 = 当前到期日与今天取较晚者）。
func (s *InstitutionService) RenewInstitution(ctx context.Context, tenantID int64, req RenewRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	if base.PeriodID == nil {
		return nil, ErrInstitutionNotOpened
	}
	if err := requireTenantActive(base); err != nil {
		return nil, err
	}
	if err := requireFormalInstitution(base); err != nil {
		return nil, err
	}

	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}

	today := s.today()
	currentEnd := today
	if base.ExpiredOn != nil {
		if parsed, err := parseDateOnly(*base.ExpiredOn); err == nil {
			currentEnd = parsed
		}
	}
	renewFrom := currentEnd
	if renewFrom.Before(today) {
		renewFrom = today
	}

	newEnd := addServiceYear(renewFrom)
	addedDays := int(daysUntil(newEnd, renewFrom))
	if req.Mode == "custom" {
		parsed, err := parseDateOnly(req.EndDate)
		if err != nil {
			return nil, invalidf("新到期日必须是 YYYY-MM-DD")
		}
		if !parsed.After(currentEnd) || !parsed.After(today) {
			return nil, invalidf("新到期日需晚于当前到期日")
		}
		newEnd = parsed
		addedDays = int(daysUntil(newEnd, renewFrom))
	}

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin renewal transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}

	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	// 当前正式产品（official 行，含历史 cleared/expired 行），用于“不传 productCodes”的兼容口径。
	currentCodes := make([]string, 0, 6)
	seen := make(map[string]struct{}, 6)
	for _, row := range rows {
		code := normalizeEnum(row.ProductCode)
		if normalizeEnum(row.QuotaType) != QuotaTypeOfficial {
			continue
		}
		if _, exists := seen[code]; exists {
			continue
		}
		seen[code] = struct{}{}
		currentCodes = append(currentCodes, code)
	}
	sort.Strings(currentCodes)

	// 本次续费勾选的产品：传了 productCodes 就按勾选来（可减、可加），
	// 不传则沿用当前全部正式产品，保持旧接口行为。
	selectionProvided := req.ProductCodes != nil
	selectedCodes := req.ProductCodes
	if !selectionProvided {
		selectedCodes = currentCodes
		if len(selectedCodes) == 0 {
			return nil, &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "机构没有正式产品，不能续期"}
		}
	} else {
		for _, code := range selectedCodes {
			if _, ok := index[code]; !ok {
				return nil, invalidf("产品 %s 不在价目表中", code)
			}
		}
	}
	selected := make(map[string]bool, len(selectedCodes))
	for _, code := range selectedCodes {
		selected[code] = true
	}
	products := make([]catalogProduct, 0, len(selectedCodes))
	for _, code := range selectedCodes {
		if product, ok := index[code]; ok {
			products = append(products, product)
		}
	}
	if len(products) == 0 {
		return nil, &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "机构产品不在价目表中，无法续期"}
	}
	// 判断勾选产品是否已有可续的 official 行：
	// 只有 trial 行，或官方行已 cleared/expired（无可用 official 行）→ 走“新勾选”逻辑。
	renewed := make(map[string]bool, len(selectedCodes))
	for _, row := range rows {
		code := normalizeEnum(row.ProductCode)
		if !selected[code] || !renewalOfficialRowUsable(row) {
			continue
		}
		renewed[code] = true
	}
	// 与开通同一套口径：新增天数 > 365 时默认 annual（标准年量、年价），
	// 只有显式选 prorated 才把额度与门市价都按 addedDays/365 折算；
	// addedDays ≤ 365 一律按天折算（365 天与标准年等价）。
	prorated := addedDays <= formalQuotaBaseDays || req.QuotaBasis == QuotaBasisProrated
	var items []OrderItem
	if prorated {
		items, err = proratedCatalogOrderItems(products, addedDays)
	} else {
		items, err = catalogOrderItems(products)
	}
	if err != nil {
		return nil, err
	}
	amountCents, err := sumOrderItemCents(items)
	if err != nil {
		return nil, err
	}
	total := centsToDecimal(amountCents)
	if err := distributeItemPrices(items, total); err != nil {
		return nil, err
	}
	source, channelID, salesmanID := s.orderAttribution(ctx, tenantID)
	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("续期至 %s", formatDateOnly(newEnd))
	order, err := s.insertOrderWithRetryTx(ctx, tx, institutionOrderInput{
		TenantID:         tenantID,
		OrderType:        OrderTypeSingle,
		Items:            items,
		TotalAmount:      total,
		PayableAmount:    total,
		Source:           source,
		SalesmanID:       salesmanID,
		ChannelID:        channelID,
		PriceListVersion: priceVersion,
		Status:           OrderStatusCreated,
		Reason:           reason,
		PaidAmount:       "0",
		ActivatedBy:      &adminID,
	})
	if err != nil {
		return nil, err
	}
	ledgerReason := reason + "（订单 " + order.OrderNo + "）"

	// 服务期：优先顺延当前 active；没有（已到期/被手工终止）则新建一条。
	// 先确定续费后的合同行，新勾选产品的额度行要挂到这一期（period_id）。
	periodStart := renewFrom
	if base.StartedOn != nil && !currentEnd.Before(today) {
		if parsed, err := parseDateOnly(*base.StartedOn); err == nil {
			periodStart = parsed
		}
	}
	extended, err := s.store.ExtendActivePeriodTx(ctx, tx, tenantID, newEnd)
	if err != nil {
		return nil, err
	}
	periodID, err := func() (int64, error) {
		if extended {
			id, ok, err := s.store.ActivePeriodIDForUpdateTx(ctx, tx, tenantID)
			if err != nil {
				return 0, err
			}
			if !ok {
				return 0, &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "续期后未找到生效服务期"}
			}
			return id, nil
		}
		return s.store.InsertActivePeriodTx(ctx, tx, tenantID, periodStart, newEnd, PeriodSourceRenewal, string(contract.Formal))
	}()
	if err != nil {
		return nil, err
	}

	// annual 超过一年时额度不随天数放大：用 365 天让结转函数发标准年量。
	grantDays := addedDays
	if !prorated {
		grantDays = formalQuotaBaseDays
	}
	if err := s.applyRenewalEntitlementsTx(ctx, tx, tenantID, rows, index, newEnd, grantDays,
		selected, renewed, selectionProvided, ledgerReason, operator); err != nil {
		return nil, err
	}
	// 新勾选产品（无可用 official 行）：下期新建 official 行，标准量 × 系数，结转 0。
	if err := s.applyRenewalNewProductsTx(ctx, tx, tenantID, products, index, renewed, newEnd, grantDays,
		periodID, formatDateOnly(renewFrom), ledgerReason, operator); err != nil {
		return nil, err
	}
	// 新建服务期（非顺延）时，继续把历史 period_id 为空的额度行挂到本期（沿用既有行为）。
	if !extended {
		if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
			return nil, err
		}
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeFormal); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit renewal transaction: %w", err)
	}
	// 续费成功（事务已提交）后自动生成一份新通知函，与开通一致。
	// 出函失败只记日志：续费已经生效，不能让用户误以为续费失败而重复提交。
	if s.documents != nil {
		if _, err := s.documents.GenerateForRenewal(ctx, tenantID, adminID); err != nil {
			slog.Warn("generate notice letter after renewal failed", "tenant_id", tenantID, "error", err)
		}
	}
	return s.GetInstitution(ctx, tenantID)
}

// renewalOfficialRowUsable 判断一条额度行是否是“可续的 official 行”。
// cleared/expired 属于已失效状态，只有 trial 行或已 cleared/expired 的 official 行时，
// 产品视为“没有 official 可用行”，续期按新勾选逻辑创建下期 official 行。
func renewalOfficialRowUsable(row Entitlement) bool {
	if normalizeEnum(row.QuotaType) != QuotaTypeOfficial {
		return false
	}
	return normalizeEnum(row.Status) == "" || normalizeEnum(row.Status) == entitlementStatusActive
}

// renewalStandardGrantCents 返回某产品某单位在续期时发放的标准额度（分）：
// 标准档 × grantDays/365（grantDays=365 时原样发整年量）。
func renewalStandardGrantCents(index map[string]catalogProduct, productCode, unit string, grantDays int) (int64, error) {
	product, ok := index[normalizeEnum(productCode)]
	if !ok {
		return 0, nil
	}
	for _, quota := range product.Quotas {
		if normalizeEnum(quota.Unit) != normalizeEnum(unit) {
			continue
		}
		standardAmount := quota.Amount
		if grantDays != formalQuotaBaseDays {
			scaled, err := scaleQuotaWhole(quota.Amount, int64(grantDays), formalQuotaBaseDays)
			if err != nil {
				return 0, err
			}
			standardAmount = scaled
		}
		return parseEntitlementCents("standard quota", standardAmount)
	}
	return 0, nil
}

// applyRenewalEntitlementsTx 续期结转：
//   - 只处理本次勾选的产品；未勾选的产品行（额度、period_end、状态）一律不动，
//     由其在原 period_end 后自然失效（gate / 扣量按行判断，到期任务也会按行清零）；
//   - 正式额度：leftover = 上期剩余（balance），newRollover = leftover（只结转一次），
//     newGranted = 标准档（按 grantDays/365 折算，365 天原样）+ leftover，used 归零；
//     leftover 原样滚入，不随新增天数折算；
//   - 试用额度：直接清零（写 usage/expired 流水），不参与结转；显式勾选时只清勾选产品的，
//     不传 productCodes（兼容旧接口）时沿用旧行为清全部试用行；
//   - 没有可用 official 行的勾选产品跳过，由 applyRenewalNewProductsTx 新建下期 official 行。
//
// grantDays 由调用方按 quotaBasis 算好：annual 超过一年时传 365（标准年量），
// prorated 或 addedDays ≤ 365 时传 addedDays。
func (s *InstitutionService) applyRenewalEntitlementsTx(ctx context.Context, tx pgx.Tx, tenantID int64,
	rows []Entitlement, index map[string]catalogProduct, newEnd time.Time, grantDays int,
	selected, renewed map[string]bool, selectionProvided bool, reason, operator string) error {
	periodEnd := formatDateOnly(newEnd)
	for _, row := range rows {
		code := normalizeEnum(row.ProductCode)
		if normalizeEnum(row.QuotaType) == QuotaTypeTrial {
			// 显式勾选时，未勾选产品的试用行也不动（保持现状）。
			if selectionProvided && !selected[code] {
				continue
			}
			balanceCents, err := parseEntitlementCents("balance", row.Balance)
			if err != nil {
				return fmt.Errorf("renew trial row %s/%s: %w", row.ProductCode, row.Unit, err)
			}
			if balanceCents > 0 {
				if err := s.store.InsertUsageLedgerTx(ctx, tx, tenantID, row.ProductCode, row.Unit,
					Decimal(centsToDecimal(-balanceCents)), ledgerSourceExpired, reasonTrialExpired, operator); err != nil {
					return err
				}
			}
			if err := s.store.UpdateEntitlementRowTx(ctx, tx, tenantID, row,
				"0", "0", "0", "0", periodEnd, entitlementStatusCleared); err != nil {
				return err
			}
			continue
		}

		// 未勾选的产品保持现状；没有可用 official 行的勾选产品交给新建逻辑。
		if !selected[code] || !renewed[code] {
			continue
		}
		balanceCents, err := parseEntitlementCents("balance", row.Balance)
		if err != nil {
			return fmt.Errorf("renew row %s/%s: %w", row.ProductCode, row.Unit, err)
		}
		rolloverCents, err := parseEntitlementCents("rollover_bal", row.RolloverBal)
		if err != nil {
			return fmt.Errorf("renew row %s/%s: %w", row.ProductCode, row.Unit, err)
		}
		// 只结转「本期自己没用完的」：上期结转来的部分清零（与既有续费口径一致）。
		leftoverCents := balanceCents - rolloverCents
		if leftoverCents < 0 {
			leftoverCents = 0
		}
		standardCents, err := renewalStandardGrantCents(index, row.ProductCode, row.Unit, grantDays)
		if err != nil {
			return err
		}
		newGranted := standardCents + leftoverCents
		status := entitlementStatusActive
		switch {
		case newGranted > 0:
			status = entitlementStatusActive
		case entitlementRenewableStatus(row.Status):
			// 已勾选的产品即使本期发放量为 0，也保持 active（额度用完，仍可进入产品）。
			status = entitlementStatusActive
		default:
			status = row.Status
		}

		if leftoverCents > 0 {
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, row.ProductCode, row.Unit,
				Decimal(centsToDecimal(leftoverCents)), ledgerSourceRollover, reasonRollover, nil, operator); err != nil {
				return err
			}
		}
		if standardCents > 0 {
			if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, row.ProductCode, row.Unit,
				Decimal(centsToDecimal(standardCents)), LedgerSourcePurchase, reason, nil, operator); err != nil {
				return err
			}
		}
		if err := s.store.UpdateEntitlementRowTx(ctx, tx, tenantID, row,
			Decimal(centsToDecimal(newGranted)), "0", Decimal(centsToDecimal(leftoverCents)),
			Decimal(centsToDecimal(newGranted)), periodEnd, status); err != nil {
			return err
		}
	}
	return nil
}

// applyRenewalNewProductsTx 给本次新勾选、且当前没有可用 official 行的产品创建下期正式额度：
// 标准量 × 系数（grantDays/365），结转 0，period_id = 续费后的合同行，period_end = newEnd，
// effective_from = 续费起点（下期起点），status = active，并写 grant 流水。
func (s *InstitutionService) applyRenewalNewProductsTx(ctx context.Context, tx pgx.Tx, tenantID int64,
	products []catalogProduct, index map[string]catalogProduct, renewed map[string]bool,
	newEnd time.Time, grantDays int, periodID int64, effectiveFrom, reason, operator string) error {
	periodEnd := formatDateOnly(newEnd)
	for _, product := range products {
		if renewed[product.Code] {
			continue
		}
		for _, quota := range product.Quotas {
			standardCents, err := renewalStandardGrantCents(index, product.Code, quota.Unit, grantDays)
			if err != nil {
				return err
			}
			amount := Decimal(centsToDecimal(standardCents))
			if err := s.store.InsertRenewalOfficialEntitlementTx(ctx, tx, tenantID,
				product.Code, quota.Unit, amount, periodEnd, periodID, effectiveFrom); err != nil {
				return err
			}
			if standardCents > 0 {
				if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, quota.Unit,
					amount, LedgerSourcePurchase, reason, nil, operator); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// 加产品
// ---------------------------------------------------------------------------

// AddProduct 老客户中途加一个新产品：按剩余天数折算金额与额度（不足 30 天按 30 天）。
func (s *InstitutionService) AddProduct(ctx context.Context, tenantID int64, req AddProductRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, err
	}
	isTrial := normalizeEnum(base.PrimaryType) == string(contract.Trial)
	index, priceVersion, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	product, ok := index[req.Code]
	if !ok {
		return nil, invalidf("产品 %s 不在价目表中", req.Code)
	}
	if isTrial {
		return s.addTrialProduct(ctx, tenantID, base, product, adminID)
	}

	today := s.today()
	endDate := today
	if base.ExpiredOn != nil {
		if parsed, err := parseDateOnly(*base.ExpiredOn); err == nil {
			endDate = parsed
		}
	}
	days := daysUntil(endDate, today)
	if days < 30 {
		days = 30
	}
	annualCents, err := parseAmountCents(product.Annual)
	if err != nil {
		return nil, fmt.Errorf("product %s annual_price: %w", product.Code, err)
	}
	amountCents := int64(math.Round(float64(annualCents) * float64(days) / 365))
	if amountCents < 1 {
		amountCents = 1
	}
	total := centsToDecimal(amountCents)

	grants := make([]quotaPair, 0, len(product.Quotas))
	for _, quota := range product.Quotas {
		amount, err := scaleQuotaAmount(quota.Amount, int64(days), 365)
		if err != nil {
			return nil, err
		}
		grants = append(grants, quotaPair{Unit: quota.Unit, Amount: amount})
	}
	source, channelID, salesmanID := s.orderAttribution(ctx, tenantID)
	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("加产品：%s（%d 天折算）", product.Name, days)

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin add product transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if normalizeEnum(row.ProductCode) == product.Code &&
			normalizeEnum(row.QuotaType) == QuotaTypeOfficial &&
			(rowActive(row.Status)) {
			return nil, ErrProductAlreadyActive
		}
	}

	items := []OrderItem{{
		ProductCode: product.Code,
		Edition:     EditionStandard,
		QuotaType:   QuotaTypeOfficial,
		Quotas:      mustEncodeQuotas(grants),
		Price:       total,
	}}
	order, err := s.insertOrderWithRetryTx(ctx, tx, institutionOrderInput{
		TenantID:         tenantID,
		OrderType:        OrderTypeSingle,
		Items:            items,
		TotalAmount:      total,
		PayableAmount:    total,
		Source:           source,
		SalesmanID:       salesmanID,
		ChannelID:        channelID,
		PriceListVersion: priceVersion,
		Status:           OrderStatusCreated,
		Reason:           reason,
		PaidAmount:       "0",
		ActivatedBy:      &adminID,
	})
	if err != nil {
		return nil, err
	}
	ledgerReason := reason + "（订单 " + order.OrderNo + "）"
	for _, grant := range grants {
		if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteAdd, tenantID,
			product.Code, grant.Unit, EditionStandard, QuotaTypeOfficial, grant.Amount, formatDateOnly(endDate)); err != nil {
			return nil, err
		}
		if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, grant.Unit,
			grant.Amount, LedgerSourcePurchase, ledgerReason, &order.ID, operator); err != nil {
			return nil, err
		}
	}
	if base.PeriodID != nil {
		if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, *base.PeriodID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit add product transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// addTrialProduct 给已开通的试用机构补一个试用产品：免费，按剩余试用天数折算，
// 到期日不变；不生成订单、不产生应收。
func (s *InstitutionService) addTrialProduct(ctx context.Context, tenantID int64, base institutionBaseRow, product catalogProduct, adminID int64) (*Institution, error) {
	today := s.today()
	endDate := today
	if base.ExpiredOn != nil {
		if parsed, err := parseDateOnly(*base.ExpiredOn); err == nil {
			endDate = parsed
		}
	}
	days := daysUntil(endDate, today)
	if days < 1 {
		days = 1
	}
	grants := make([]quotaPair, 0, len(product.Quotas))
	for _, quota := range product.Quotas {
		amount, err := scaleQuotaWhole(quota.Amount, int64(days), 365)
		if err != nil {
			return nil, err
		}
		grants = append(grants, quotaPair{Unit: quota.Unit, Amount: amount})
	}

	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("试用加产品：%s（剩余 %d 天折算，免费）", product.Name, days)
	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin trial add product transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if normalizeEnum(row.ProductCode) == product.Code &&
			normalizeEnum(row.QuotaType) == QuotaTypeTrial &&
			rowActive(row.Status) {
			return nil, ErrProductAlreadyActive
		}
	}
	for _, grant := range grants {
		if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteAdd, tenantID,
			product.Code, grant.Unit, EditionTrial, QuotaTypeTrial, grant.Amount, formatDateOnly(endDate)); err != nil {
			return nil, err
		}
		if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, product.Code, grant.Unit,
			grant.Amount, LedgerSourceTrial, reason, nil, operator); err != nil {
			return nil, err
		}
	}
	if base.PeriodID != nil {
		if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, *base.PeriodID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit trial add product transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// ---------------------------------------------------------------------------
// 延长试用
// ---------------------------------------------------------------------------

// ExtendTrial 延长试用：到期日后延、额度按同比例增加（不生成订单、不涉及收款）。
func (s *InstitutionService) ExtendTrial(ctx context.Context, tenantID int64, req ExtendTrialRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	req, err = req.normalize()
	if err != nil {
		return nil, err
	}
	if err := requireOpenInstitution(base, s.today()); err != nil {
		return nil, err
	}
	if normalizeEnum(base.PrimaryType) != string(contract.Trial) {
		return nil, &ConflictError{Sentinel: ErrInstitutionNotOpened, Message: "只有试用机构可以延长试用"}
	}
	index, _, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	today := s.today()
	currentEnd := today
	if base.ExpiredOn != nil {
		if parsed, err := parseDateOnly(*base.ExpiredOn); err == nil {
			currentEnd = parsed
		}
	}
	// 业务规则：单次最多延长 30 天；一条试用合同累计（开始→到期）不超过 60 天。
	if req.Days > 30 {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "单次最多延长 30 天"}
	}
	// 现到期日就是含首尾的最后一天，再延 N 天就是 +N
	newEnd := addDaysDate(currentEnd, req.Days)
	periodStart := today
	if base.StartedOn != nil {
		if parsed, err := parseDateOnly(*base.StartedOn); err == nil {
			periodStart = parsed
		}
	}
	// 延长试用按「从试用开始到新到期日」的总天数重算整额，再补差额：
	// 不用新增天数单独折算后叠加，避免两次取整累积误差。
	// 含首尾：2026-11-12 ~ 2026-12-02 是 21 天，不是 20 天
	totalDays := int64(newEnd.Sub(periodStart).Hours()/24) + 1
	if totalDays < 0 {
		totalDays = 0
	}
	if totalDays > 60 {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: fmt.Sprintf("试用累计最长 60 天，当前已 %d 天，无法再延长", totalDays-int64(req.Days))}
	}
	operator := s.service.resolveOperator(ctx, adminID)

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin extend trial transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	rows, err := s.store.LoadEntitlementRowsForUpdateTx(ctx, tx, tenantID)
	if err != nil {
		return nil, err
	}
	reason := fmt.Sprintf("延长试用 %d 天", req.Days)
	for _, row := range rows {
		if normalizeEnum(row.QuotaType) != QuotaTypeTrial {
			continue
		}
		product, ok := index[normalizeEnum(row.ProductCode)]
		if !ok {
			continue
		}
		var target Decimal
		for _, quota := range product.Quotas {
			if normalizeEnum(quota.Unit) != normalizeEnum(row.Unit) {
				continue
			}
			amount, err := scaleQuotaWhole(quota.Amount, totalDays, 365)
			if err != nil {
				return nil, err
			}
			target = amount
			break
		}
		if target == "" {
			continue
		}
		// 目标额 - 已发额 = 本次补发额（按整数分算，保证结果为整数）。
		targetCents, err := parseAmountCents(target)
		if err != nil {
			return nil, err
		}
		grantedCents, err := parseAmountCents(row.Granted)
		if err != nil {
			return nil, err
		}
		if targetCents <= grantedCents {
			continue
		}
		added := centsToDecimal(targetCents - grantedCents)
		if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteAdd, tenantID,
			row.ProductCode, row.Unit, row.Edition, QuotaTypeTrial, added, formatDateOnly(newEnd)); err != nil {
			return nil, err
		}
		if err := s.store.InsertGrantLedgerTx(ctx, tx, tenantID, row.ProductCode, row.Unit,
			added, LedgerSourceTrial, reason, nil, operator); err != nil {
			return nil, err
		}
	}
	extended, err := s.store.ExtendActivePeriodTx(ctx, tx, tenantID, newEnd)
	if err != nil {
		return nil, err
	}
	if !extended {
		return nil, ErrInstitutionNotOpened
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeTrial); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit extend trial transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}

// ensureInstitutionAccessBaseline 补齐机构的基础菜单权限，并给机构管理员补产品权限。
func (s *InstitutionService) ensureInstitutionAccessBaseline(ctx context.Context, tenantID int64) error {
	if s.tenantStore == nil {
		return nil
	}
	if err := s.tenantStore.EnsureInstitutionAccessBaseline(ctx, tenantID); err != nil {
		return fmt.Errorf("补机构菜单权限失败: %w", err)
	}
	rows, err := s.store.pool.Query(ctx, `
		SELECT DISTINCT e.id
		FROM employees e
		WHERE e.tenant_id = $1
		  AND e.deleted_at IS NULL
		  AND (
		      COALESCE(e.is_admin, FALSE)
		      OR COALESCE(e.is_primary, FALSE)
		      OR lower(trim(COALESCE(e.role, ''))) = 'admin'
		      OR EXISTS (
		          SELECT 1
		          FROM institution_employee_roles er
		          WHERE er.tenant_id = e.tenant_id
		            AND er.employee_id = e.id
		            AND lower(trim(COALESCE(er.role_code, ''))) = 'admin'
		      )
		  )
	`, tenantID)
	if err != nil {
		return fmt.Errorf("查询机构管理员失败: %w", err)
	}
	defer rows.Close()
	var adminIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("扫描机构管理员失败: %w", err)
		}
		adminIDs = append(adminIDs, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("遍历机构管理员失败: %w", err)
	}
	for _, adminEmployeeID := range adminIDs {
		if _, err := permission.EnsureInstitutionAdminGrants(ctx, s.store.pool, tenantID, adminEmployeeID, adminEmployeeID, false); err != nil {
			return fmt.Errorf("补管理员产品权限失败: %w", err)
		}
	}
	return nil
}

// RepairInstitutionAccess 批量补齐所有机构的菜单权限与管理员产品权限，返回处理结果。
func (s *InstitutionService) RepairInstitutionAccess(ctx context.Context, adminID int64) (map[string]any, error) {
	// 仅平台管理员可调用（handler 已限制 AllowedUserTypes=admin）。
	if adminID <= 0 {
		return nil, fmt.Errorf("admin id is required")
	}
	rows, err := s.store.pool.Query(ctx, `SELECT id FROM tenants WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("查询机构失败: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("扫描机构失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历机构失败: %w", err)
	}
	failures := make([]map[string]any, 0)
	repaired := 0
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if err := s.ensureInstitutionAccessBaseline(ctx, id); err != nil {
			failures = append(failures, map[string]any{"tenant_id": id, "error": err.Error()})
			continue
		}
		repaired++
	}
	return map[string]any{
		"total":    len(ids),
		"repaired": repaired,
		"failed":   len(failures),
		"errors":   failures,
	}, nil
}
