package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository 是 service 层依赖的数据访问接口。
// 用接口隔离后，service/handler 的单元测试不需要真实数据库。
type Repository interface {
	// LoadReplay 读某幂等键对应扣量的流水金额与当前余额，用于幂等命中时回放结果。
	LoadReplay(ctx context.Context, tenantID int64, productCode, idempotencyKey string, units []string) (*DeductResult, error)
	ListCatalog(ctx context.Context, filter CatalogFilter) ([]CatalogItem, error)
	// ListCatalogUnits 读取按单位的价目（product_catalog_units）；旧价目无按单位行时返回空。
	ListCatalogUnits(ctx context.Context, filter CatalogUnitFilter) ([]CatalogUnit, error)
	ListEntitlements(ctx context.Context, tenantID int64, product string, includeZero bool) ([]Entitlement, error)
	// ListProductAccess 返回每产品的 effective（ProductActive 同口径）/openedEver/余额/待生效日。
	// 门户与产品入口用同一份数据，不再由前端自行用「有没有额度行」判断开通。
	ListProductAccess(ctx context.Context, tenantID int64, product string, now time.Time) ([]ProductAccess, error)
	// ListEffectiveEntitlements 只返回「今天可用」的额度行：行级生效日已到且未过期。
	// gate / CheckQuota 用它与扣量口径保持一致；展示接口仍走 ListEntitlements（含未生效行）。
	ListEffectiveEntitlements(ctx context.Context, tenantID int64, product string) ([]Entitlement, error)
	GetServicePeriod(ctx context.Context, tenantID int64) (*ServicePeriod, error)
	ListLedger(ctx context.Context, query LedgerQuery) ([]LedgerEntry, int64, error)
	// ListLedgerForExport 按同一套过滤条件取导出用的流水（含价目表产品名），最多 limit 行。
	ListLedgerForExport(ctx context.Context, query LedgerQuery, limit int) ([]LedgerExportRow, error)

	// 阶段 C：订单录入、回款确认、开通与退款。
	InsertOrder(ctx context.Context, input CreateOrderInput) (Order, error)
	ListOrders(ctx context.Context, query OrderQuery) ([]Order, int64, error)
	GetOrder(ctx context.Context, orderID int64) (Order, error)
	SettleOrder(ctx context.Context, input SettleOrderInput) (Order, error)
	ActivateOrder(ctx context.Context, input ActivateOrderInput) (Order, ServicePeriod, error)
	RefundOrder(ctx context.Context, input RefundOrderInput) (Order, error)
	GetAdminDisplayName(ctx context.Context, adminID int64) (string, error)

	// 阶段 D：扣量。BeginDeduct 开启一个事务，后续锁行/流水/更新/读回都在同事务内完成。
	BeginDeduct(ctx context.Context) (DeductTx, error)
	// IsDeducted 只读查询某幂等键是否已经扣过（流水已落账），不开启事务、不加锁。
	// 供交付入口在预检前判断"这笔交付已经付过费"，避免余额为 0 时误拦重复触发。
	IsDeducted(ctx context.Context, tenantID int64, idempotencyKey string) (bool, error)
	// GetSubscriptionState 返回机构的服务闸门状态："" / "inactive" / "expired"。
	// 扣量与预检在进入额度计算前先过这道闸门（停用的机构一律拒绝）。
	GetSubscriptionState(ctx context.Context, tenantID int64) (string, error)
	// GetGateProductState 读产品开通状态（gate 只读，不开事务、不加锁）。
	GetGateProductState(ctx context.Context, tenantID int64, productCode string) (GateProductState, error)
	// InsertGateAudit 写 gate UNKNOWN（fail-open）的审计日志，best-effort。
	InsertGateAudit(ctx context.Context, input GateAuditInput) error

	// 阶段 E：续费结转（activate mode=renew）与每日到期处理。
	RenewOrder(ctx context.Context, input RenewOrderInput) (Order, ServicePeriod, error)
	ListExpiringTenantIDs(ctx context.Context, today string) ([]int64, error)
	ExpireTenant(ctx context.Context, tenantID int64, today string) (int, error)
}

// Store 是 Repository 的 pgx 实现：读价目表/额度/流水，写订单、服务期、额度与流水。
type Store struct {
	pool *pgxpool.Pool

	// 运营账号数据权限的进程内缓存（远程库单次往返约 70-90ms）。
	scopeMu    sync.Mutex
	scopeCache map[int64]cachedAdminScope
}

// cachedAdminScope 是 GetAdminScope 的缓存项。
type cachedAdminScope struct {
	scope   AdminScope
	expires time.Time
}

// NewStore 构造基于连接池的存储层。
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

var _ Repository = (*Store)(nil)

// catalogColumns 是价目表查询/回写的公共列，金额统一转 text 由 Decimal 承载，避免 float64 丢精度。
const catalogColumns = `product_code, product_name, edition, price_version,
       annual_price::text, COALESCE(quotas, '{}'::jsonb)::text,
       increment_price::text, COALESCE(increments, '{}'::jsonb)::text, is_active,
       COALESCE(to_char(effective_from, 'YYYY-MM-DD'), ''), approver, reason,
       gate_mode, pricing_model`

// listCatalogSQL 返回过滤后的全部版本，由 service 层按 product+edition 选最新版本。
// 这样"版本过滤"是可单测的纯逻辑，不依赖 SQL 方言。
const listCatalogSQL = `
SELECT ` + catalogColumns + `
FROM product_catalog
WHERE ($1::text = '' OR product_code = $1)
  AND ($2::text = '' OR edition = $2)
  AND ($3::text = '' OR price_version = $3)
ORDER BY product_code, edition, price_version DESC, created_at DESC, id DESC
`

// ListCatalog 按条件查询价目表（多版本按 price_version 倒序返回）。
func (s *Store) ListCatalog(ctx context.Context, filter CatalogFilter) ([]CatalogItem, error) {
	rows, err := s.pool.Query(ctx, listCatalogSQL, filter.ProductCode, filter.Edition, filter.PriceVersion)
	if err != nil {
		return nil, fmt.Errorf("query product catalog: %w", err)
	}
	defer rows.Close()

	items := make([]CatalogItem, 0, 16)
	for rows.Next() {
		item, err := scanCatalogItem(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("scan product catalog: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate product catalog: %w", err)
	}
	return items, nil
}

// insertCatalogVersionSQL 只做 INSERT：已有版本不会 UPDATE，历史价目保持可追溯。
// product_name 在 Go 侧解析（见 resolveProductName），避免同一参数在 varchar 与 text
// 两种上下文里被 PostgreSQL 推断成冲突类型（SQLSTATE 42P08）。
const insertCatalogVersionSQL = `
INSERT INTO product_catalog (product_code, product_name, edition, price_version, annual_price, quotas,
                             increment_price, increments, effective_from, approver, reason,
                             gate_mode, pricing_model)
VALUES ($1, $2, $3, $4, $5::numeric, $6::jsonb, $7::numeric, $8::jsonb, $9::date, $10, $11,
        $12, $13)
RETURNING ` + catalogColumns

// lookupProductNameSQL 取同产品任意一条非空产品名，用于新版本继承名字。
const lookupProductNameSQL = `
SELECT product_name
FROM product_catalog
WHERE product_code = $1
  AND product_name <> ''
ORDER BY price_version DESC, id DESC
LIMIT 1
`

// catalogVersionArgs 组装新增价目版本的 SQL 参数（列顺序见 insertCatalogVersionSQL）。
func catalogVersionArgs(input CatalogVersionInput, productName string) []any {
	return []any{
		input.ProductCode,
		productName,
		input.Edition,
		input.PriceVersion,
		input.AnnualPrice.String(),
		quantitiesJSON(input.Quotas),
		input.IncrementPrice.String(),
		quantitiesJSON(input.Increments),
		effectiveFromParam(input.EffectiveFrom),
		input.Approver,
		input.Reason,
		gateModeOrDefault(input.GateMode),
		pricingModelOrDefault(input.PricingModel),
	}
}

// InsertCatalogVersionWithUnits 在同一事务里写入价目版本与按单位价格。
// 唯一键冲突返回 ErrCatalogVersionExists（整个事务回滚，不会留下没有单位价格的版本）。
func (s *Store) InsertCatalogVersionWithUnits(ctx context.Context, input CatalogVersionInput, units []CatalogUnit) (CatalogItem, error) {
	productName, err := s.resolveProductName(ctx, input)
	if err != nil {
		return CatalogItem{}, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("begin catalog version transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, insertCatalogVersionSQL, catalogVersionArgs(input, productName)...)
	item, err := scanCatalogItem(row.Scan)
	if err != nil {
		if isUniqueViolation(err) {
			return CatalogItem{}, ErrCatalogVersionExists
		}
		return CatalogItem{}, fmt.Errorf("insert product catalog version: %w", err)
	}
	if err := insertCatalogUnitsTx(ctx, tx, units); err != nil {
		return CatalogItem{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CatalogItem{}, fmt.Errorf("commit catalog version transaction: %w", err)
	}
	return item, nil
}

// insertCatalogUnitsTx 在事务内批量写入按单位价格。
func insertCatalogUnitsTx(ctx context.Context, tx pgx.Tx, items []CatalogUnit) error {
	for _, item := range items {
		if _, err := tx.Exec(ctx, insertCatalogUnitSQL,
			item.ProductCode, item.Edition, item.PriceVersion, normalizeEnum(item.Unit), item.PriceModel,
			item.BaseQuota.String(), item.UnitPrice.String(),
			item.IncrementSize.String(), item.IncrementPrice.String()); err != nil {
			return fmt.Errorf("insert product catalog unit %s/%s/%s/%s: %w",
				item.ProductCode, item.Edition, item.PriceVersion, item.Unit, err)
		}
	}
	return nil
}

// resolveProductName 返回新版本应写入的产品名：请求显式给了就用请求值，
// 否则沿用同产品已有版本的名字，最后退回 product_code（保证价目表不出现空名字）。
func (s *Store) resolveProductName(ctx context.Context, input CatalogVersionInput) (string, error) {
	if name := strings.TrimSpace(input.ProductName); name != "" {
		return name, nil
	}
	var name string
	if err := s.pool.QueryRow(ctx, lookupProductNameSQL, input.ProductCode).Scan(&name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return input.ProductCode, nil
		}
		return "", fmt.Errorf("lookup product name: %w", err)
	}
	return name, nil
}

// listEntitlementsSQL 按租户查余额；product_name 从价目表任取一条非空名字（价目版本不参与额度归属）。
// include_zero 为 false 时过滤掉余额为 0 的行。
const listEntitlementsSQL = `
SELECT e.product_code,
       COALESCE(pc.product_name, ''),
       e.unit,
       e.edition,
       e.quota_type,
       e.granted::text,
       e.used::text,
       e.rollover_bal::text,
       e.balance::text,
       to_char(e.period_end, 'YYYY-MM-DD'),
       e.status,
       COALESCE(to_char(e.effective_from, 'YYYY-MM-DD'), '')
FROM product_entitlements e
LEFT JOIN LATERAL (
    SELECT c.product_name
      FROM product_catalog c
     WHERE c.product_code = e.product_code
       AND c.product_name <> ''
     ORDER BY c.price_version DESC, c.id DESC
     LIMIT 1
) pc ON TRUE
WHERE e.tenant_id = $1
  AND ($2::text = '' OR e.product_code = $2)
  AND ($3::boolean OR e.balance <> 0)
ORDER BY e.product_code, e.unit
`

// ListEntitlements 查询租户额度余额。
func (s *Store) ListEntitlements(ctx context.Context, tenantID int64, product string, includeZero bool) ([]Entitlement, error) {
	rows, err := s.pool.Query(ctx, listEntitlementsSQL, tenantID, product, includeZero)
	if err != nil {
		return nil, fmt.Errorf("query product entitlements: %w", err)
	}
	defer rows.Close()

	items := make([]Entitlement, 0, 16)
	for rows.Next() {
		var (
			item        Entitlement
			granted     string
			used        string
			rolloverBal string
			balance     string
		)
		if err := rows.Scan(
			&item.ProductCode,
			&item.ProductName,
			&item.Unit,
			&item.Edition,
			&item.QuotaType,
			&granted,
			&used,
			&rolloverBal,
			&balance,
			&item.PeriodEnd,
			&item.Status,
			&item.EffectiveFrom,
		); err != nil {
			return nil, fmt.Errorf("scan product entitlements: %w", err)
		}
		item.Granted = Decimal(granted)
		item.Used = Decimal(used)
		item.RolloverBal = Decimal(rolloverBal)
		item.Balance = Decimal(balance)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate product entitlements: %w", err)
	}
	return items, nil
}

// listEffectiveEntitlementsSQL 返回今天真正可用的额度行。
//
// 行级有效期条件与 gate / CheckQuota / 扣量选行必须完全一致：
//
//	· effective_from IS NULL 是历史行（立即生效）；非空则必须已到生效日；
//	· period_end 必须覆盖今天，续费未勾选的产品行过了原到期日就不再可用。
const listEffectiveEntitlementsSQL = `
SELECT e.product_code,
       COALESCE(pc.product_name, ''),
       e.unit,
       e.edition,
       e.quota_type,
       e.granted::text,
       e.used::text,
       e.rollover_bal::text,
       e.balance::text,
       to_char(e.period_end, 'YYYY-MM-DD'),
       e.status,
       COALESCE(to_char(e.effective_from, 'YYYY-MM-DD'), '')
FROM product_entitlements e
LEFT JOIN LATERAL (
    SELECT c.product_name
      FROM product_catalog c
     WHERE c.product_code = e.product_code
       AND c.product_name <> ''
     ORDER BY c.price_version DESC, c.id DESC
     LIMIT 1
) pc ON TRUE
WHERE e.tenant_id = $1
  AND ($2::text = '' OR e.product_code = $2)
  AND (e.effective_from IS NULL OR e.effective_from <= CURRENT_DATE)
  AND e.period_end >= CURRENT_DATE
ORDER BY e.product_code, e.unit
`

// ListEffectiveEntitlements 查询租户今天可用的额度行（尚未生效或已过期的行不返回）。
func (s *Store) ListEffectiveEntitlements(ctx context.Context, tenantID int64, product string) ([]Entitlement, error) {
	rows, err := s.pool.Query(ctx, listEffectiveEntitlementsSQL, tenantID, product)
	if err != nil {
		return nil, fmt.Errorf("query effective product entitlements: %w", err)
	}
	defer rows.Close()

	items := make([]Entitlement, 0, 16)
	for rows.Next() {
		var (
			item        Entitlement
			granted     string
			used        string
			rolloverBal string
			balance     string
		)
		if err := rows.Scan(
			&item.ProductCode,
			&item.ProductName,
			&item.Unit,
			&item.Edition,
			&item.QuotaType,
			&granted,
			&used,
			&rolloverBal,
			&balance,
			&item.PeriodEnd,
			&item.Status,
			&item.EffectiveFrom,
		); err != nil {
			return nil, fmt.Errorf("scan effective product entitlements: %w", err)
		}
		item.Granted = Decimal(granted)
		item.Used = Decimal(used)
		item.RolloverBal = Decimal(rolloverBal)
		item.Balance = Decimal(balance)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate effective product entitlements: %w", err)
	}
	return items, nil
}

// servicePeriodSQL 取租户最新一条订阅的服务期。开通时写 started_on/expired_on（见阶段 C）。
const servicePeriodSQL = `
SELECT to_char(s.started_on, 'YYYY-MM-DD'),
       to_char(s.expired_on, 'YYYY-MM-DD')
FROM tenant_subscriptions s
WHERE s.tenant_id = $1
ORDER BY s.created_at DESC NULLS LAST, s.id DESC
LIMIT 1
`

// GetServicePeriod 返回租户服务期；没有订阅时返回 (nil, nil)。
func (s *Store) GetServicePeriod(ctx context.Context, tenantID int64) (*ServicePeriod, error) {
	var period ServicePeriod
	if err := s.pool.QueryRow(ctx, servicePeriodSQL, tenantID).Scan(&period.StartedOn, &period.ExpiredOn); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("query tenant service period: %w", err)
	}
	return &period, nil
}

// ledgerColumns 是流水查询的公共列，金额转 text 保留 decimal 精度。
const ledgerColumns = `id, product_code, unit, type, amount::text, source, reason, linked_order_id, operator, created_at`

// ledgerConditions 把流水的过滤条件编译成 WHERE 子句与参数，分页查询与 CSV 导出共用同一套语义。
//
// prefix 是列前缀（导出要 JOIN 价目表取 product_name，用来消除列名歧义；分页查询传空串）。
func ledgerConditions(query LedgerQuery, prefix string) (string, []any) {
	conditions := []string{prefix + "tenant_id = $1"}
	args := []any{query.TenantID}
	if query.Product != "" {
		args = append(args, query.Product)
		conditions = append(conditions, fmt.Sprintf("%sproduct_code = $%d", prefix, len(args)))
	}
	if query.Unit != "" {
		args = append(args, query.Unit)
		conditions = append(conditions, fmt.Sprintf("%sunit = $%d", prefix, len(args)))
	}
	if query.From != nil {
		args = append(args, query.From.UTC())
		conditions = append(conditions, fmt.Sprintf("%screated_at >= $%d", prefix, len(args)))
	}
	if query.To != nil {
		args = append(args, query.To.UTC())
		conditions = append(conditions, fmt.Sprintf("%screated_at <= $%d", prefix, len(args)))
	}
	return strings.Join(conditions, " AND "), args
}

// ListLedger 分页查询额度流水，返回当页数据与总条数。
func (s *Store) ListLedger(ctx context.Context, query LedgerQuery) ([]LedgerEntry, int64, error) {
	query = NormalizeLedgerQuery(query)

	where, args := ledgerConditions(query, "")

	var total int64
	if err := s.pool.QueryRow(ctx, "SELECT COUNT(*) FROM entitlement_ledger WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count entitlement ledger: %w", err)
	}

	pageArgs := append(append(make([]any, 0, len(args)+2), args...), query.Offset(), int64(query.PageSize))
	pageSQL := fmt.Sprintf(`SELECT %s
FROM entitlement_ledger
WHERE %s
ORDER BY created_at DESC, id DESC
LIMIT $%d OFFSET $%d`, ledgerColumns, where, len(args)+1, len(args)+2)

	rows, err := s.pool.Query(ctx, pageSQL, pageArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query entitlement ledger: %w", err)
	}
	defer rows.Close()

	items := make([]LedgerEntry, 0, query.PageSize)
	for rows.Next() {
		var (
			item   LedgerEntry
			amount string
		)
		if err := rows.Scan(
			&item.ID,
			&item.ProductCode,
			&item.Unit,
			&item.Type,
			&amount,
			&item.Source,
			&item.Reason,
			&item.LinkedOrderID,
			&item.Operator,
			&item.CreatedAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan entitlement ledger: %w", err)
		}
		item.Amount = Decimal(amount)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate entitlement ledger: %w", err)
	}
	return items, total, nil
}

// listLedgerForExportSQL 取导出用的流水，并补上价目表里的产品名。
// 产品名口径与额度查询一致：同产品任意一条非空名字，按 price_version 倒序取最新。
const listLedgerForExportSQL = `
SELECT l.tenant_id,
       l.product_code,
       COALESCE(pc.product_name, ''),
       l.unit,
       l.type,
       l.amount::text,
       l.source,
       l.reason,
       l.linked_order_id,
       l.operator,
       l.created_at
FROM entitlement_ledger l
LEFT JOIN LATERAL (
    SELECT c.product_name
      FROM product_catalog c
     WHERE c.product_code = l.product_code
       AND c.product_name <> ''
     ORDER BY c.price_version DESC, c.id DESC
     LIMIT 1
) pc ON TRUE
WHERE %s
ORDER BY l.created_at DESC, l.id DESC
LIMIT $%d`

// ListLedgerForExport 按与分页查询相同的过滤条件取导出流水，最多 limit 行。
//
// limit 由 service 传 MaxLedgerExportRows+1：多取一行用来判断"是否超限"，
// 避免为了报错再跑一次 COUNT(*)。
func (s *Store) ListLedgerForExport(ctx context.Context, query LedgerQuery, limit int) ([]LedgerExportRow, error) {
	if limit <= 0 {
		limit = MaxLedgerExportRows + 1
	}
	where, args := ledgerConditions(query, "l.")
	args = append(args, int64(limit))

	rows, err := s.pool.Query(ctx, fmt.Sprintf(listLedgerForExportSQL, where, len(args)), args...)
	if err != nil {
		return nil, fmt.Errorf("query entitlement ledger for export: %w", err)
	}
	defer rows.Close()

	items := make([]LedgerExportRow, 0, min(limit, 1024))
	for rows.Next() {
		var (
			item   LedgerExportRow
			amount string
		)
		if err := rows.Scan(
			&item.TenantID,
			&item.ProductCode,
			&item.ProductName,
			&item.Unit,
			&item.Type,
			&amount,
			&item.Source,
			&item.Reason,
			&item.LinkedOrderID,
			&item.Operator,
			&item.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan entitlement ledger for export: %w", err)
		}
		item.Amount = Decimal(amount)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate entitlement ledger for export: %w", err)
	}
	return items, nil
}

// scanCatalogItem 统一解析价目表一行（Query 与 QueryRow 共用）。
func scanCatalogItem(scan func(dest ...any) error) (CatalogItem, error) {
	var (
		item           CatalogItem
		annualPrice    string
		quotas         string
		incrementPrice string
		increments     string
	)
	if err := scan(
		&item.ProductCode,
		&item.ProductName,
		&item.Edition,
		&item.PriceVersion,
		&annualPrice,
		&quotas,
		&incrementPrice,
		&increments,
		&item.IsActive,
		&item.EffectiveFrom,
		&item.Approver,
		&item.Reason,
		&item.GateMode,
		&item.PricingModel,
	); err != nil {
		return CatalogItem{}, err
	}
	item.AnnualPrice = Decimal(annualPrice)
	item.Quotas = Quantities(quotas)
	item.IncrementPrice = Decimal(incrementPrice)
	item.Increments = Quantities(increments)
	return item, nil
}

// effectiveFromParam 把生效日转成 SQL 参数：空指针落 NULL（历史版本立即生效）。
func effectiveFromParam(effectiveFrom *time.Time) any {
	if effectiveFrom == nil {
		return nil
	}
	return effectiveFrom.Format("2006-01-02")
}

// quantitiesJSON 把 Quantities 转成 JSONB 参数文本，空值落库为 {}。
func quantitiesJSON(quantities Quantities) string {
	if len(quantities) == 0 {
		return "{}"
	}
	return string(quantities)
}

// isUniqueViolation 识别 PostgreSQL 唯一键冲突（product_catalog_identity_uq）。
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
