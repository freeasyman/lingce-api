package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// orderColumns 是订单查询/回写的公共列。金额转 text 由 Decimal 承载，items 转 text 交给 OrderItem 解码。
const orderColumns = `id, order_no, tenant_id, order_type, COALESCE(items, '[]'::jsonb)::text,
       total_amount::text, payable_amount::text, source, salesman_id, channel_id, price_list_version,
       paid_amount::text, paid_at, confirmed_by, status, reason, approved_by,
       activated_at, activated_by, created_at, updated_at,
       list_amount::text, discount_amount::text, gift_amount::text, policy_no, policy_reason`

const insertOrderSQL = `
INSERT INTO billing_orders (order_no, tenant_id, order_type, items, total_amount, payable_amount,
       source, salesman_id, channel_id, price_list_version, status, reason, approved_by,
       list_amount, discount_amount, gift_amount, policy_no, policy_reason)
VALUES ($1, $2, $3, $4::jsonb, $5::numeric, $6::numeric, $7, $8, $9, $10, 'created', $11, $12,
        $13::numeric, $14::numeric, $15::numeric, $16, $17)
RETURNING ` + orderColumns

// InsertOrder 写入一笔 created 订单；order_no 唯一索引冲突返回 ErrOrderNoExists 由 service 换号重试。
func (s *Store) InsertOrder(ctx context.Context, input CreateOrderInput) (Order, error) {
	items := input.Items
	if items == nil {
		items = []OrderItem{}
	}
	encodedItems, err := json.Marshal(items)
	if err != nil {
		return Order{}, fmt.Errorf("encode order items: %w", err)
	}
	order, err := scanOrder(s.pool.QueryRow(ctx, insertOrderSQL,
		input.OrderNo,
		input.TenantID,
		input.OrderType,
		string(encodedItems),
		input.TotalAmount.String(),
		input.PayableAmount.String(),
		input.Source,
		input.SalesmanID,
		input.ChannelID,
		input.PriceListVersion,
		input.Reason,
		input.ApprovedBy,
		orderListAmount(input).String(),
		orderDiscountAmount(input).String(),
		orderGiftAmount(input).String(),
		input.PolicyNo,
		input.PolicyReason,
	).Scan)
	if err != nil {
		if isUniqueViolation(err) {
			return Order{}, ErrOrderNoExists
		}
		return Order{}, fmt.Errorf("insert order: %w", err)
	}
	return order, nil
}

// ListOrders 按租户/状态/类型过滤并按创建时间倒序分页，返回当页数据与总条数。
func (s *Store) ListOrders(ctx context.Context, query OrderQuery) ([]Order, int64, error) {
	query = NormalizeOrderQuery(query)

	conditions := []string{"1 = 1"}
	args := make([]any, 0, 3)
	if query.TenantID > 0 {
		args = append(args, query.TenantID)
		conditions = append(conditions, fmt.Sprintf("tenant_id = $%d", len(args)))
	}
	if query.Status != "" {
		args = append(args, query.Status)
		conditions = append(conditions, fmt.Sprintf("status = $%d", len(args)))
	}
	if query.OrderType != "" {
		args = append(args, query.OrderType)
		conditions = append(conditions, fmt.Sprintf("order_type = $%d", len(args)))
	}
	where := strings.Join(conditions, " AND ")

	var total int64
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM billing_orders WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count billing orders: %w", err)
	}

	// SQL 是 LIMIT $N OFFSET $N+1，实参必须按「先 pageSize 后 offset」的顺序给，
	// 否则第 1 页恒为 LIMIT 0、列表永远返回空（D-4）。
	pageArgs := append(append(make([]any, 0, len(args)+2), args...), int64(query.PageSize), query.Offset())
	pageSQL := fmt.Sprintf(`SELECT %s
FROM billing_orders
WHERE %s
ORDER BY created_at DESC, id DESC
LIMIT $%d OFFSET $%d`, orderColumns, where, len(args)+1, len(args)+2)

	rows, err := s.pool.Query(ctx, pageSQL, pageArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query billing orders: %w", err)
	}
	defer rows.Close()

	items := make([]Order, 0, query.PageSize)
	for rows.Next() {
		order, err := scanOrder(rows.Scan)
		if err != nil {
			return nil, 0, fmt.Errorf("scan billing order: %w", err)
		}
		items = append(items, order)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate billing orders: %w", err)
	}
	return items, total, nil
}

// orderQuerier 让订单查询同时适配连接池与事务（开通事务内读回订单）。
type orderQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// GetOrder 按 id 查询订单，不存在返回 ErrOrderNotFound。
func (s *Store) GetOrder(ctx context.Context, orderID int64) (Order, error) {
	return queryOrder(ctx, s.pool, orderID)
}

// 通知函只认「开通/续费」订单，而不是任意非赠量单。
//
// 纳入：single 订单，且 reason 为「开通」「试用转正式」或以「续期至 」开头。
// 排除：加产品（single 但 reason 是「加产品：…」）、试用开通/试用加产品/延长试用/
// 加量/存量迁移、套餐、硬件、赠量。新增订单动作时，只有明确属于开通/续费才加到这里。
const (
	formalOrderReasonActivation    = "开通"
	formalOrderReasonTrialToFormal = "试用转正式"
	formalOrderReasonRenewalPrefix = "续期至 "
)

// formalOrderReasonRule 描述一种「开通/续费」原因：exact 精确匹配，prefix 前缀匹配。
type formalOrderReasonRule struct {
	exact  string
	prefix string
}

// formalOrderReasonRules 是判定规则与 SQL 过滤条件的唯一来源，避免 Go 与 SQL 各写一套。
var formalOrderReasonRules = []formalOrderReasonRule{
	{exact: formalOrderReasonActivation},
	{exact: formalOrderReasonTrialToFormal},
	{prefix: formalOrderReasonRenewalPrefix},
}

// isActivationOrRenewalReason 判断订单原因是否属于开通/续费。
func isActivationOrRenewalReason(reason string) bool {
	reason = strings.TrimSpace(reason)
	for _, rule := range formalOrderReasonRules {
		if rule.exact != "" && reason == rule.exact {
			return true
		}
		if rule.prefix != "" && strings.HasPrefix(reason, rule.prefix) {
			return true
		}
	}
	return false
}

// IsActivationOrRenewalOrder 判断一张订单是否应作为通知函的「最近正式订单」。
// 独立成纯函数便于测试；GetLatestFormalOrder 的 SQL 过滤由同一组 rules 生成。
func IsActivationOrRenewalOrder(order Order) bool {
	return normalizeEnum(order.OrderType) == OrderTypeSingle && isActivationOrRenewalReason(order.Reason)
}

// latestFormalOrderReasonFilter 把规则生成 SQL 条件与参数，索引从 args 的当前长度 + 1 开始。
func latestFormalOrderReasonFilter(args []any) (condition string, nextArgs []any) {
	conditions := make([]string, 0, len(formalOrderReasonRules))
	nextArgs = args
	for _, rule := range formalOrderReasonRules {
		switch {
		case rule.exact != "":
			nextArgs = append(nextArgs, rule.exact)
			conditions = append(conditions, fmt.Sprintf("btrim(reason) = $%d", len(nextArgs)))
		case rule.prefix != "":
			nextArgs = append(nextArgs, rule.prefix+"%")
			conditions = append(conditions, fmt.Sprintf("btrim(reason) LIKE $%d", len(nextArgs)))
		}
	}
	return "(" + strings.Join(conditions, " OR ") + ")", nextArgs
}

// GetLatestFormalOrder 取机构最近一张「开通/续费」订单，供通知函按单取数。
//
// 订单类型必须是 single，原因必须是开通/试用转正式/续期至…；加产品、加量、硬件、
// 套餐、试用、存量迁移、赠量等都不算。状态不是已取消/已退款/已作废；按 created_at、
// id 倒序取最新。找不到时返回 ErrOrderNotFound，由调用方退回旧的全量口径。
func (s *Store) GetLatestFormalOrder(ctx context.Context, tenantID int64) (Order, error) {
	reasonFilter, args := latestFormalOrderReasonFilter([]any{tenantID, OrderTypeSingle})
	order, err := scanOrder(s.pool.QueryRow(ctx, `
SELECT `+orderColumns+`
FROM billing_orders
WHERE tenant_id = $1
  AND order_type = $2
  AND `+reasonFilter+`
  AND status NOT IN ('cancelled', 'refunded', 'void')
ORDER BY created_at DESC, id DESC
LIMIT 1`, args...).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ErrOrderNotFound
	}
	if err != nil {
		return Order{}, fmt.Errorf("query latest formal order: %w", err)
	}
	return order, nil
}

// queryOrder 是 GetOrder 与开通事务共用的读回逻辑。
func queryOrder(ctx context.Context, querier orderQuerier, orderID int64) (Order, error) {
	order, err := scanOrder(querier.QueryRow(ctx,
		`SELECT `+orderColumns+` FROM billing_orders WHERE id = $1`, orderID).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ErrOrderNotFound
	}
	if err != nil {
		return Order{}, fmt.Errorf("query order: %w", err)
	}
	return order, nil
}

const settleOrderSQL = `
UPDATE billing_orders
SET paid_amount = $2::numeric,
    paid_at = $3,
    confirmed_by = $4,
    status = 'settled',
    updated_at = NOW()
WHERE id = $1
  AND status = 'created'
RETURNING ` + orderColumns

// SettleOrder 做回款确认：只有 created 状态能被改成 settled。
// 金额是否等于应付由 service 校验；这里再以 status='created' 做并发兜底。
func (s *Store) SettleOrder(ctx context.Context, input SettleOrderInput) (Order, error) {
	order, err := scanOrder(s.pool.QueryRow(ctx, settleOrderSQL,
		input.OrderID,
		input.PaidAmount.String(),
		input.PaidAt,
		input.ConfirmedBy,
	).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, s.classifyOrderConflict(ctx, s.pool, input.OrderID)
	}
	if err != nil {
		return Order{}, fmt.Errorf("settle order: %w", err)
	}
	return order, nil
}

const claimOrderForActivationSQL = `
UPDATE billing_orders
SET activated_at = NOW(),
    activated_by = $2,
    updated_at = NOW()
WHERE id = $1
  AND activated_at IS NULL
  AND status = ANY($3::text[])
RETURNING tenant_id`

const selectServicePeriodSQL = `
SELECT to_char(s.started_on, 'YYYY-MM-DD'),
       to_char(s.expired_on, 'YYYY-MM-DD')
FROM tenant_subscriptions s
WHERE s.tenant_id = $1
ORDER BY s.created_at DESC NULLS LAST, s.id DESC
LIMIT 1`

const selectStandardPlanSQL = `
SELECT id
FROM tenant_subscription_plans
WHERE lower(COALESCE(code, '')) = 'standard'
ORDER BY id
LIMIT 1`

const insertServicePeriodSQL = `
INSERT INTO tenant_subscriptions (tenant_id, plan_id, status, started_on, expired_on)
VALUES ($1, $2, 'active', CURRENT_DATE, (CURRENT_DATE + INTERVAL '12 months' - INTERVAL '1 day')::date)
RETURNING to_char(started_on, 'YYYY-MM-DD'), to_char(expired_on, 'YYYY-MM-DD')`

const upsertGrantEntitlementSQL = `
INSERT INTO product_entitlements (tenant_id, product_code, unit, edition, quota_type, granted, balance, period_end, status, period_id, effective_from)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $6::numeric, $7::date, 'active', $8, NULL)
ON CONFLICT (tenant_id, product_code, unit, edition, quota_type)
DO UPDATE SET granted = product_entitlements.granted + EXCLUDED.granted,
              balance = product_entitlements.balance + EXCLUDED.granted,
              period_end = EXCLUDED.period_end,
              status = 'active',
              -- 只补空，不覆盖运营已手工归属的 period_id
              period_id = COALESCE(product_entitlements.period_id, EXCLUDED.period_id),
              -- 开通/赠量属于立即生效写入；清除历史行级生效日。
              effective_from = NULL,
              updated_at = NOW()`

const insertGrantLedgerSQL = `
INSERT INTO entitlement_ledger (tenant_id, product_code, unit, type, amount, source, reason, linked_order_id, operator)
VALUES ($1, $2, $3, 'grant', $4::numeric, $5, $6, $7, $8)`

// ActivateOrder 在一个 pgx.Tx 里完成开通：
//
//  1. 先抢占订单行（activated_at IS NULL 才能成功），影响 0 行直接返回冲突；
//  2. 锁租户行，建立或读回统一服务期（已有订阅不延长 expired_on）；
//  3. 在同一事务里建/复用一条 subscription_periods 合同行，拿到 periodID；
//  4. 按 items 累加 product_entitlements 并写 entitlement_ledger（grant）；
//     每条额度行都带 periodID，再把租户内历史 NULL 行 attach 到该合同行；
//  5. 读回订单，提交。
//
// 任何一步失败整体回滚，且因为第 1 步先于发额度，重复点击不会双倍发额度。
// 第 3/4 步是发布阻断缺陷修复：旧链路只写 tenant_subscriptions、不写 period_id，
// 新增额度行会成为 active + NULL period，contract.ProductActive 判「未开通」→ 门户 403。
func (s *Store) ActivateOrder(ctx context.Context, input ActivateOrderInput) (Order, ServicePeriod, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Order{}, ServicePeriod{}, fmt.Errorf("begin activate order transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var tenantID int64
	err = tx.QueryRow(ctx, claimOrderForActivationSQL,
		input.OrderID,
		input.ActorID,
		input.AllowedStatuses,
	).Scan(&tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ServicePeriod{}, s.classifyOrderConflict(ctx, tx, input.OrderID)
	}
	if err != nil {
		return Order{}, ServicePeriod{}, fmt.Errorf("claim order for activation: %w", err)
	}

	// 锁租户行，串行化同一租户的首次开通，避免两个订单并发时各插一条服务期。
	if err := lockTenantRow(ctx, tx, tenantID); err != nil {
		return Order{}, ServicePeriod{}, err
	}

	period, err := ensureServicePeriod(ctx, tx, tenantID)
	if err != nil {
		return Order{}, ServicePeriod{}, err
	}
	periodEnd := *period.ExpiredOn

	// 发额度前先拿到合同行 id：额度行与合同行必须同事务落库，
	// 否则提交后会出现 active + NULL period 的行（contract.ProductActive JOIN 不上）。
	periodSource, contractType := contractTypeForGrants(input.Grants)
	periodID, err := ensureGrantPeriodTx(ctx, tx, tenantID, period, periodSource, contractType)
	if err != nil {
		return Order{}, ServicePeriod{}, err
	}

	for _, grant := range input.Grants {
		if _, err := tx.Exec(ctx, upsertGrantEntitlementSQL,
			tenantID,
			grant.ProductCode,
			grant.Unit,
			grant.Edition,
			grant.QuotaType,
			grant.Amount.String(),
			periodEnd,
			periodID,
		); err != nil {
			return Order{}, ServicePeriod{}, fmt.Errorf("grant entitlement %s/%s: %w", grant.ProductCode, grant.Unit, err)
		}
		if _, err := tx.Exec(ctx, insertGrantLedgerSQL,
			tenantID,
			grant.ProductCode,
			grant.Unit,
			grant.Amount.String(),
			input.LedgerSource,
			input.Reason,
			input.OrderID,
			input.Operator,
		); err != nil {
			return Order{}, ServicePeriod{}, fmt.Errorf("insert grant ledger %s/%s: %w", grant.ProductCode, grant.Unit, err)
		}
	}

	// 历史遗留的 NULL 行在同一事务内补齐（只填空值，不动运营手工归属）。
	if err := s.AttachEntitlementsTx(ctx, tx, tenantID, periodID); err != nil {
		return Order{}, ServicePeriod{}, err
	}

	order, err := queryOrder(ctx, tx, input.OrderID)
	if err != nil {
		return Order{}, ServicePeriod{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Order{}, ServicePeriod{}, fmt.Errorf("commit activate order transaction: %w", err)
	}
	return order, period, nil
}

// lockTenantRow 锁住租户行：开通、续费与每日到期处理都先拿这把锁，
// 保证同一租户的服务期与额度变更串行执行（不会出现"续费的同时被到期任务清零"）。
func lockTenantRow(ctx context.Context, tx pgx.Tx, tenantID int64) error {
	var lockedTenantID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&lockedTenantID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("tenant %d not found: %w", tenantID, pgx.ErrNoRows)
		}
		return fmt.Errorf("lock tenant: %w", err)
	}
	return nil
}

// ensureServicePeriod 读回租户统一服务期；没有订阅时按"今天起 12 个月 - 1 天"新建一条。
// 已有订阅不延长 expired_on，保证同租户所有产品共用同一个到期日。
func ensureServicePeriod(ctx context.Context, tx pgx.Tx, tenantID int64) (ServicePeriod, error) {
	var period ServicePeriod
	err := tx.QueryRow(ctx, selectServicePeriodSQL, tenantID).Scan(&period.StartedOn, &period.ExpiredOn)
	if err == nil {
		if period.ExpiredOn == nil || strings.TrimSpace(*period.ExpiredOn) == "" {
			return ServicePeriod{}, fmt.Errorf("tenant %d subscription has no expired_on", tenantID)
		}
		return period, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return ServicePeriod{}, fmt.Errorf("query tenant service period: %w", err)
	}

	var planID int64
	if err := tx.QueryRow(ctx, selectStandardPlanSQL).Scan(&planID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ServicePeriod{}, ErrStandardPlanMissing
		}
		return ServicePeriod{}, fmt.Errorf("query standard subscription plan: %w", err)
	}
	if err := tx.QueryRow(ctx, insertServicePeriodSQL, tenantID, planID).Scan(&period.StartedOn, &period.ExpiredOn); err != nil {
		return ServicePeriod{}, fmt.Errorf("create tenant service period: %w", err)
	}
	if period.ExpiredOn == nil || strings.TrimSpace(*period.ExpiredOn) == "" {
		return ServicePeriod{}, fmt.Errorf("tenant %d new subscription has no expired_on", tenantID)
	}
	return period, nil
}

const refundOrderSQL = `
UPDATE billing_orders
SET status = 'refunded',
    updated_at = NOW()
WHERE id = $1
  AND status = 'settled'
  AND activated_at IS NULL
RETURNING ` + orderColumns

// RefundOrder 做开通前全额退款：只有"已回款且未开通"的订单能退。
func (s *Store) RefundOrder(ctx context.Context, input RefundOrderInput) (Order, error) {
	order, err := scanOrder(s.pool.QueryRow(ctx, refundOrderSQL, input.OrderID).Scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, s.classifyOrderConflict(ctx, s.pool, input.OrderID)
	}
	if err != nil {
		return Order{}, fmt.Errorf("refund order: %w", err)
	}
	return order, nil
}

const adminDisplayNameSQL = `
SELECT COALESCE(NULLIF(real_name, ''), username, '')
FROM operations_admins
WHERE id = $1`

// GetAdminDisplayName 取操作人展示名（姓名优先，其次账号），用于写额度流水的 operator。
func (s *Store) GetAdminDisplayName(ctx context.Context, adminID int64) (string, error) {
	var name string
	if err := s.pool.QueryRow(ctx, adminDisplayNameSQL, adminID).Scan(&name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("query admin display name: %w", err)
	}
	return name, nil
}

// classifyOrderConflict 在 UPDATE 影响 0 行后回读订单，区分"不存在 / 已开通 / 状态非法"。
func (s *Store) classifyOrderConflict(ctx context.Context, querier orderQuerier, orderID int64) error {
	var (
		status      string
		activatedAt *string
	)
	if err := querier.QueryRow(ctx,
		`SELECT status, activated_at::text FROM billing_orders WHERE id = $1`, orderID,
	).Scan(&status, &activatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrOrderNotFound
		}
		return fmt.Errorf("classify order conflict: %w", err)
	}
	if activatedAt != nil && strings.TrimSpace(*activatedAt) != "" {
		return ErrOrderAlreadyActivated
	}
	return ErrOrderStatusInvalid
}

// scanOrder 统一解析订单一行（列表、详情与事务内读回共用）。
func scanOrder(scan func(dest ...any) error) (Order, error) {
	var (
		order    Order
		items    string
		total    string
		payable  string
		paid     string
		list     string
		discount string
		gift     string
	)
	if err := scan(
		&order.ID,
		&order.OrderNo,
		&order.TenantID,
		&order.OrderType,
		&items,
		&total,
		&payable,
		&order.Source,
		&order.SalesmanID,
		&order.ChannelID,
		&order.PriceListVersion,
		&paid,
		&order.PaidAt,
		&order.ConfirmedBy,
		&order.Status,
		&order.Reason,
		&order.ApprovedBy,
		&order.ActivatedAt,
		&order.ActivatedBy,
		&order.CreatedAt,
		&order.UpdatedAt,
		&list,
		&discount,
		&gift,
		&order.PolicyNo,
		&order.PolicyReason,
	); err != nil {
		return Order{}, err
	}
	order.TotalAmount = Decimal(total)
	order.PayableAmount = Decimal(payable)
	order.PaidAmount = Decimal(paid)
	order.ListAmount = Decimal(list)
	order.DiscountAmount = Decimal(discount)
	order.GiftAmount = Decimal(gift)
	order.Items = []OrderItem{}
	if trimmed := strings.TrimSpace(items); trimmed != "" && trimmed != "[]" {
		if err := json.Unmarshal([]byte(trimmed), &order.Items); err != nil {
			return Order{}, fmt.Errorf("decode order items: %w", err)
		}
		if order.Items == nil {
			order.Items = []OrderItem{}
		}
	}
	return order, nil
}

// orderListAmount 返回门市价：手工录单没显式给 list_amount 时按 total_amount 兜底。
func orderListAmount(input CreateOrderInput) Decimal {
	if strings.TrimSpace(string(input.ListAmount)) != "" {
		return input.ListAmount
	}
	if input.OrderType == OrderTypeGift {
		return "0"
	}
	return input.TotalAmount
}

// orderDiscountAmount 返回折扣额（空值按 0）。
func orderDiscountAmount(input CreateOrderInput) Decimal {
	if strings.TrimSpace(string(input.DiscountAmount)) == "" {
		return "0"
	}
	return input.DiscountAmount
}

// orderGiftAmount 返回赠量等价金额（空值按 0）。
func orderGiftAmount(input CreateOrderInput) Decimal {
	if strings.TrimSpace(string(input.GiftAmount)) == "" {
		return "0"
	}
	return input.GiftAmount
}
