package billing

// 额度行「归档作废」：把无法被任何新单位承接的旧额度整行存档、清零并标记 voided。
//
// 使用场景（死额度处置 A 方案）：折算后发现某产品的旧额度没有任何新单位能承接
// （例：获客旧 hour 折成 person，但获客 2027 价目只有 shot/record/video_script），
// 这批额度既不能用、又不能继续挂在余额里，只能归档作废，客户按新订阅重新开通。
//
// 口径：
//   - 只处理「死额度」：产品有按单位价目、但该额度行的单位不在价目里，且不是归档单位
//     （hour/round/prompt 是归档数据，不动）；
//   - 归档表只增不改（product_entitlements_archive，source_row_id 唯一）；
//   - 清零后 status='voided'，并写一条 usage 流水留痕，保持 balance = granted - used；
//   - 只读盘点与写库分开（plan / apply），写库整批一个事务。

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrVoidNothingToDo 表示没有可作废的死额度行。
var ErrVoidNothingToDo = errors.New("billing: no dead-quota entitlement rows to void")

// VoidFilter 是死额度筛选条件（空字段表示不限）。
type VoidFilter struct {
	ProductCode string
	Unit        string
	TenantIDs   []int64
}

// VoidRow 是一条待作废/已作废的额度行。
type VoidRow struct {
	ID          int64  `json:"id"`
	TenantID    int64  `json:"tenant_id"`
	ProductCode string `json:"product_code"`
	Unit        string `json:"unit"`
	Edition     string `json:"edition"`
	QuotaType   string `json:"quota_type"`
	Granted     string `json:"granted"`
	Used        string `json:"used"`
	Rollover    string `json:"rollover_bal"`
	Balance     string `json:"balance"`
	PeriodEnd   string `json:"period_end"`
	Status      string `json:"status"`
}

// VoidInput 是执行一次归档作废的入参。
type VoidInput struct {
	Batch    string
	Reason   string
	Operator string
	Filter   VoidFilter
}

// VoidReport 是归档作废的结果。
type VoidReport struct {
	Batch       string    `json:"batch"`
	Reason      string    `json:"reason"`
	MatchedRows int       `json:"matched_rows"`
	Archived    int       `json:"archived_rows"`
	Skipped     int       `json:"skipped_rows"`
	Voided      int       `json:"voided_rows"`
	VoidedTotal string    `json:"voided_balance_total"`
	Rows        []VoidRow `json:"rows"`
}

// deadQuotaWhere 是「死额度」的判定条件：产品有按单位价目，但这一行的单位不在价目里。
//
// 归档单位（hour/round/prompt）排除在外：它们是历史事实，不需要再作废一次。
const deadQuotaWhere = `
  e.status NOT IN ('expired', 'cleared', 'voided')
  AND e.balance > 0
  AND e.unit NOT IN ('hour', 'round', 'prompt')
  AND EXISTS (
      SELECT 1 FROM product_catalog_units u
      WHERE u.product_code = e.product_code AND u.price_model = 'per_unit'
  )
  AND NOT EXISTS (
      SELECT 1 FROM product_catalog_units u
      WHERE u.product_code = e.product_code AND u.unit = e.unit AND u.price_model = 'per_unit'
  )`

// deadQuotaFilterSQL 把筛选条件拼成 SQL 片段与参数。
func deadQuotaFilter(filter VoidFilter, startArg int) (string, []any) {
	clause := ""
	args := make([]any, 0, 3)
	if code := normalizeEnum(filter.ProductCode); code != "" {
		args = append(args, code)
		clause += fmt.Sprintf(" AND e.product_code = $%d", startArg+len(args)-1)
	}
	if unit := normalizeEnum(filter.Unit); unit != "" {
		args = append(args, unit)
		clause += fmt.Sprintf(" AND e.unit = $%d", startArg+len(args)-1)
	}
	if len(filter.TenantIDs) > 0 {
		args = append(args, filter.TenantIDs)
		clause += fmt.Sprintf(" AND e.tenant_id = ANY($%d)", startArg+len(args)-1)
	}
	return clause, args
}

// ListDeadQuotaRows 只读盘点死额度行（生产可直接跑）。
func (s *Store) ListDeadQuotaRows(ctx context.Context, filter VoidFilter) ([]VoidRow, error) {
	clause, args := deadQuotaFilter(filter, 1)
	rows, err := s.pool.Query(ctx, `
SELECT e.id, e.tenant_id, e.product_code, e.unit, e.edition, e.quota_type,
       e.granted::text, e.used::text, e.rollover_bal::text, e.balance::text,
       to_char(e.period_end, 'YYYY-MM-DD'), e.status
FROM product_entitlements e
WHERE `+deadQuotaWhere+clause+`
ORDER BY e.tenant_id, e.product_code, e.unit`, args...)
	if err != nil {
		return nil, fmt.Errorf("list dead quota rows: %w", err)
	}
	defer rows.Close()
	items := make([]VoidRow, 0, 8)
	for rows.Next() {
		var item VoidRow
		if err := rows.Scan(&item.ID, &item.TenantID, &item.ProductCode, &item.Unit, &item.Edition,
			&item.QuotaType, &item.Granted, &item.Used, &item.Rollover, &item.Balance,
			&item.PeriodEnd, &item.Status); err != nil {
			return nil, fmt.Errorf("scan dead quota row: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dead quota rows: %w", err)
	}
	return items, nil
}

// VoidDeadQuota 执行归档作废：整批一个事务，逐行存档 + 写流水 + 清零标记 voided。
//
// 幂等：同一行已归档（source_row_id 唯一）或流水幂等键已存在时跳过，不重复扣减。
func (s *Store) VoidDeadQuota(ctx context.Context, input VoidInput) (*VoidReport, error) {
	batch := strings.TrimSpace(input.Batch)
	if batch == "" {
		return nil, invalidf("batch is required")
	}
	if len(batch) > 32 {
		return nil, invalidf("batch must be at most 32 characters")
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		return nil, invalidf("作废原因不能为空")
	}
	if len([]rune(reason)) > 500 {
		return nil, invalidf("作废原因过长")
	}
	operator := strings.TrimSpace(input.Operator)
	if operator == "" {
		operator = "cli:billing-entitlement-void"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin void transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	clause, args := deadQuotaFilter(input.Filter, 1)
	rows, err := tx.Query(ctx, `
SELECT e.id, e.tenant_id, e.product_code, e.unit, e.edition, e.quota_type,
       e.granted::text, e.used::text, e.rollover_bal::text, e.balance::text,
       to_char(e.period_end, 'YYYY-MM-DD'), e.status
FROM product_entitlements e
WHERE `+deadQuotaWhere+clause+`
ORDER BY e.tenant_id, e.product_code, e.unit
FOR UPDATE`, args...)
	if err != nil {
		return nil, fmt.Errorf("lock dead quota rows: %w", err)
	}
	targets := make([]VoidRow, 0, 8)
	for rows.Next() {
		var item VoidRow
		if err := rows.Scan(&item.ID, &item.TenantID, &item.ProductCode, &item.Unit, &item.Edition,
			&item.QuotaType, &item.Granted, &item.Used, &item.Rollover, &item.Balance,
			&item.PeriodEnd, &item.Status); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan dead quota row: %w", err)
		}
		targets = append(targets, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dead quota rows: %w", err)
	}
	if len(targets) == 0 {
		return nil, ErrVoidNothingToDo
	}

	report := &VoidReport{Batch: batch, Reason: reason, MatchedRows: len(targets), Rows: targets}
	totalCents := int64(0)
	for _, row := range targets {
		tag, err := tx.Exec(ctx, `
INSERT INTO product_entitlements_archive
    (batch, source_row_id, tenant_id, product_code, unit, edition, quota_type,
     granted, used, rollover_bal, balance, period_end, status, void_reason, operator)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9::numeric, $10::numeric, $11::numeric,
        $12::date, $13, $14, $15)
ON CONFLICT (source_row_id) DO NOTHING`,
			batch, row.ID, row.TenantID, row.ProductCode, row.Unit, row.Edition, row.QuotaType,
			row.Granted, row.Used, row.Rollover, row.Balance, row.PeriodEnd, row.Status, reason, operator)
		if err != nil {
			return nil, fmt.Errorf("archive dead quota row %d: %w", row.ID, err)
		}
		if tag.RowsAffected() == 0 {
			// 这一行已经归档过（重复执行或别的批次），不再重复扣减。
			report.Skipped++
			continue
		}
		balanceCents, err := ParseQuotaCents("balance", Decimal(row.Balance))
		if err != nil {
			return nil, fmt.Errorf("void row %d: %w", row.ID, err)
		}
		if _, err := tx.Exec(ctx, `
INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
VALUES ($1, $2, $3, 'usage', $4::numeric, 'correction', $5, $6, $7)
ON CONFLICT DO NOTHING`,
			row.TenantID, row.ProductCode, row.Unit,
			FormatQuotaCents(-balanceCents).String(),
			"归档作废："+reason,
			fmt.Sprintf("void:%s:%d", batch, row.ID), operator); err != nil {
			return nil, fmt.Errorf("void ledger row %d: %w", row.ID, err)
		}
		// used += balance、balance=0：保持 balance = rollover + granted - used 恒等式，
		// 同时把「这批额度已被用掉」写进台账，而不是凭空消失。
		if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET used = used + balance, balance = 0, status = 'voided', updated_at = NOW()
WHERE id = $1`, row.ID); err != nil {
			return nil, fmt.Errorf("void entitlement row %d: %w", row.ID, err)
		}
		totalCents += balanceCents
		report.Archived++
		report.Voided++
	}
	report.VoidedTotal = FormatQuotaCents(totalCents).String()

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit void transaction: %w", err)
	}
	return report, nil
}
