package billing

// 额度归属合同行（product_entitlements.period_id）的事务内辅助。
//
// 背景：contract.ProductActive 用 `JOIN subscription_periods p ON p.id = e.period_id`
// 判断产品是否开通（见 internal/contract/contract.go）。一笔额度行只要是
// active/paused 且 period_id 为 NULL（或指向非 active、不覆盖今天的合同行），
// 产品就会被判「未开通」，门户 token 调产品 API 全部 403。
//
// 订单开通（mode=grant）与续费（mode=renew）走的是旧 billing 链路：只写
// tenant_subscriptions + product_entitlements，最早没有创建/复用 subscription_periods
// 行，于是新增额度行的 period_id 永远是 NULL。本文件把「同一事务内拿到可承载额度的
// 合同行 id」这件事收敛成两个函数，供 order_store.go / renew_store.go 在写额度前调用。
//
// 前置条件：调用方必须已经持有 tenants 行锁（lockTenantRow），与开通/续费/到期清理
// 共用同一把锁，保证同一租户不会并发创建两条 active 合同行。

import (
	"context"
	"errors"
	"fmt"

	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/jackc/pgx/v5"
)

// selectActiveEntitlementPeriodForUpdateSQL 锁住租户当前 active 合同行（有则复用）。
const selectActiveEntitlementPeriodForUpdateSQL = `
SELECT id
FROM subscription_periods
WHERE tenant_id = $1
  AND status = 'active'
ORDER BY id DESC
LIMIT 1
FOR UPDATE`

// selectExpiredEntitlementPeriodForUpdateSQL 续费时没有 active 合同行的兜底：
// 取最近一条 expired 的正式/试用合同行复用它（把日期顺延后重新置为 active）。
// terminated 不复活：终止是运营的明确动作，续费应按新购处理（新建一条）。
const selectExpiredEntitlementPeriodForUpdateSQL = `
SELECT id
FROM subscription_periods
WHERE tenant_id = $1
  AND status = 'expired'
  AND contract_type IN ('formal', 'trial')
ORDER BY expired_on DESC NULLS LAST, id DESC
LIMIT 1
FOR UPDATE`

// extendGrantPeriodSQL 开通（grant）复用合同行时只做「单调延长」：
// 开始日取更早、到期日取更晚，不缩短运营已经手工延长的服务期。
const extendGrantPeriodSQL = `
UPDATE subscription_periods
SET started_on = LEAST(started_on, $2::date),
    expired_on = GREATEST(expired_on, $3::date),
    updated_at = NOW()
WHERE id = $1
RETURNING id`

// renewPeriodDatesSQL 续费复用合同行时按本次续费算出的服务期写回，
// 同时恢复 status='active'（到期任务可能已经把它标成 expired）。
const renewPeriodDatesSQL = `
UPDATE subscription_periods
SET started_on = COALESCE($2::date, started_on),
    expired_on = $3::date,
    status = 'active',
    updated_at = NOW()
WHERE id = $1
RETURNING id`

// insertEntitlementPeriodSQL 租户没有任何可复用合同行时新建一条 active 行。
//
// started_on 在 subscription_periods 是 NOT NULL，而历史 tenant_subscriptions 可能只回填了
// expired_on（billing 侧的 planRenewal 也允许缺 started_on）。缺开始日时按「到期日往前
// 12 个月 + 1 天」回推，并夹到今天之前，保证 window_check（expired_on >= started_on）
// 与「覆盖今天则 ProductActive=true」都成立。
const insertEntitlementPeriodSQL = `
INSERT INTO subscription_periods (tenant_id, started_on, expired_on, status, source, contract_type)
VALUES ($1,
        COALESCE($2::date, LEAST(($3::date - INTERVAL '12 months' + INTERVAL '1 day')::date, CURRENT_DATE)),
        $3::date, 'active', $4, $5)
RETURNING id`

// ensureGrantPeriodTx 返回订单开通发额度要挂的合同行 id。
//
//   - 租户已有 active 合同行：复用它，并把服务期单调延长到本次 billing 服务期；
//   - 没有：按本次 billing 服务期新建一条 active 合同行。
//
// 返回的 id 必须写进同一事务内 product_entitlements.period_id。
func ensureGrantPeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, period ServicePeriod,
	source, contractType string) (int64, error) {
	startedOn, expiredOn, err := entitlementPeriodDates(period)
	if err != nil {
		return 0, err
	}

	var periodID int64
	err = tx.QueryRow(ctx, selectActiveEntitlementPeriodForUpdateSQL, tenantID).Scan(&periodID)
	switch {
	case err == nil:
		if err := tx.QueryRow(ctx, extendGrantPeriodSQL, periodID, startedOn, expiredOn).Scan(&periodID); err != nil {
			return 0, fmt.Errorf("extend active subscription period %d: %w", periodID, err)
		}
		return periodID, nil
	case !isNoRows(err):
		return 0, fmt.Errorf("lock active subscription period: %w", err)
	}

	if err := tx.QueryRow(ctx, insertEntitlementPeriodSQL,
		tenantID, startedOn, expiredOn, source, contractType).Scan(&periodID); err != nil {
		return 0, fmt.Errorf("create subscription period: %w", err)
	}
	return periodID, nil
}

// ensureRenewalPeriodTx 返回续费后额度要挂的合同行 id。
//
//   - 有 active 合同行：复用并把日期顺延成本次续费的服务期；
//   - 只有 expired 的正式/试用合同行：复用它、顺延日期并恢复 active；
//   - 都没有：按本次续费服务期新建一条 active 合同行。
//
// 返回的 id 必须写进同一事务内 product_entitlements.period_id，
// 并在提交前对租户内 period_id 仍为 NULL 的行做一次 attach（见 AttachEntitlementsTx）。
func ensureRenewalPeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64, period ServicePeriod,
	source, contractType string) (int64, error) {
	startedOn, expiredOn, err := entitlementPeriodDates(period)
	if err != nil {
		return 0, err
	}

	var periodID int64
	err = tx.QueryRow(ctx, selectActiveEntitlementPeriodForUpdateSQL, tenantID).Scan(&periodID)
	if isNoRows(err) {
		err = tx.QueryRow(ctx, selectExpiredEntitlementPeriodForUpdateSQL, tenantID).Scan(&periodID)
	}
	switch {
	case err == nil:
		if err := tx.QueryRow(ctx, renewPeriodDatesSQL, periodID, startedOn, expiredOn).Scan(&periodID); err != nil {
			return 0, fmt.Errorf("renew subscription period %d: %w", periodID, err)
		}
		return periodID, nil
	case !isNoRows(err):
		return 0, fmt.Errorf("lock subscription period for renewal: %w", err)
	}

	if err := tx.QueryRow(ctx, insertEntitlementPeriodSQL,
		tenantID, startedOn, expiredOn, source, contractType).Scan(&periodID); err != nil {
		return 0, fmt.Errorf("create subscription period for renewal: %w", err)
	}
	return periodID, nil
}

// entitlementPeriodDates 取出写合同行要用的开始/到期日文本；到期日必须有值。
// 开始日缺失时返回 nil，由 SQL 的 COALESCE/LEAST 保留历史值或按到期日兜底。
func entitlementPeriodDates(period ServicePeriod) (any, string, error) {
	var startedOn any
	if period.StartedOn != nil && serviceDateText(period.StartedOn) != "" {
		startedOn = serviceDateText(period.StartedOn)
	}
	expiredOn := serviceDateText(period.ExpiredOn)
	if expiredOn == "" {
		return nil, "", fmt.Errorf("entitlement period has an empty expired_on")
	}
	return startedOn, expiredOn, nil
}

// isNoRows 判断查询是否没有命中行（合同行不存在是正常分支，不当作错误）。
func isNoRows(err error) bool {
	return errors.Is(err, pgx.ErrNoRows)
}

// attachTenantEntitlementsToActivePeriodTx 把租户内 period_id 仍为 NULL 的额度行
// 挂到租户当前 active 合同行上（只填空值，不动运营手工归属）。
//
// 用于「先写额度行、调用方还没拿到 period id」的旧调用点：这些调用点要么随后显式
// AttachEntitlementsTx，要么走本函数兜底。找不到 active 合同行时什么也不做
// （老租户本来就没有合同行，准入判定回退旧表口径）。
func attachTenantEntitlementsToActivePeriodTx(ctx context.Context, tx pgx.Tx, tenantID int64) error {
	var periodID int64
	err := tx.QueryRow(ctx, selectActiveEntitlementPeriodForUpdateSQL, tenantID).Scan(&periodID)
	if isNoRows(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("query active subscription period for attach: %w", err)
	}
	if _, err := tx.Exec(ctx, `
UPDATE product_entitlements
SET period_id = $2, updated_at = NOW()
WHERE tenant_id = $1 AND period_id IS NULL`, tenantID, periodID); err != nil {
		return fmt.Errorf("attach entitlements to active period %d: %w", periodID, err)
	}
	return nil
}

// contractTypeForGrants 决定新建合同行的类型：只有试用额度是 trial，否则 formal。
// 复用已有合同行时由 ensureGrantPeriodTx / ensureRenewalPeriodTx 保留原类型，不在这里改。
func contractTypeForGrants(grants []GrantLine) (source, contractType string) {
	hasGrant := false
	allTrial := true
	for _, grant := range grants {
		hasGrant = true
		if normalizeEnum(grant.QuotaType) != QuotaTypeTrial {
			allTrial = false
		}
	}
	if hasGrant && allTrial {
		return PeriodSourceTrial, string(contract.Trial)
	}
	return PeriodSourceActivation, string(contract.Formal)
}
