package billing

// 机构动作（开通/加量/赠送/续期/加产品/延长试用）的事务型写入。
//
// 动作统一在一个 pgx.Tx 里完成「锁租户 → 建订单 → 发额度/写流水 → 写服务期 →（可选）收款核销」，
// 任何一步失败整体回滚；同一租户的并发动作由 tenants 行锁串行化。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// institutionOrderInput 是机构动作生成订单的落库入参。
// 金额由 service 算好（套餐价 / 按天折算），items 的价格已按总额分摊。
type institutionOrderInput struct {
	OrderNo          string
	TenantID         int64
	OrderType        string
	Items            []OrderItem
	TotalAmount      Decimal
	PayableAmount    Decimal
	ListAmount       Decimal
	DiscountAmount   Decimal
	GiftAmount       Decimal
	PolicyNo         string
	PolicyReason     string
	Source           string
	SalesmanID       *int64
	ChannelID        *int64
	PriceListVersion string
	Status           string
	Reason           string
	ApprovedBy       *int64
	PaidAmount       Decimal
	PaidAt           *time.Time
	ConfirmedBy      *int64
	ActivatedBy      *int64
}

// insertInstitutionOrderSQL 写入一笔订单；ActivatedBy 非空时同时标记 activated_at。
const insertInstitutionOrderSQL = `
INSERT INTO billing_orders (order_no, tenant_id, order_type, items, total_amount, payable_amount,
       source, salesman_id, channel_id, price_list_version, status, reason, approved_by,
       paid_amount, paid_at, confirmed_by, activated_at, activated_by,
       list_amount, discount_amount, gift_amount, policy_no, policy_reason)
VALUES ($1, $2, $3, $4::jsonb, $5::numeric, $6::numeric,
        $7, $8, $9, $10, $11, $12, $13,
        $14::numeric, $15, $16, CASE WHEN $17::bigint IS NULL THEN NULL ELSE NOW() END, $17,
        $18::numeric, $19::numeric, $20::numeric, $21, $22)
RETURNING ` + orderColumns

// InsertInstitutionOrderTx 写订单；order_no 撞号返回 ErrOrderNoExists 由 service 换号重试。
func (s *Store) InsertInstitutionOrderTx(ctx context.Context, tx pgx.Tx, input institutionOrderInput) (Order, error) {
	items := input.Items
	if items == nil {
		items = []OrderItem{}
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return Order{}, fmt.Errorf("encode order items: %w", err)
	}
	order, err := scanOrder(tx.QueryRow(ctx, insertInstitutionOrderSQL,
		input.OrderNo,
		input.TenantID,
		input.OrderType,
		string(encoded),
		input.TotalAmount.String(),
		input.PayableAmount.String(),
		input.Source,
		input.SalesmanID,
		input.ChannelID,
		input.PriceListVersion,
		input.Status,
		input.Reason,
		input.ApprovedBy,
		input.PaidAmount.String(),
		input.PaidAt,
		input.ConfirmedBy,
		input.ActivatedBy,
		orderListAmount(CreateOrderInput{
			OrderType:   input.OrderType,
			TotalAmount: input.TotalAmount,
			ListAmount:  input.ListAmount,
		}).String(),
		orderDiscountAmount(CreateOrderInput{DiscountAmount: input.DiscountAmount}).String(),
		orderGiftAmount(CreateOrderInput{GiftAmount: input.GiftAmount}).String(),
		input.PolicyNo,
		input.PolicyReason,
	).Scan)
	if err != nil {
		if isUniqueViolation(err) {
			return Order{}, ErrOrderNoExists
		}
		return Order{}, fmt.Errorf("insert institution order: %w", err)
	}
	return order, nil
}

// entitlementWriteMode 决定额度写入语义：
//   - set：开通时覆盖（重开/试用转正式按新标准档重置，避免重复发放叠加）；
//   - add：加量/赠送/延长试用时累加。
type entitlementWriteMode int

const (
	entitlementWriteSet entitlementWriteMode = iota
	entitlementWriteAdd
)

// WriteEntitlementTx 写一行额度。
//
// 注意：本函数不写 period_id（period 行可能在它之后才插入）。调用方必须在**同一事务内**
// 要么随后调用 AttachEntitlementsTx(periodID)（新建合同行的流程），要么保证会命中
// ON CONFLICT 的已有行、period_id 保持不变（加量/赠送走 attachTenantEntitlementsToActivePeriodTx 兜底）。
// 提交时留下 active + period_id IS NULL 的行，会让 contract.ProductActive JOIN 不上，
// 产品被判「未开通」→ 门户 403（见 entitlement_period_store.go 的说明）。
func (s *Store) WriteEntitlementTx(ctx context.Context, tx pgx.Tx, mode entitlementWriteMode,
	tenantID int64, productCode, unit, edition, quotaType string, amount Decimal, periodEnd string) error {
	var sql string
	if mode == entitlementWriteSet {
		sql = `
INSERT INTO product_entitlements (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status, effective_from)
VALUES ($1, $2, $3, $4, $5, $6::numeric, 0, 0, $6::numeric, $7::date, 'active', NULL)
ON CONFLICT (tenant_id, product_code, unit, edition, quota_type)
DO UPDATE SET granted = EXCLUDED.granted,
              used = 0,
              rollover_bal = 0,
              balance = EXCLUDED.granted,
              period_end = EXCLUDED.period_end,
              status = 'active',
              -- 开通/加产品/赠量/折算属于「立即生效」写入，覆盖时清掉历史行级生效日。
              effective_from = NULL,
              updated_at = NOW()`
	} else {
		sql = `
INSERT INTO product_entitlements (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status, effective_from)
VALUES ($1, $2, $3, $4, $5, $6::numeric, 0, 0, $6::numeric, $7::date, 'active', NULL)
ON CONFLICT (tenant_id, product_code, unit, edition, quota_type)
DO UPDATE SET granted = product_entitlements.granted + EXCLUDED.granted,
              balance = product_entitlements.balance + EXCLUDED.balance,
              period_end = EXCLUDED.period_end,
              status = 'active',
              -- 赠量/加产品/折算属于「立即生效」写入，覆盖时清掉历史行级生效日。
              effective_from = NULL,
              updated_at = NOW()`
	}
	if _, err := tx.Exec(ctx, sql, tenantID, productCode, unit, edition, quotaType, amount.String(), periodEnd); err != nil {
		return fmt.Errorf("write entitlement %s/%s: %w", productCode, unit, err)
	}
	return nil
}

// InsertRenewalOfficialEntitlementTx 在续费事务内为新勾选的正式产品写入下期 official 额度行：
// 发放标准量 × 系数、结转 0、period_id = 续费后的合同行、period_end = 新到期日、status = active。
//
// 同一唯一键若有历史 cleared/expired 行（如本期已到期清零），整行重置为下期正式额度，
// 不做额度累加，也不会残留旧 leftover。
func (s *Store) InsertRenewalOfficialEntitlementTx(ctx context.Context, tx pgx.Tx, tenantID int64,
	productCode, unit string, amount Decimal, periodEnd string, periodID int64, effectiveFrom string) error {
	if _, err := tx.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status, period_id, effective_from)
VALUES ($1, $2, $3, 'standard', 'official', $4::numeric, 0, 0, $4::numeric, $5::date, 'active', $6, $7::date)
ON CONFLICT (tenant_id, product_code, unit, edition, quota_type)
DO UPDATE SET granted = EXCLUDED.granted,
              used = 0,
              rollover_bal = 0,
              balance = EXCLUDED.balance,
              period_end = EXCLUDED.period_end,
              status = 'active',
              period_id = EXCLUDED.period_id,
              effective_from = EXCLUDED.effective_from,
              updated_at = NOW()`,
		tenantID, productCode, unit, amount.String(), periodEnd, periodID, effectiveFrom); err != nil {
		return fmt.Errorf("insert renewal entitlement %s/%s: %w", productCode, unit, err)
	}
	return nil
}

// ActivePeriodIDForUpdateTx 返回当前 active 的正式/试用合同行 id。
// 续期顺延 active 合同行后，新勾选产品要挂到这一期（period_id）。
func (s *Store) ActivePeriodIDForUpdateTx(ctx context.Context, tx pgx.Tx, tenantID int64) (int64, bool, error) {
	var id int64
	err := tx.QueryRow(ctx, `
SELECT id
FROM subscription_periods
WHERE tenant_id = $1
  AND status = 'active'
  AND contract_type IN ('formal', 'trial')
ORDER BY id DESC
LIMIT 1
FOR UPDATE`, tenantID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lock active subscription period: %w", err)
	}
	return id, true, nil
}

// InsertGrantLedgerTx 写一条发放流水（grant）。
func (s *Store) InsertGrantLedgerTx(ctx context.Context, tx pgx.Tx, tenantID int64, productCode, unit string,
	amount Decimal, source, reason string, orderID *int64, operator string) error {
	if _, err := tx.Exec(ctx, insertGrantLedgerSQL,
		tenantID, productCode, unit, amount.String(), source, reason, orderID, operator); err != nil {
		return fmt.Errorf("insert grant ledger %s/%s: %w", productCode, unit, err)
	}
	return nil
}

// insertGrantLedgerIdempotentSQL 写带幂等键的发放流水：键已存在时什么都不写，
// 由 RowsAffected 判断本次是否真正插入（插入成功才允许加额度）。
const insertGrantLedgerIdempotentSQL = `
INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
VALUES ($1, $2, $3, 'grant', $4::numeric, $5, $6, $7, $8)
ON CONFLICT DO NOTHING`

// InsertGrantLedgerIdempotentTx 写一条带幂等键的发放流水（grant）。
// 幂等键已存在时不写并返回 false，调用方据此跳过额度写入，避免重复发放。
func (s *Store) InsertGrantLedgerIdempotentTx(ctx context.Context, tx pgx.Tx, tenantID int64, productCode, unit string,
	amount Decimal, source, reason, key, operator string) (bool, error) {
	tag, err := tx.Exec(ctx, insertGrantLedgerIdempotentSQL,
		tenantID, productCode, unit, amount.String(), source, reason, key, operator)
	if err != nil {
		return false, fmt.Errorf("insert idempotent grant ledger %s/%s: %w", productCode, unit, err)
	}
	return tag.RowsAffected() > 0, nil
}

// InsertUsageLedgerTx 写一条扣减流水（usage，amount 为负数；续期清理试用额度用）。
func (s *Store) InsertUsageLedgerTx(ctx context.Context, tx pgx.Tx, tenantID int64, productCode, unit string,
	amount Decimal, source, reason string, operator string) error {
	if _, err := tx.Exec(ctx, `
INSERT INTO entitlement_ledger (tenant_id, product_code, unit, type, amount, source, reason, operator)
VALUES ($1, $2, $3, 'usage', $4::numeric, $5, $6, $7)`,
		tenantID, productCode, unit, amount.String(), source, reason, operator); err != nil {
		return fmt.Errorf("insert usage ledger %s/%s: %w", productCode, unit, err)
	}
	return nil
}

// LoadEntitlementRowsForUpdateTx 锁住并读出机构全部额度行（续期结转用）。
func (s *Store) LoadEntitlementRowsForUpdateTx(ctx context.Context, tx pgx.Tx, tenantID int64) ([]Entitlement, error) {
	rows, err := tx.Query(ctx, `
SELECT product_code, unit, edition, quota_type,
       granted::text, used::text, rollover_bal::text, balance::text,
       to_char(period_end, 'YYYY-MM-DD'), status
FROM product_entitlements
WHERE tenant_id = $1
ORDER BY product_code, unit, edition, quota_type
FOR UPDATE`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("lock entitlements: %w", err)
	}
	defer rows.Close()

	items := make([]Entitlement, 0, 16)
	for rows.Next() {
		var (
			item                         Entitlement
			granted, used, rollover, bal string
		)
		if err := rows.Scan(&item.ProductCode, &item.Unit, &item.Edition, &item.QuotaType,
			&granted, &used, &rollover, &bal, &item.PeriodEnd, &item.Status); err != nil {
			return nil, fmt.Errorf("scan locked entitlement: %w", err)
		}
		item.Granted = Decimal(granted)
		item.Used = Decimal(used)
		item.RolloverBal = Decimal(rollover)
		item.Balance = Decimal(bal)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked entitlements: %w", err)
	}
	return items, nil
}

// UpdateEntitlementRowTx 覆盖一行额度的全部字段（续期结转 / 试用清零）。
func (s *Store) UpdateEntitlementRowTx(ctx context.Context, tx pgx.Tx, tenantID int64, row Entitlement,
	granted, used, rollover, balance Decimal, periodEnd, status string) error {
	tag, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET granted = $6::numeric,
    used = $7::numeric,
    rollover_bal = $8::numeric,
    balance = $9::numeric,
    period_end = $10::date,
    status = $11,
    -- 续费已有行/试用清零属于立即生效写入；下期新勾选产品不走这里。
    effective_from = NULL,
    updated_at = NOW()
WHERE tenant_id = $1
  AND product_code = $2
  AND unit = $3
  AND edition = $4
  AND quota_type = $5`,
		tenantID, row.ProductCode, row.Unit, row.Edition, row.QuotaType,
		granted.String(), used.String(), rollover.String(), balance.String(), periodEnd, status)
	if err != nil {
		return fmt.Errorf("update entitlement %s/%s: %w", row.ProductCode, row.Unit, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("update entitlement %s/%s: row disappeared", row.ProductCode, row.Unit)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 服务期写入
// ---------------------------------------------------------------------------

// lockActivePeriodTx 锁住当前 active 服务期；没有返回 (nil, nil)。
// clearTrialEntitlementsTx 把指定产品的试用额度作废（granted/used/rollover/balance 归零，
// 状态 cleared），并写一条 usage/trial_cleared 流水记录作废前的余额。
//
// 用于「试用转正式」：界面与通知函都承诺「试用额度作废、发放全新一年正式额度」，
// 但如果只发正式额度、不关试用额度行，扣量会先吃试用（结转→试用→正式），
// 客户实际拿到的额度多于承诺，且通知函上的数字对不上。
func (s *Store) clearTrialEntitlementsTx(ctx context.Context, tx pgx.Tx, tenantID int64,
	productCodes []string, operator string) error {
	if len(productCodes) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
SELECT product_code, unit, balance
FROM product_entitlements
WHERE tenant_id = $1
  AND quota_type = 'trial'
  AND status = 'active'
  AND product_code = ANY($2)
FOR UPDATE`, tenantID, productCodes)
	if err != nil {
		return err
	}
	type trialRow struct {
		productCode string
		unit        string
		balance     string
	}
	var cleared []trialRow
	for rows.Next() {
		var r trialRow
		if err := rows.Scan(&r.productCode, &r.unit, &r.balance); err != nil {
			rows.Close()
			return err
		}
		cleared = append(cleared, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(cleared) == 0 {
		return nil
	}

	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET granted = 0,
    used = 0,
    rollover_bal = 0,
    balance = 0,
    status = 'cleared',
    updated_at = NOW()
WHERE tenant_id = $1
  AND quota_type = 'trial'
  AND status = 'active'
  AND product_code = ANY($2)`, tenantID, productCodes); err != nil {
		return err
	}

	for _, r := range cleared {
		if _, err := tx.Exec(ctx, `
INSERT INTO entitlement_ledger (tenant_id, product_code, unit, type, amount, source, reason, operator)
VALUES ($1, $2, $3, 'usage', $4::numeric * -1, 'expired', '试用转正式：试用额度作废', $5)`,
			tenantID, r.productCode, r.unit, r.balance, operator); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) LockActivePeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64) (*periodRow, error) {
	item, err := scanPeriod(tx.QueryRow(ctx, periodSelect+`
WHERE tenant_id = $1 AND status = 'active'
ORDER BY started_on DESC, id DESC
LIMIT 1
FOR UPDATE`, tenantID).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock active subscription period: %w", err)
	}
	return &item, nil
}

// CloseActivePeriodTx 把当前 active 服务期关成 expired/terminated。
func (s *Store) CloseActivePeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, status string) error {
	if _, err := tx.Exec(ctx, `
UPDATE subscription_periods
SET status = $2, updated_at = NOW()
WHERE tenant_id = $1 AND status = 'active'`, tenantID, status); err != nil {
		return fmt.Errorf("close active subscription period: %w", err)
	}
	return nil
}

// DeactivateTrialProductsTx 让未选中的试用产品不再有效：试用行清零并置 cleared，
// 保留行与 grant 流水作为审计与重新加回的载体（不删除历史）。
//
// 与「试用转正式」的试用额度作废同口径：先锁行、写 usage/expired 流水记录作废前余额，
// 再清零额度。cleared 的试用行不参与 ProductActive；门户 openedEver 只认 official 行/
// 正式发放，所以移除试用产品后该产品显示「未开通」，重新加回时由 WriteEntitlementTx
// 把同一行重新置为 active（不新增重复行）。
func (s *Store) DeactivateTrialProductsTx(ctx context.Context, tx pgx.Tx, tenantID int64, keepCodes []string, operator string) error {
	if len(keepCodes) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
SELECT product_code, unit, balance::text
FROM product_entitlements
WHERE tenant_id = $1
  AND quota_type = 'trial'
  AND NOT (product_code = ANY($2))
  AND status IN ('active', 'paused')
FOR UPDATE`, tenantID, keepCodes)
	if err != nil {
		return fmt.Errorf("lock unselected trial products: %w", err)
	}
	type trialRow struct {
		productCode string
		unit        string
		balance     string
	}
	var cleared []trialRow
	for rows.Next() {
		var r trialRow
		if err := rows.Scan(&r.productCode, &r.unit, &r.balance); err != nil {
			rows.Close()
			return fmt.Errorf("scan unselected trial product: %w", err)
		}
		cleared = append(cleared, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate unselected trial products: %w", err)
	}
	if len(cleared) == 0 {
		return nil
	}

	for _, r := range cleared {
		cents, err := parseEntitlementCents("balance", Decimal(r.balance))
		if err != nil {
			return fmt.Errorf("parse trial balance %s/%s: %w", r.productCode, r.unit, err)
		}
		if cents <= 0 {
			continue
		}
		if err := s.InsertUsageLedgerTx(ctx, tx, tenantID, r.productCode, r.unit,
			Decimal(centsToDecimal(-cents)), ledgerSourceExpired, "移除试用产品：试用额度作废", operator); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET granted = 0,
    used = 0,
    rollover_bal = 0,
    balance = 0,
    status = 'cleared',
    updated_at = NOW()
WHERE tenant_id = $1
  AND quota_type = 'trial'
  AND NOT (product_code = ANY($2))
  AND status IN ('active', 'paused')
`, tenantID, keepCodes); err != nil {
		return fmt.Errorf("deactivate unselected trial products: %w", err)
	}
	return nil
}

// InsertActivePeriodTx 插入一条 active 服务期。
func (s *Store) InsertActivePeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, startedOn, expiredOn time.Time, source, contractType string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, source, contract_type)
VALUES ($1, $2::date, $3::date, 'active', $4, $5)
RETURNING id`, tenantID, formatDateOnly(startedOn), formatDateOnly(expiredOn), source, contractType).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrPeerConflict
		}
		return 0, fmt.Errorf("insert subscription period: %w", err)
	}
	return id, nil
}

// ExtendActivePeriodTx 顺延当前 active 服务期的到期日；没有 active 时返回 false。
func (s *Store) ExtendActivePeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, expiredOn time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, `
UPDATE subscription_periods
SET expired_on = $2::date, updated_at = NOW()
WHERE tenant_id = $1 AND status = 'active'
  AND contract_type IN ('formal', 'trial')`, tenantID, formatDateOnly(expiredOn))
	if err != nil {
		return false, fmt.Errorf("extend active subscription period: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// UpdatePeriodRowTx 覆盖一条服务期（手工调整状态/日期）。
func (s *Store) UpdatePeriodRowTx(ctx context.Context, tx pgx.Tx, tenantID, periodID int64, startedOn, expiredOn time.Time, status, source string) error {
	tag, err := tx.Exec(ctx, `
UPDATE subscription_periods
SET started_on = $3::date,
    expired_on = $4::date,
    status = $5,
    source = $6,
    updated_at = NOW()
WHERE tenant_id = $1 AND id = $2`, tenantID, periodID, formatDateOnly(startedOn), formatDateOnly(expiredOn), status, source)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrPeerConflict
		}
		return fmt.Errorf("update subscription period: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrPeerNotFound
	}
	return nil
}

// InsertManualPeriodTx 手工插入一条服务期（状态可为 active/pending/expired/terminated）。
func (s *Store) InsertManualPeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, startedOn, expiredOn time.Time, status, source string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, source)
VALUES ($1, $2::date, $3::date, $4, $5)
RETURNING id`, tenantID, formatDateOnly(startedOn), formatDateOnly(expiredOn), status, source).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, ErrPeerConflict
		}
		return 0, fmt.Errorf("insert subscription period: %w", err)
	}
	return id, nil
}

// EnsureSubscriptionPlanTx 取套餐 id；不存在时补一条最小套餐行（标准版/试用版）。
func (s *Store) EnsureSubscriptionPlanTx(ctx context.Context, tx pgx.Tx, code, name string, durationDays int) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `
SELECT id FROM tenant_subscription_plans WHERE lower(COALESCE(code, '')) = lower($1) ORDER BY id LIMIT 1`, code).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("query subscription plan: %w", err)
	}
	if durationDays <= 0 {
		durationDays = 365
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO tenant_subscription_plans (code, name, duration_days)
VALUES ($1, $2, $3)
ON CONFLICT (code) DO NOTHING`, code, name, durationDays); err != nil {
		return 0, fmt.Errorf("insert subscription plan: %w", err)
	}
	if err := tx.QueryRow(ctx, `
SELECT id FROM tenant_subscription_plans WHERE lower(COALESCE(code, '')) = lower($1) ORDER BY id LIMIT 1`, code).Scan(&id); err != nil {
		return 0, fmt.Errorf("query subscription plan after insert: %w", err)
	}
	return id, nil
}

// AttachEntitlementsTx 把尚未归属合同的额度行挂到指定合同行（新产品额度归属）。
func (s *Store) AttachEntitlementsTx(ctx context.Context, tx pgx.Tx, tenantID, periodID int64) error {
	if periodID <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET period_id = $2, updated_at = NOW()
WHERE tenant_id = $1 AND period_id IS NULL`, tenantID, periodID); err != nil {
		return fmt.Errorf("attach entitlements to period: %w", err)
	}
	return nil
}

// EnsureTenantFeatureAssignmentTx 同步套餐功能组到 tenant_feature_assignments（新产品菜单鉴权用）。
// 两套分开后，新产品动作不再写 tenant_subscriptions 与 tenants（老产品数据）。
func (s *Store) EnsureTenantFeatureAssignmentTx(ctx context.Context, tx pgx.Tx, tenantID, planID int64) error {
	if _, err := tx.Exec(ctx, `
INSERT INTO tenant_feature_assignments (tenant_id, group_id, created_at, updated_at)
SELECT $1, p.feature_group_id, NOW(), NOW()
FROM tenant_subscription_plans p
WHERE p.id = $2 AND p.feature_group_id IS NOT NULL
ON CONFLICT (tenant_id) DO UPDATE SET group_id = EXCLUDED.group_id, updated_at = NOW()`, tenantID, planID); err != nil {
		return fmt.Errorf("sync tenant feature assignment from plan: %w", err)
	}
	return nil
}

// TenantHasRole 判断机构是否有某个岗位（role_code）的在职员工。
//
// 同时兼容两代数据：institution_employee_roles（新权限体系）与 employees.role（历史列）。
// 用于 P12「赢客只服务咨询师」的开通校验。
func (s *Store) TenantHasRole(ctx context.Context, tenantID int64, roleCode string) (bool, error) {
	roleCode = strings.ToLower(strings.TrimSpace(roleCode))
	if tenantID <= 0 || roleCode == "" {
		return false, nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1
    FROM institution_employee_roles ier
    JOIN employees e ON e.id = ier.employee_id
    WHERE ier.tenant_id = $1
      AND e.deleted_at IS NULL
      AND lower(trim(COALESCE(ier.role_code, ''))) = $2
) OR EXISTS (
    SELECT 1
    FROM employees e
    WHERE e.tenant_id = $1
      AND e.deleted_at IS NULL
      AND lower(trim(COALESCE(e.role, ''))) = $2
)`, tenantID, roleCode).Scan(&exists); err != nil {
		return false, fmt.Errorf("check tenant role %s: %w", roleCode, err)
	}
	return exists, nil
}
