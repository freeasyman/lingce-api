package unitswitch

// 折算的数据库执行层：盘点（只读）、apply（事务 + 幂等）、rollback（反向冲销）、verify（对照）。
//
// 幂等：每条源行折算先写一条 usage 流水（幂等键含批次与源单位），插入成功才继续；
// 重复执行同一批次不会重复折算。回滚按批次反向冲销（switchr: 前缀），可重复执行。
// 批次号需要显式传入（-batch），apply → rollback → apply 时换一个批次号即可。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNothingToDo 表示没有匹配的源额度行（已经折算过，或本来就没有 hour 行）。
var ErrNothingToDo = errors.New("unitswitch: no source entitlement rows to convert")

// ErrRollbackBlocked 表示目标额度已被消耗，原样回滚会凭空多出额度。
var ErrRollbackBlocked = errors.New("unitswitch: target balance has been consumed, rollback is not safe")

// ErrUnpricedTarget 表示折算的目标单位不在该产品的按单位价目里——
// 折算会生成一条「没有任何产品入口能消费」的死额度（客户付过钱却用不掉），
// 必须先在价目表里给该产品补上这个单位，或调整折算规则。
var ErrUnpricedTarget = errors.New("unitswitch: target unit is absent from the product per-unit price list")

// ErrRollbackDrifted 表示折算后目标额度行又被别的业务（加量/赠送/续费/扣量）改过，
// 此时按存档整行删除或按旧值回减都会抹掉后续业务，必须人工处理。
var ErrRollbackDrifted = errors.New("unitswitch: target entitlement changed after the switch, rollback is not safe")

// Runner 是折算执行器。
type Runner struct {
	pool     *pgxpool.Pool
	batch    string
	operator string
	// tenants 非空时只折算这些租户（灰度/演练用；空 = 全库）。
	tenants []int64
}

// ForTenants 限制本次折算的租户范围（灰度或测试隔离用）。
func (r *Runner) ForTenants(tenantIDs ...int64) *Runner {
	r.tenants = append([]int64(nil), tenantIDs...)
	return r
}

// NewRunner 构造执行器；batch 是幂等批次号（建议用发布日期，如 2027q1）。
func NewRunner(pool *pgxpool.Pool, batch, operator string) (*Runner, error) {
	batch = strings.TrimSpace(batch)
	if batch == "" {
		return nil, errors.New("unitswitch: batch is required")
	}
	if len(batch) > 32 {
		return nil, errors.New("unitswitch: batch must be at most 32 characters")
	}
	operator = strings.TrimSpace(operator)
	if operator == "" {
		operator = "system:billing-unit-switch"
	}
	if len([]rune(operator)) > 64 {
		return nil, errors.New("unitswitch: operator must be at most 64 characters")
	}
	return &Runner{pool: pool, batch: batch, operator: operator}, nil
}

// InventoryRow 是盘点结果的一行：产品 × 单位 × 额度类型 × 状态。
type InventoryRow struct {
	ProductCode string `json:"product_code"`
	Unit        string `json:"unit"`
	QuotaType   string `json:"quota_type"`
	Status      string `json:"status"`
	Rows        int64  `json:"rows"`
	Granted     string `json:"granted"`
	Used        string `json:"used"`
	Rollover    string `json:"rollover"`
	Balance     string `json:"balance"`
}

// InventoryReport 是「迁移前」的只读盘点（可在生产直接跑）。
type InventoryReport struct {
	Rows        []InventoryRow `json:"rows"`
	TotalRows   int64          `json:"total_rows"`
	TotalUnits  int64          `json:"total_units"`
	GeneratedAt string         `json:"generated_at"`
}

// Inventory 只读盘点 product_entitlements 的单位分布与金额（生产可跑）。
func (r *Runner) Inventory(ctx context.Context) (*InventoryReport, error) {
	rows, err := r.pool.Query(ctx, `
SELECT product_code, unit, quota_type, status, count(*),
       COALESCE(SUM(granted), 0)::text,
       COALESCE(SUM(used), 0)::text,
       COALESCE(SUM(rollover_bal), 0)::text,
       COALESCE(SUM(balance), 0)::text
FROM product_entitlements
GROUP BY 1, 2, 3, 4
ORDER BY 1, 2, 3, 4`)
	if err != nil {
		return nil, fmt.Errorf("inventory product entitlements: %w", err)
	}
	defer rows.Close()

	report := &InventoryReport{Rows: make([]InventoryRow, 0, 24), GeneratedAt: time.Now().Format(time.RFC3339)}
	for rows.Next() {
		var item InventoryRow
		if err := rows.Scan(&item.ProductCode, &item.Unit, &item.QuotaType, &item.Status, &item.Rows,
			&item.Granted, &item.Used, &item.Rollover, &item.Balance); err != nil {
			return nil, fmt.Errorf("scan inventory row: %w", err)
		}
		report.TotalRows += item.Rows
		if cents, err := billing.ParseQuotaCents("balance", billing.Decimal(item.Balance)); err == nil {
			report.TotalUnits += cents
		}
		report.Rows = append(report.Rows, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate inventory rows: %w", err)
	}
	return report, nil
}

// PlanReport 是折算预演：不写库，只给出目标组与跳过清单。
type PlanReport struct {
	Batch         string        `json:"batch"`
	Groups        []TargetGroup `json:"groups"`
	Skipped       []Skipped     `json:"skipped"`
	SourceBalance string        `json:"source_balance_total"`
	TargetBalance string        `json:"target_balance_total"`
	RoundingDelta string        `json:"rounding_delta"`
}

// Plan 只读预演（生产可跑）：读取源额度行并折算，不写库。
func (r *Runner) Plan(ctx context.Context) (*PlanReport, error) {
	sources, err := r.loadSources(ctx, nil)
	if err != nil {
		return nil, err
	}
	groups, skipped, err := Plan(sources)
	if err != nil {
		return nil, err
	}
	report := &PlanReport{Batch: r.batch, Groups: groups, Skipped: skipped}
	report.SourceBalance, report.TargetBalance, report.RoundingDelta = summarizePlan(groups)
	if len(groups) == 0 && len(skipped) == 0 {
		return nil, ErrNothingToDo
	}
	return report, nil
}

// summarizePlan 汇总「折算前余额 / 折算后余额 / 取整差额」。
func summarizePlan(groups []TargetGroup) (sourceTotal, targetTotal, roundingDelta string) {
	sourceCents := int64(0)
	targetCents := int64(0)
	roundingCents := int64(0)
	for _, group := range groups {
		for _, source := range group.Sources {
			sourceCents += source.Balance
			rule, ok := RuleForProduct(source.ProductCode)
			if !ok {
				continue
			}
			sourceRule, ok := rule.SourceUnit(source.Unit)
			if !ok {
				continue
			}
			scaled := ScaleCents(source.Balance, sourceRule.Factor)
			targetCents += scaled
			// 目标「分」与源分×系数比较，差额就是取整增益。
			roundingCents += scaled - source.Balance*sourceRule.Factor
		}
	}
	return string(billing.FormatQuotaCents(sourceCents)),
		string(billing.FormatQuotaCents(targetCents)),
		string(billing.FormatQuotaCents(roundingCents))
}

// ApplyReport 是 apply 的结果。
type ApplyReport struct {
	Batch         string   `json:"batch"`
	Groups        int      `json:"groups"`
	SourceRows    int      `json:"source_rows"`
	ClearedRows   int      `json:"cleared_rows"`
	SkippedRows   int      `json:"skipped_rows"`
	SourceBalance string   `json:"source_balance_total"`
	TargetBalance string   `json:"target_balance_total"`
	RoundingDelta string   `json:"rounding_delta"`
	Products      []string `json:"products"`
}

// Apply 在一个事务里完成折算：写流水 → 存档 → 写目标行 → 清零源行。
//
// 整批一个事务：任何一行失败都回滚，不会留下「一半 hour 一半 person」。
func (r *Runner) Apply(ctx context.Context) (*ApplyReport, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin unit switch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	sources, err := r.loadSources(ctx, tx)
	if err != nil {
		return nil, err
	}
	groups, skipped, err := Plan(sources)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, ErrNothingToDo
	}
	// 安全阀：目标单位必须在该产品的按单位价目里。否则折算会生成「无人可扣」的死额度
	//（例：获客 2027 价目只有 shot/record/video_script，把它的旧 hour 折成 person 就没人能消费）。
	priced, err := r.loadPerUnitPriceUnits(ctx, tx)
	if err != nil {
		return nil, err
	}
	if problems := unpricedTargets(groups, priced); len(problems) > 0 {
		return nil, fmt.Errorf("%w：%s", ErrUnpricedTarget, strings.Join(problems, "；"))
	}

	report := &ApplyReport{Batch: r.batch, SkippedRows: len(skipped)}
	report.SourceBalance, report.TargetBalance, report.RoundingDelta = summarizePlan(groups)
	productSet := make(map[string]struct{}, 4)
	appliedIDs := make([]int64, 0, len(sources))

	for _, group := range groups {
		applied, err := r.applyGroup(ctx, tx, group)
		if err != nil {
			return nil, err
		}
		if !applied {
			continue
		}
		report.Groups++
		productSet[group.ProductCode] = struct{}{}
		for _, source := range group.Sources {
			appliedIDs = append(appliedIDs, source.ID)
		}
	}
	if report.Groups == 0 {
		return nil, ErrNothingToDo
	}
	report.SourceRows = len(appliedIDs)
	if err := r.clearSources(ctx, tx, appliedIDs); err != nil {
		return nil, err
	}
	report.ClearedRows = len(appliedIDs)
	for product := range productSet {
		report.Products = append(report.Products, product)
	}
	sort.Strings(report.Products)

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit unit switch transaction: %w", err)
	}
	return report, nil
}

// applyGroup 写一组目标额度；返回 false 表示该批次已折算过（幂等命中）。
//
// 幂等判断放在「整组写任何东西之前」：只要组内任一源行的 usage 键已存在，就整组跳过。
// 否则旧实现会在循环中途命中幂等键后返回，留下本组前半部分已写、后半部分没写的流水。
func (r *Runner) applyGroup(ctx context.Context, tx pgx.Tx, group TargetGroup) (bool, error) {
	targetExists, err := targetRowExists(ctx, tx, group)
	if err != nil {
		return false, err
	}
	for _, source := range group.Sources {
		usageKey := switchKey(r.batch, source, "usage")
		if len(usageKey) > 128 {
			return false, fmt.Errorf("幂等键超过 128 字符：%s", usageKey)
		}
		exists, err := ledgerKeyExists(ctx, tx, source.TenantID, usageKey)
		if err != nil {
			return false, err
		}
		if exists {
			// 这一批已经折算过这条源行（整组会一起命中），直接跳过。
			return false, nil
		}
	}
	for _, source := range group.Sources {
		rule, _ := RuleForProduct(source.ProductCode)
		sourceRule, _ := rule.SourceUnit(source.Unit)
		usageKey := switchKey(r.batch, source, "usage")
		inserted, err := insertLedger(ctx, tx,
			source.TenantID, source.ProductCode, source.Unit,
			"usage", -source.Balance, "单位切换折算：小时→人次（1h=6人次）",
			usageKey, r.operator)
		if err != nil {
			return false, err
		}
		if !inserted {
			// 预检之后仍然命中：说明另一个进程用同一批次并发折算，直接整批失败更安全。
			return false, fmt.Errorf("并发折算冲突：幂等键 %s 已被写入，请回滚后重跑", usageKey)
		}
		grantKey := switchKey(r.batch, source, "grant")
		if _, err := insertLedger(ctx, tx,
			group.TenantID, group.ProductCode, group.TargetUnit,
			"grant", ScaleCents(source.Granted, sourceRule.Factor),
			"单位切换折算：小时→人次（1h=6人次）", grantKey, r.operator); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO product_entitlements_unit_switch_archive
    (batch, tenant_id, product_code, source_unit, target_unit, edition, quota_type,
     source_granted, source_used, source_rollover, source_balance, source_period_end, source_status,
     factor, target_granted, target_rollover, target_balance, target_created, switch_key)
VALUES ($1, $2, $3, $4, $5, $6, $7,
        $8::numeric, $9::numeric, $10::numeric, $11::numeric, $12::date, $13,
        $14::numeric, $15::numeric, $16::numeric, $17::numeric, $18, $19)
ON CONFLICT (batch, tenant_id, product_code, source_unit, edition, quota_type) DO NOTHING`,
			r.batch, source.TenantID, source.ProductCode, source.Unit, group.TargetUnit,
			source.Edition, source.QuotaType,
			billing.FormatQuotaCents(source.Granted).String(),
			billing.FormatQuotaCents(source.Used).String(),
			billing.FormatQuotaCents(source.Rollover).String(),
			billing.FormatQuotaCents(source.Balance).String(),
			source.PeriodEnd, source.Status, sourceRule.Factor,
			billing.FormatQuotaCents(ScaleCents(source.Granted, sourceRule.Factor)).String(),
			billing.FormatQuotaCents(ScaleCents(source.Rollover, sourceRule.Factor)).String(),
			billing.FormatQuotaCents(ScaleCents(source.Balance, sourceRule.Factor)).String(),
			!targetExists, usageKey); err != nil {
			return false, fmt.Errorf("archive switch row %s/%s: %w", source.ProductCode, source.Unit, err)
		}
	}
	if err := upsertTargetRow(ctx, tx, group); err != nil {
		return false, err
	}
	return true, nil
}

// clearSources 清零已折算的源额度行（granted/used 原值保留供审计）。
func (r *Runner) clearSources(ctx context.Context, tx pgx.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET balance = 0, status = 'cleared', updated_at = NOW()
WHERE id = ANY($1)`, ids); err != nil {
		return fmt.Errorf("clear source entitlements: %w", err)
	}
	return nil
}

// upsertTargetRow 写入目标额度行：同一租户同一产品同一目标单位合并为一行。
func upsertTargetRow(ctx context.Context, tx pgx.Tx, group TargetGroup) error {
	used := group.Used()
	if _, err := tx.Exec(ctx, `
INSERT INTO product_entitlements
    (tenant_id, product_code, unit, edition, quota_type, granted, used, rollover_bal, balance, period_end, status)
VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8::numeric, $9::numeric, $10::date, $11)
ON CONFLICT (tenant_id, product_code, unit, edition, quota_type)
DO UPDATE SET granted = product_entitlements.granted + EXCLUDED.granted,
              rollover_bal = product_entitlements.rollover_bal + EXCLUDED.rollover_bal,
              balance = product_entitlements.balance + EXCLUDED.balance,
              used = (product_entitlements.granted + EXCLUDED.granted)
                     + (product_entitlements.rollover_bal + EXCLUDED.rollover_bal)
                     - (product_entitlements.balance + EXCLUDED.balance),
              period_end = GREATEST(product_entitlements.period_end, EXCLUDED.period_end),
              status = CASE
                         WHEN product_entitlements.status = 'paused' OR EXCLUDED.status = 'paused' THEN 'paused'
                         ELSE 'active'
                       END,
              updated_at = NOW()`,
		group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType,
		billing.FormatQuotaCents(group.Granted).String(),
		billing.FormatQuotaCents(used).String(),
		billing.FormatQuotaCents(group.Rollover).String(),
		billing.FormatQuotaCents(group.Balance).String(),
		group.PeriodEnd, group.Status); err != nil {
		return fmt.Errorf("upsert target entitlement %d/%s/%s: %w",
			group.TenantID, group.ProductCode, group.TargetUnit, err)
	}
	return nil
}

// loadPerUnitPriceUnits 读取「按单位定价」的产品→单位集合（product_catalog_units，price_model=per_unit）。
//
// 折算只能落在有价目的单位上，否则目标额度没有产品入口会扣它（死额度）。
func (r *Runner) loadPerUnitPriceUnits(ctx context.Context, tx pgx.Tx) (map[string]map[string]struct{}, error) {
	rows, err := tx.Query(ctx, `
SELECT DISTINCT product_code, unit
FROM product_catalog_units
WHERE price_model = 'per_unit'`)
	if err != nil {
		return nil, fmt.Errorf("load per-unit price list: %w", err)
	}
	defer rows.Close()
	priced := make(map[string]map[string]struct{}, 8)
	for rows.Next() {
		var productCode, unit string
		if err := rows.Scan(&productCode, &unit); err != nil {
			return nil, fmt.Errorf("scan per-unit price: %w", err)
		}
		productCode = strings.ToLower(strings.TrimSpace(productCode))
		if priced[productCode] == nil {
			priced[productCode] = make(map[string]struct{}, 4)
		}
		priced[productCode][strings.ToLower(strings.TrimSpace(unit))] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate per-unit price: %w", err)
	}
	return priced, nil
}

// unpricedTargets 找出「目标单位不在该产品按单位价目里」的折算组，返回可读的问题清单。
func unpricedTargets(groups []TargetGroup, priced map[string]map[string]struct{}) []string {
	problems := make([]string, 0)
	for _, group := range groups {
		productCode := strings.ToLower(strings.TrimSpace(group.ProductCode))
		targetUnit := strings.ToLower(strings.TrimSpace(group.TargetUnit))
		if _, ok := priced[productCode][targetUnit]; ok {
			continue
		}
		sources := make([]string, 0, len(group.Sources))
		for _, source := range group.Sources {
			sources = append(sources, source.Unit)
		}
		available := make([]string, 0, len(priced[productCode]))
		for unit := range priced[productCode] {
			available = append(available, unit)
		}
		sort.Strings(available)
		problems = append(problems, fmt.Sprintf(
			"%s: %s → %s（该产品按单位价目只有 %s，没有 %s）",
			productCode, strings.Join(sources, "+"), targetUnit,
			strings.Join(available, "/"), targetUnit))
	}
	sort.Strings(problems)
	return problems
}

// targetRowExists 判断目标额度行是否已存在（回滚时决定能不能整行删掉）。
func targetRowExists(ctx context.Context, tx pgx.Tx, group TargetGroup) (bool, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1 FROM product_entitlements
    WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5
)`, group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType).Scan(&exists); err != nil {
		return false, fmt.Errorf("check target entitlement: %w", err)
	}
	return exists, nil
}

// switchKey 生成折算流水的幂等键：switch:<batch>:<tenant>:<product>:<unit>:<edition>:<quotaType>:<type>。
//
// edition 必须进键：product_entitlements 的唯一身份是 (tenant, product, unit, edition, quota_type)，
// 漏掉 edition 会让同一产品同单位的 standard / light 两行共用一个幂等键，第二组被静默跳过。
func switchKey(batch string, row SourceRow, kind string) string {
	return fmt.Sprintf("switch:%s:%d:%s:%s:%s:%s:%s",
		batch, row.TenantID, row.ProductCode, row.Unit, row.Edition, row.QuotaType, kind)
}

// reverseKey 生成回滚流水的幂等键：switchr:<batch>:...（同样含 edition）。
func reverseKey(batch string, row switchArchiveRow, kind string) string {
	return fmt.Sprintf("switchr:%s:%d:%s:%s:%s:%s:%s",
		batch, row.TenantID, row.ProductCode, row.SourceUnit, row.Edition, row.QuotaType, kind)
}

// ledgerKeyExists 判断幂等键是否已写入（只读，用于整组幂等预检）。
func ledgerKeyExists(ctx context.Context, tx pgx.Tx, tenantID int64, key string) (bool, error) {
	var exists bool
	if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM entitlement_ledger WHERE tenant_id = $1 AND idempotency_key = $2)`,
		tenantID, key).Scan(&exists); err != nil {
		return false, fmt.Errorf("check switch ledger key %s: %w", key, err)
	}
	return exists, nil
}

// insertLedger 写一条带幂等键的流水；已存在返回 false。
func insertLedger(ctx context.Context, tx pgx.Tx, tenantID int64, productCode, unit, entryType string,
	amountCents int64, reason, key, operator string) (bool, error) {
	tag, err := tx.Exec(ctx, `
INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
VALUES ($1, $2, $3, $4, $5::numeric, 'correction', $6, $7, $8)
ON CONFLICT DO NOTHING`,
		tenantID, productCode, unit, entryType,
		billing.FormatQuotaCents(amountCents).String(), reason, key, operator)
	if err != nil {
		return false, fmt.Errorf("insert switch ledger %s: %w", key, err)
	}
	return tag.RowsAffected() > 0, nil
}

// loadSources 读取待折算的源额度行；tx 为空时用连接池（只读预演）。
func (r *Runner) loadSources(ctx context.Context, tx pgx.Tx) ([]SourceRow, error) {
	conditions := make([]string, 0, len(ProductRules))
	args := make([]any, 0, len(ProductRules)*2)
	for _, rule := range ProductRules {
		for _, source := range rule.Sources {
			args = append(args, rule.Product, source.Unit)
			conditions = append(conditions, fmt.Sprintf("(product_code = $%d AND unit = $%d)", len(args)-1, len(args)))
		}
	}
	if len(conditions) == 0 {
		return nil, nil
	}
	where := `(` + strings.Join(conditions, " OR ") + `)`
	if len(r.tenants) > 0 {
		args = append(args, r.tenants)
		where += fmt.Sprintf(" AND tenant_id = ANY($%d)", len(args))
	}
	query := `
SELECT id, tenant_id, product_code, unit, edition, quota_type, to_char(period_end, 'YYYY-MM-DD'), status,
       granted::text, used::text, rollover_bal::text, balance::text
FROM product_entitlements
WHERE ` + where + `
ORDER BY tenant_id, product_code, unit, id`
	if tx != nil {
		query += " FOR UPDATE"
	}
	var rows pgx.Rows
	var err error
	if tx != nil {
		rows, err = tx.Query(ctx, query, args...)
	} else {
		rows, err = r.pool.Query(ctx, query, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("load switch source rows: %w", err)
	}
	defer rows.Close()

	items := make([]SourceRow, 0, 64)
	for rows.Next() {
		var (
			item                             SourceRow
			granted, used, rollover, balance string
		)
		if err := rows.Scan(&item.ID, &item.TenantID, &item.ProductCode, &item.Unit, &item.Edition,
			&item.QuotaType, &item.PeriodEnd, &item.Status,
			&granted, &used, &rollover, &balance); err != nil {
			return nil, fmt.Errorf("scan switch source row: %w", err)
		}
		if item.Granted, err = billing.ParseQuotaCents("granted", billing.Decimal(granted)); err != nil {
			return nil, err
		}
		if item.Used, err = billing.ParseQuotaCents("used", billing.Decimal(used)); err != nil {
			return nil, err
		}
		if item.Rollover, err = billing.ParseQuotaCents("rollover_bal", billing.Decimal(rollover)); err != nil {
			return nil, err
		}
		if item.Balance, err = billing.ParseQuotaCents("balance", billing.Decimal(balance)); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate switch source rows: %w", err)
	}
	return items, nil
}

// ---------------------------------------------------------------------------
// 回滚
// ---------------------------------------------------------------------------

// switchArchiveRow 是折算存档的一行。
type switchArchiveRow struct {
	ID              int64
	TenantID        int64
	ProductCode     string
	SourceUnit      string
	TargetUnit      string
	Edition         string
	QuotaType       string
	SourceGranted   int64
	SourceUsed      int64
	SourceRollover  int64
	SourceBalance   int64
	SourcePeriodEnd string
	SourceStatus    string
	TargetGranted   int64
	TargetRollover  int64
	TargetBalance   int64
	TargetCreated   bool
}

// RollbackReport 是回滚结果。
type RollbackReport struct {
	Batch      string `json:"batch"`
	Groups     int    `json:"groups"`
	SourceRows int    `json:"source_rows"`
	Restored   int    `json:"restored_rows"`
	Reversed   int    `json:"reversed_ledger_rows"`
}

// Rollback 按批次反向冲销：恢复源额度行、扣回目标额度、写反向流水。
func (r *Runner) Rollback(ctx context.Context) (*RollbackReport, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin rollback transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := loadArchive(ctx, tx, r.batch)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNothingToDo
	}
	// 安全阀：目标额度被消耗后原样回滚会凭空多出额度。
	consumed, err := targetConsumed(ctx, tx, rows)
	if err != nil {
		return nil, err
	}
	if consumed {
		return nil, ErrRollbackBlocked
	}
	// 安全阀 2：折算后目标行被别的业务改过（加量 / 赠送 / 续费 / 扣了又退）。
	// 新建的目标行会整行删除、合并进已有行的按存档回减，两种都会抹掉后续业务，必须人工处理。
	drifted, err := targetDrifted(ctx, tx, rows)
	if err != nil {
		return nil, err
	}
	if drifted {
		return nil, ErrRollbackDrifted
	}

	report := &RollbackReport{Batch: r.batch}
	groups := groupArchive(rows)
	for _, group := range groups {
		reversed := 0
		for _, row := range group.Rows {
			usageKey := reverseKey(r.batch, row, "usage")
			inserted, err := insertLedger(ctx, tx,
				row.TenantID, row.ProductCode, row.TargetUnit, "usage", -row.TargetGranted,
				"单位切换回滚：人次→小时（撤销 switch 批次）", usageKey, r.operator)
			if err != nil {
				return nil, err
			}
			if !inserted {
				continue
			}
			grantKey := reverseKey(r.batch, row, "grant")
			if _, err := insertLedger(ctx, tx,
				row.TenantID, row.ProductCode, row.SourceUnit, "grant", row.SourceBalance,
				"单位切换回滚：人次→小时（撤销 switch 批次）", grantKey, r.operator); err != nil {
				return nil, err
			}
			reversed++
			if err := restoreSourceRow(ctx, tx, row); err != nil {
				return nil, err
			}
			report.Restored++
			if _, err := tx.Exec(ctx, `
UPDATE product_entitlements_unit_switch_archive
SET reverted_at = NOW()
WHERE id = $1 AND reverted_at IS NULL`, row.ID); err != nil {
				return nil, fmt.Errorf("mark archive row reverted: %w", err)
			}
		}
		report.Reversed += reversed
		if reversed == 0 {
			continue
		}
		report.Groups++
		if err := reverseTargetRow(ctx, tx, group); err != nil {
			return nil, err
		}
		report.SourceRows += len(group.Rows)
	}
	if report.Groups == 0 {
		return nil, ErrNothingToDo
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit rollback transaction: %w", err)
	}
	return report, nil
}

// archiveGroup 是同一目标额度行的存档集合。
type archiveGroup struct {
	TenantID    int64
	ProductCode string
	TargetUnit  string
	Edition     string
	QuotaType   string
	Rows        []switchArchiveRow
}

func groupArchive(rows []switchArchiveRow) []archiveGroup {
	index := make(map[string]int, len(rows))
	groups := make([]archiveGroup, 0, len(rows))
	for _, row := range rows {
		key := groupKey(row.TenantID, row.ProductCode, row.TargetUnit, row.Edition, row.QuotaType)
		position, exists := index[key]
		if !exists {
			position = len(groups)
			index[key] = position
			groups = append(groups, archiveGroup{
				TenantID: row.TenantID, ProductCode: row.ProductCode, TargetUnit: row.TargetUnit,
				Edition: row.Edition, QuotaType: row.QuotaType,
			})
		}
		groups[position].Rows = append(groups[position].Rows, row)
	}
	return groups
}

// loadArchive 读取批次内未回滚的存档行。
func loadArchive(ctx context.Context, tx pgx.Tx, batch string) ([]switchArchiveRow, error) {
	rows, err := tx.Query(ctx, `
SELECT id, tenant_id, product_code, source_unit, target_unit, edition, quota_type,
       source_granted::text, source_used::text, source_rollover::text, source_balance::text,
       to_char(source_period_end, 'YYYY-MM-DD'), source_status,
       target_granted::text, target_rollover::text, target_balance::text, target_created
FROM product_entitlements_unit_switch_archive
WHERE batch = $1 AND reverted_at IS NULL
ORDER BY tenant_id, product_code, source_unit, id
FOR UPDATE`, batch)
	if err != nil {
		return nil, fmt.Errorf("load switch archive: %w", err)
	}
	defer rows.Close()

	items := make([]switchArchiveRow, 0, 64)
	for rows.Next() {
		var (
			item                                         switchArchiveRow
			granted, used, rollover, balance             string
			targetGranted, targetRollover, targetBalance string
		)
		if err := rows.Scan(&item.ID, &item.TenantID, &item.ProductCode, &item.SourceUnit, &item.TargetUnit,
			&item.Edition, &item.QuotaType,
			&granted, &used, &rollover, &balance, &item.SourcePeriodEnd, &item.SourceStatus,
			&targetGranted, &targetRollover, &targetBalance, &item.TargetCreated); err != nil {
			return nil, fmt.Errorf("scan switch archive row: %w", err)
		}
		if item.SourceGranted, err = billing.ParseQuotaCents("source_granted", billing.Decimal(granted)); err != nil {
			return nil, err
		}
		if item.SourceUsed, err = billing.ParseQuotaCents("source_used", billing.Decimal(used)); err != nil {
			return nil, err
		}
		if item.SourceRollover, err = billing.ParseQuotaCents("source_rollover", billing.Decimal(rollover)); err != nil {
			return nil, err
		}
		if item.SourceBalance, err = billing.ParseQuotaCents("source_balance", billing.Decimal(balance)); err != nil {
			return nil, err
		}
		if item.TargetGranted, err = billing.ParseQuotaCents("target_granted", billing.Decimal(targetGranted)); err != nil {
			return nil, err
		}
		if item.TargetRollover, err = billing.ParseQuotaCents("target_rollover", billing.Decimal(targetRollover)); err != nil {
			return nil, err
		}
		if item.TargetBalance, err = billing.ParseQuotaCents("target_balance", billing.Decimal(targetBalance)); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate switch archive rows: %w", err)
	}
	return items, nil
}

// targetConsumed 判断目标额度是否已被消耗过（当前余额 < 折算写入的余额）。
func targetConsumed(ctx context.Context, tx pgx.Tx, rows []switchArchiveRow) (bool, error) {
	expected := make(map[string]int64, len(rows))
	for _, row := range rows {
		key := groupKey(row.TenantID, row.ProductCode, row.TargetUnit, row.Edition, row.QuotaType)
		expected[key] += row.TargetBalance
	}
	for _, group := range groupArchive(rows) {
		key := groupKey(group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType)
		var balance string
		err := tx.QueryRow(ctx, `
SELECT balance::text FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5`,
			group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType).Scan(&balance)
		if errors.Is(err, pgx.ErrNoRows) {
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("check target balance before rollback: %w", err)
		}
		cents, err := billing.ParseQuotaCents("balance", billing.Decimal(balance))
		if err != nil {
			return false, err
		}
		if cents < expected[key] {
			return true, nil
		}
	}
	return false, nil
}

// targetDrifted 判断「本次新建的目标行」是否被折算之后的业务改过。
//
// 只对 target_created=true 的组做严格校验：回滚会整行删除这些行，
// 只要 granted / rollover / balance 与存档不一致，就说明后面又加量/赠送/续费过，
// 删除等于吞掉后续业务。合并进已有行的组（created=false）按存档回减本次贡献，
// 不会删除别人加的额度，因此不做精确比较。
func targetDrifted(ctx context.Context, tx pgx.Tx, rows []switchArchiveRow) (bool, error) {
	for _, group := range groupArchive(rows) {
		created := true
		expectedGranted, expectedRollover, expectedBalance := int64(0), int64(0), int64(0)
		for _, row := range group.Rows {
			created = created && row.TargetCreated
			expectedGranted += row.TargetGranted
			expectedRollover += row.TargetRollover
			expectedBalance += row.TargetBalance
		}
		if !created {
			continue
		}
		var granted, rollover, balance string
		err := tx.QueryRow(ctx, `
SELECT granted::text, rollover_bal::text, balance::text
FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5`,
			group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType).
			Scan(&granted, &rollover, &balance)
		if errors.Is(err, pgx.ErrNoRows) {
			// 行已不存在：消费/清账路径已改过，交给 targetConsumed 之外的保守拒绝。
			return true, nil
		}
		if err != nil {
			return false, fmt.Errorf("check target entitlement drift: %w", err)
		}
		grantedCents, err := billing.ParseQuotaCents("granted", billing.Decimal(granted))
		if err != nil {
			return false, err
		}
		rolloverCents, err := billing.ParseQuotaCents("rollover_bal", billing.Decimal(rollover))
		if err != nil {
			return false, err
		}
		balanceCents, err := billing.ParseQuotaCents("balance", billing.Decimal(balance))
		if err != nil {
			return false, err
		}
		if grantedCents != expectedGranted || rolloverCents != expectedRollover || balanceCents != expectedBalance {
			return true, nil
		}
	}
	return false, nil
}

// reverseTargetRow 扣回折算写入的目标额度；若是本次新建且已清零，整行删除。
func reverseTargetRow(ctx context.Context, tx pgx.Tx, group archiveGroup) error {
	targetGranted := int64(0)
	targetRollover := int64(0)
	targetBalance := int64(0)
	created := true
	for _, row := range group.Rows {
		targetGranted += row.TargetGranted
		targetRollover += row.TargetRollover
		targetBalance += row.TargetBalance
		created = created && row.TargetCreated
	}
	if created {
		if _, err := tx.Exec(ctx, `
DELETE FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5`,
			group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType); err != nil {
			return fmt.Errorf("delete migrated target entitlement: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET granted = granted - $6::numeric,
    rollover_bal = rollover_bal - $7::numeric,
    balance = balance - $8::numeric,
    used = (granted - $6::numeric) + (rollover_bal - $7::numeric) - (balance - $8::numeric),
    updated_at = NOW()
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5`,
		group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType,
		billing.FormatQuotaCents(targetGranted).String(),
		billing.FormatQuotaCents(targetRollover).String(),
		billing.FormatQuotaCents(targetBalance).String()); err != nil {
		return fmt.Errorf("reverse target entitlement: %w", err)
	}
	return nil
}

// restoreSourceRow 按存档恢复源额度行的原值。
func restoreSourceRow(ctx context.Context, tx pgx.Tx, row switchArchiveRow) error {
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET granted = $6::numeric,
    used = $7::numeric,
    rollover_bal = $8::numeric,
    balance = $9::numeric,
    period_end = $10::date,
    status = $11,
    updated_at = NOW()
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3 AND edition = $4 AND quota_type = $5`,
		row.TenantID, row.ProductCode, row.SourceUnit, row.Edition, row.QuotaType,
		billing.FormatQuotaCents(row.SourceGranted).String(),
		billing.FormatQuotaCents(row.SourceUsed).String(),
		billing.FormatQuotaCents(row.SourceRollover).String(),
		billing.FormatQuotaCents(row.SourceBalance).String(),
		row.SourcePeriodEnd, row.SourceStatus); err != nil {
		return fmt.Errorf("restore source entitlement: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 校验
// ---------------------------------------------------------------------------

// VerifyProduct 是一个产品的迁移前后对照。
type VerifyProduct struct {
	ProductCode      string `json:"product_code"`
	SourceRows       int64  `json:"source_rows"`
	SourceBalance    string `json:"source_balance"`
	TargetRecords    int64  `json:"switch_records"`
	TargetBalance    string `json:"target_balance"`
	RoundingDelta    string `json:"rounding_delta"`
	RemainingSources int64  `json:"remaining_source_rows"`
}

// VerifyReport 是迁移校验结果（只读）。
type VerifyReport struct {
	Batch          string          `json:"batch"`
	Products       []VerifyProduct `json:"products"`
	InvariantBad   int64           `json:"invariant_bad_rows"`
	ArchiveCount   int64           `json:"archive_rows"`
	RevertedCount  int64           `json:"reverted_rows"`
	UnbalancedRows []string        `json:"unbalanced_sample,omitempty"`
}

// Verify 做迁移前后对照（只读，可对生产执行）：
//   - 每个产品的折算前余额（存档）与折算后余额（存档）以及取整差额；
//   - 源单位是否还有未清零的活跃行（应为 0）；
//   - 额度表恒等式 balance = rollover + granted − used 的异常行数（cleared 行豁免）。
func (r *Runner) Verify(ctx context.Context) (*VerifyReport, error) {
	report := &VerifyReport{Batch: r.batch, Products: make([]VerifyProduct, 0, 4)}

	rows, err := r.pool.Query(ctx, `
SELECT product_code,
       count(*),
       COALESCE(SUM(source_balance), 0)::text,
       count(*) FILTER (WHERE reverted_at IS NULL),
       COALESCE(SUM(target_balance) FILTER (WHERE reverted_at IS NULL), 0)::text,
       COALESCE(SUM(target_balance - round(source_balance * factor)) FILTER (WHERE reverted_at IS NULL), 0)::text
FROM product_entitlements_unit_switch_archive
WHERE batch = $1
GROUP BY 1
ORDER BY 1`, r.batch)
	if err != nil {
		return nil, fmt.Errorf("verify switch archive: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			item                                VerifyProduct
			sourceBalance, targetBalance, delta string
		)
		if err := rows.Scan(&item.ProductCode, &item.SourceRows, &sourceBalance,
			&item.TargetRecords, &targetBalance, &delta); err != nil {
			return nil, fmt.Errorf("scan verify row: %w", err)
		}
		item.SourceBalance = sourceBalance
		item.TargetBalance = targetBalance
		item.RoundingDelta = delta
		report.Products = append(report.Products, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate verify rows: %w", err)
	}

	if err := r.pool.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE reverted_at IS NOT NULL)
FROM product_entitlements_unit_switch_archive WHERE batch = $1`, r.batch).
		Scan(&report.ArchiveCount, &report.RevertedCount); err != nil {
		return nil, fmt.Errorf("verify archive counts: %w", err)
	}

	// 源单位剩余活跃行：折算后应为 0。
	// 没有折算规则的产品（如获客，旧 hour 按归档作废处理）没有「源单位」概念，跳过。
	for index := range report.Products {
		units := sourceUnits(report.Products[index].ProductCode)
		if len(units) == 0 {
			continue
		}
		var remaining int64
		if err := r.pool.QueryRow(ctx, `
SELECT count(*) FROM product_entitlements
WHERE product_code = $1 AND unit = ANY($2) AND status NOT IN ('expired', 'cleared')
  AND (granted <> 0 OR balance <> 0 OR used <> 0)`,
			report.Products[index].ProductCode, units).
			Scan(&remaining); err != nil {
			return nil, fmt.Errorf("verify remaining sources: %w", err)
		}
		report.Products[index].RemainingSources = remaining
	}

	// 恒等式检查（clear 行豁免：它们按口径保留 granted/used 原值、balance 归零）。
	badRows, err := r.pool.Query(ctx, `
SELECT tenant_id, product_code, unit, status, granted::text, used::text, rollover_bal::text, balance::text
FROM product_entitlements
WHERE status <> 'cleared'
  AND balance <> rollover_bal + granted - used
ORDER BY tenant_id, product_code, unit
LIMIT 20`)
	if err != nil {
		return nil, fmt.Errorf("verify entitlement invariant: %w", err)
	}
	defer badRows.Close()
	for badRows.Next() {
		var (
			tenantID                         int64
			productCode, unit, status        string
			granted, used, rollover, balance string
		)
		if err := badRows.Scan(&tenantID, &productCode, &unit, &status, &granted, &used, &rollover, &balance); err != nil {
			return nil, fmt.Errorf("scan invariant row: %w", err)
		}
		report.InvariantBad++
		report.UnbalancedRows = append(report.UnbalancedRows,
			fmt.Sprintf("tenant=%d %s/%s status=%s granted=%s used=%s rollover=%s balance=%s",
				tenantID, productCode, unit, status, granted, used, rollover, balance))
	}
	if err := badRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate invariant rows: %w", err)
	}
	return report, nil
}

// sourceUnits 返回产品在规则里配置的源单位（用于校验「源行是否已清零」）。
func sourceUnits(productCode string) []string {
	rule, ok := RuleForProduct(productCode)
	if !ok {
		return nil
	}
	units := make([]string, 0, len(rule.Sources))
	for _, source := range rule.Sources {
		units = append(units, source.Unit)
	}
	return units
}
