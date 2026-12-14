-- 生产死额度归档作废（一次性脚本，人工执行）
--
-- 背景：生产不提供程序化归档作废（billing-entitlement-void -mode apply 在 env=prod 直接拒绝）。
-- 需要作废时由 DBA 按本脚本执行，接口径与 dev 的 Go 实现完全一致：
--   1) 逐行存档到 product_entitlements_archive；
--   2) 写一条 usage 流水（void:<batch>:<row_id>）；
--   3) used += balance、balance = 0、status='voided'。
--
-- 用法：
--   psql "$PROD_DSN" -v batch='deadquota-2027q1' \
--        -v reason='获客旧 hour 折算产生的死额度，按 A 方案归档作废，客户按新订阅重开' \
--        -v operator='dba:release-window' -v product='huoke' -v unit='person' \
--        -f scripts/billing/entitlement-void-prod.sql
--
-- 执行前必须做（只读）：
--   1) 用 scripts/billing/unit-switch-verify.sql 的第 ⑦ 段确认死额度行清单与金额；
--   2) 与商务确认这批客户按新订阅重新开通（作废是终态，不提供程序化回滚）；
--   3) 确认清单里每一行都属于「按单位价目里没有这个单位」的死额度。
--
-- 幂等：archive.source_row_id 唯一 + 流水幂等键唯一，重复执行等于空操作。

\set ON_ERROR_STOP on

BEGIN;

-- psql 变量在 dollar-quoted 的 DO 块里不会被替换，先写进会话配置供守卫读取。
SELECT set_config('billing_void.batch', :'batch', true),
       set_config('billing_void.reason', :'reason', true),
       set_config('billing_void.operator', :'operator', true),
       set_config('billing_void.product', :'product', true),
       set_config('billing_void.unit', :'unit', true);

DO $$
DECLARE
  v_batch   text := current_setting('billing_void.batch');
  v_reason  text := current_setting('billing_void.reason');
  v_product text := current_setting('billing_void.product');
  v_unit    text := current_setting('billing_void.unit');
  matched   integer;
  row_count integer;
BEGIN
  IF coalesce(trim(v_reason), '') = '' THEN
    RAISE EXCEPTION '必须给 -v reason（作废原因要写进归档表）';
  END IF;

  SELECT count(*) INTO matched
  FROM product_entitlements e
  WHERE e.status NOT IN ('expired', 'cleared', 'voided')
    AND e.balance > 0
    AND e.unit NOT IN ('hour', 'round', 'prompt')
    AND (v_product = '' OR e.product_code = v_product)
    AND (v_unit = '' OR e.unit = v_unit)
    AND EXISTS (SELECT 1 FROM product_catalog_units u
                WHERE u.product_code = e.product_code AND u.price_model = 'per_unit')
    AND NOT EXISTS (SELECT 1 FROM product_catalog_units u
                    WHERE u.product_code = e.product_code AND u.unit = e.unit
                      AND u.price_model = 'per_unit');
  IF matched = 0 THEN
    RAISE NOTICE '批次 % 没有匹配的死额度行，脚本退出', v_batch;
    RETURN;
  END IF;
  RAISE NOTICE '批次 % 将作废 % 行死额度', v_batch, matched;
END $$;

-- 步骤 1 · 逐行存档（归档前原值）
INSERT INTO product_entitlements_archive
    (batch, source_row_id, tenant_id, product_code, unit, edition, quota_type,
     granted, used, rollover_bal, balance, period_end, status, void_reason, operator)
SELECT :'batch', e.id, e.tenant_id, e.product_code, e.unit, e.edition, e.quota_type,
       e.granted, e.used, e.rollover_bal, e.balance, e.period_end, e.status,
       :'reason', :'operator'
FROM product_entitlements e
WHERE e.status NOT IN ('expired', 'cleared', 'voided')
  AND e.balance > 0
  AND e.unit NOT IN ('hour', 'round', 'prompt')
  AND (:'product' = '' OR e.product_code = :'product')
  AND (:'unit' = '' OR e.unit = :'unit')
  AND EXISTS (SELECT 1 FROM product_catalog_units u
              WHERE u.product_code = e.product_code AND u.price_model = 'per_unit')
  AND NOT EXISTS (SELECT 1 FROM product_catalog_units u
                  WHERE u.product_code = e.product_code AND u.unit = e.unit
                    AND u.price_model = 'per_unit')
ON CONFLICT (source_row_id) DO NOTHING;

-- 步骤 2 · 写 usage 流水留痕（幂等键含批次与行 id）
INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
SELECT e.tenant_id, e.product_code, e.unit, 'usage', -e.balance, 'correction',
       '归档作废：' || :'reason',
       'void:' || :'batch' || ':' || e.id, :'operator'
FROM product_entitlements e
JOIN product_entitlements_archive a ON a.source_row_id = e.id AND a.batch = :'batch'
WHERE e.status NOT IN ('expired', 'cleared', 'voided')
ON CONFLICT DO NOTHING;

-- 步骤 3 · 清零并标记作废（保持 balance = rollover + granted - used）
UPDATE product_entitlements e
SET used = e.used + e.balance,
    balance = 0,
    status = 'voided',
    updated_at = NOW()
FROM product_entitlements_archive a
WHERE a.source_row_id = e.id
  AND a.batch = :'batch'
  AND e.status NOT IN ('expired', 'cleared', 'voided');

COMMIT;

-- 执行后核对：
--   SELECT count(*), coalesce(sum(balance), 0) FROM product_entitlements
--   WHERE status = 'voided';                          -- 余额必须为 0
--   SELECT count(*), sum(balance) FROM product_entitlements_archive WHERE batch = '<batch>';
--   SELECT count(*), sum(amount) FROM entitlement_ledger
--   WHERE idempotency_key LIKE 'void:<batch>:%';      -- 应为负的合计
