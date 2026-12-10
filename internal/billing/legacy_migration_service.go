package billing

// 存量客户迁移：老客户（旧系统有订阅、新系统无生效合同）一次性把旧权利搬进新系统。
//
// 业务口径（已与业务方定死）：
//   - 有效期：旧起止日原样照搬（started_on/expired_on 用旧值），只读不可改；
//   - 额度：勾选产品 × 标准档 × 剩余天数 ÷ 365，四舍五入，每单位最少 1；
//     剩余天数 = (旧到期日 − 今天) + 1（含首尾）；
//   - 金额：0，不建订单，只写流水（source=legacy_migration）；
//   - 迁移是一次性动作，之后加产品走现有「加产品」；
//   - 旧系统（tenant_subscriptions / tenants.valid_*）只读，不动。
//
// 幂等：流水 idempotency_key = legacy:<租户>:<产品>:<单位>（不含批次），
// 先插流水（ON CONFLICT DO NOTHING）、插入成功才加额度；
// 同一产品重复迁移不会重复加额度（同一次调用勾多产品是同一事务）。
// 防呆：只要存在覆盖今天的 formal 主合同（不管来源是不是 legacy_migration）
// → 409「该机构已完成迁移，如需增加产品请使用加产品」；迁移是一次性动作，
// 之后加产品一律走现有「加产品」（正常付费），不存在 0 元补迁。

import (
	"context"
	"fmt"
	"time"

	"github.com/freeasyman/lingce-api/internal/contract"
)

// LegacyGrantKeyPrefix 是存量迁移发放流水的幂等键前缀。
const LegacyGrantKeyPrefix = "legacy"

// legacyGrantKey 生成存量迁移流水的幂等键（不含批次：同一产品重复迁移幂等）。
func legacyGrantKey(tenantID int64, productCode, unit string) string {
	return fmt.Sprintf("%s:%d:%s:%s", LegacyGrantKeyPrefix, tenantID, productCode, unit)
}

// legacyRemainingDays 返回迁移折算用的剩余天数：含首尾，即 (expiredOn − today) + 1。
// 与试用/加产品同一口径：满一年 1/1 ~ 12/31 = 365 天。
func legacyRemainingDays(expiredOn, today time.Time) int64 {
	if expiredOn.Before(today) {
		return 1
	}
	return int64(daysUntil(expiredOn, today)) + 1
}

// LegacySubscription 是旧系统订阅的只读快照（GET legacy-subscription 的 item）。
type LegacySubscription struct {
	StartedOn string `json:"startedOn"`
	ExpiredOn string `json:"expiredOn"`
	Source    string `json:"source"`
}

// MigrateLegacyRequest 是存量迁移的入参：运营手选的迁移产品（默认全不选）。
type MigrateLegacyRequest struct {
	ProductCodes []string `json:"productCodes"`
}

// normalize 校验入参：至少勾选一个产品、产品编码去重并归一化、数量受限。
func (r MigrateLegacyRequest) normalize() (MigrateLegacyRequest, error) {
	if len(r.ProductCodes) == 0 {
		return MigrateLegacyRequest{}, invalidf("至少勾选一个要迁移的产品")
	}
	codes := make([]string, 0, len(r.ProductCodes))
	seen := make(map[string]struct{}, len(r.ProductCodes))
	for _, raw := range r.ProductCodes {
		code := normalizeEnum(raw)
		if code == "" {
			return MigrateLegacyRequest{}, invalidf("产品编码不能为空")
		}
		if _, exists := seen[code]; exists {
			continue
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	if len(codes) > maxActiveProducts {
		return MigrateLegacyRequest{}, invalidf("一次最多迁移 %d 个产品", maxActiveProducts)
	}
	return MigrateLegacyRequest{ProductCodes: codes}, nil
}

// GetLegacySubscription 读旧系统订阅：tenant_subscriptions.started_on/expired_on，
// 缺列回退 start_date/end_date，再回退 tenants.valid_from/valid_to；
// 没有订阅或 expired_on <= 今天 → nil。只读，不动旧系统。
func (s *InstitutionService) GetLegacySubscription(ctx context.Context, tenantID, adminID int64) (*LegacySubscription, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	return s.legacySubscription(ctx, tenantID)
}

// legacySubscription 读旧订阅并过滤掉无数据/已到期的机构（内部复用）。
func (s *InstitutionService) legacySubscription(ctx context.Context, tenantID int64) (*LegacySubscription, error) {
	row, err := s.store.GetLegacySubscriptionRow(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if row == nil || row.ExpiredOn == "" {
		return nil, nil
	}
	expired, err := parseDateOnly(row.ExpiredOn)
	if err != nil {
		return nil, nil
	}
	if !expired.After(s.today()) {
		return nil, nil
	}
	return &LegacySubscription{StartedOn: row.StartedOn, ExpiredOn: row.ExpiredOn, Source: LegacyGrantKeyPrefix}, nil
}

// MigrateLegacy 存量迁移：同一事务里写合同行 + 折算额度 + 幂等流水，不建订单、不动旧系统。
func (s *InstitutionService) MigrateLegacy(ctx context.Context, tenantID int64, req MigrateLegacyRequest, adminID int64) (*Institution, error) {
	if err := s.requireTenantAccess(ctx, tenantID, adminID); err != nil {
		return nil, err
	}
	req, err := req.normalize()
	if err != nil {
		return nil, err
	}
	base, err := s.store.GetInstitutionBase(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	legacy, err := s.legacySubscription(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if legacy == nil {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "旧系统订阅不存在或已到期"}
	}

	today := s.today()
	if base.PausedAt != nil {
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "暂停中的机构请先恢复"}
	}
	switch primaryCoveringType(base, today) {
	case string(contract.Trial):
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "试用中的机构请先转正式"}
	case string(contract.Formal):
		// 迁移是一次性动作：只要已有覆盖今天的正式主合同（不管来源）就拒绝，
		// 之后加产品一律走「加产品」（正常付费），不存在 0 元补迁。
		return nil, &ConflictError{Sentinel: ErrPeerConflict, Message: "该机构已完成迁移，如需增加产品请使用加产品"}
	}

	expiredOn, err := parseDateOnly(legacy.ExpiredOn)
	if err != nil {
		return nil, invalidf("旧系统订阅到期日不是合法日期")
	}
	startedOn := today
	if legacy.StartedOn != "" {
		if parsed, parseErr := parseDateOnly(legacy.StartedOn); parseErr == nil {
			startedOn = parsed
		}
	}
	days := legacyRemainingDays(expiredOn, today)

	index, _, err := s.loadCatalogProducts(ctx)
	if err != nil {
		return nil, err
	}
	products, err := resolveCatalogProducts(index, req.ProductCodes)
	if err != nil {
		return nil, err
	}
	quotasByProduct := make(map[string][]quotaPair, len(products))
	for _, product := range products {
		quotas := make([]quotaPair, 0, len(product.Quotas))
		for _, quota := range product.Quotas {
			amount, err := scaleQuotaWhole(quota.Amount, days, 365)
			if err != nil {
				return nil, fmt.Errorf("legacy migration quota %s/%s: %w", product.Code, quota.Unit, err)
			}
			quotas = append(quotas, quotaPair{Unit: quota.Unit, Amount: amount})
		}
		quotasByProduct[product.Code] = quotas
	}

	operator := s.service.resolveOperator(ctx, adminID)
	reason := fmt.Sprintf("存量迁移（剩余 %d 天）", days)

	tx, err := s.store.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin legacy migration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return nil, err
	}
	// 先插流水（ON CONFLICT DO NOTHING），插入成功才加额度；
	// 否则第二次点击同一产品会重复加额度。
	for _, product := range products {
		for _, quota := range quotasByProduct[product.Code] {
			key := legacyGrantKey(tenantID, product.Code, quota.Unit)
			inserted, err := s.store.InsertGrantLedgerIdempotentTx(ctx, tx, tenantID, product.Code, quota.Unit,
				quota.Amount, LedgerSourceLegacyMigration, reason, key, operator)
			if err != nil {
				return nil, err
			}
			if !inserted {
				continue
			}
			if err := s.store.WriteEntitlementTx(ctx, tx, entitlementWriteAdd, tenantID,
				product.Code, quota.Unit, EditionStandard, QuotaTypeOfficial, quota.Amount, formatDateOnly(expiredOn)); err != nil {
				return nil, err
			}
		}
	}

	// 服务期：先把残留的 active 行（含历史回填的 legacy_subscription 行）
	// 关成 expired，再插入与旧系统起止日完全一致的 formal active 合同行。
	if err := s.store.CloseActivePeriodTx(ctx, tx, tenantID, PeriodStatusExpired); err != nil {
		return nil, err
	}
	periodID, err := s.store.InsertActivePeriodTx(ctx, tx, tenantID, startedOn, expiredOn, PeriodSourceLegacyMigration, string(contract.Formal))
	if err != nil {
		return nil, err
	}
	if err := s.store.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
		return nil, err
	}
	if err := s.ensurePlanAndFeatureTx(ctx, tx, tenantID, AccountModeFormal); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit legacy migration transaction: %w", err)
	}
	return s.GetInstitution(ctx, tenantID)
}
