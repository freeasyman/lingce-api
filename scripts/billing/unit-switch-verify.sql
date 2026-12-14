-- 2027 定价切换 · 迁移校验（只读，可在生产直接跑）
--
-- 用法：
--   psql "$DATABASE_URL" -v batch=2027q1 -f scripts/billing/unit-switch-verify.sql
--   或：bash scripts/billing/verify-unit-switch.sh
--
-- 输出十段：
--   ① 当前单位分布（product_entitlements 按产品/单位/额度类型/状态）
--   ② 折算前后对照（按产品：源余额、目标余额、取整差额、行数）
--   ③ 源单位是否还有未清零的活跃行（折算完成后应为 0）
--   ④ 额度恒等式异常行（balance = rollover + granted − used；cleared 行按口径豁免）
--   ⑤ 客户总监（kehu）hour 行：本轮另案不动，应保持非 cleared
--   ⑥ 订单门市价/折扣/赠量/实收汇总（财务区分促销与坏账）
--   ⑦ 死额度检查（额度单位不在产品按单位价目里）
--   ⑧ 2027 价目 gate_mode 自洽
--   ⑨ 发布阻断断言：active/paused 额度行的 period_id 不得为 NULL（应返回 0 行）
--   ⑩ 发布阻断断言：受影响 (tenant, product) 的 contract.ProductActive 等价 SQL 必须为 true（应返回 0 行）
--
-- 本脚本只有 SELECT，不写任何数据；batch 变量默认 2027q1。

\set ON_ERROR_STOP on
\if :{?batch}
\else
  \set batch 2027q1
\endif

\echo '=== ① 当前单位分布（product_entitlements）==='
SELECT product_code,
       unit,
       quota_type,
       status,
       count(*)           AS rows,
       sum(granted)       AS granted,
       sum(used)          AS used,
       sum(rollover_bal)  AS rollover,
       sum(balance)       AS balance
FROM product_entitlements
GROUP BY 1, 2, 3, 4
ORDER BY 1, 2, 3, 4;

\echo '=== ② 折算前后对照（product_entitlements_unit_switch_archive）==='
SELECT product_code,
       target_unit,
       count(*)                                                          AS source_rows,
       sum(source_granted)                                               AS source_granted,
       sum(source_balance)                                               AS source_balance_before,
       sum(target_granted)                                               AS target_granted_after,
       sum(target_balance)                                               AS target_balance_after,
       sum(target_balance - source_balance * factor)                     AS rounding_delta_units,
       count(*) FILTER (WHERE reverted_at IS NULL)                       AS effective_rows,
       count(*) FILTER (WHERE reverted_at IS NOT NULL)                   AS reverted_rows
FROM product_entitlements_unit_switch_archive
WHERE batch = :'batch'
GROUP BY 1, 2
ORDER BY 1;

\echo '=== ③ 源单位剩余活跃行（折算完成后应为 0）==='
SELECT product_code, unit, count(*) AS remaining_rows, sum(balance) AS remaining_balance
FROM product_entitlements
WHERE (product_code, unit) IN (
        ('yingke', 'hour'), ('suifang', 'hour'), ('hegui', 'hour'),
        ('tingxie', 'hour'), ('tingxie', 'record'), ('tingxie', 'round'),
        ('huoke', 'hour')
      )
  AND status NOT IN ('expired', 'cleared')
  AND (granted <> 0 OR used <> 0 OR balance <> 0)
GROUP BY 1, 2
ORDER BY 1, 2;

\echo '=== ④ 恒等式异常行（cleared 行按口径豁免；应返回 0 行）==='
SELECT tenant_id, product_code, unit, status,
       granted, used, rollover_bal, balance,
       (rollover_bal + granted - used) AS expected_balance
FROM product_entitlements
WHERE status <> 'cleared'
  AND balance <> rollover_bal + granted - used
ORDER BY tenant_id, product_code, unit
LIMIT 50;

\echo '=== ⑤ 客户总监 hour（另案，应全部保持 active/paused 且有余额）==='
SELECT tenant_id, quota_type, status, granted, used, balance, period_end
FROM product_entitlements
WHERE product_code = 'kehu' AND unit = 'hour'
ORDER BY tenant_id, quota_type;

\echo '=== ⑥ 订单金额口径：门市价 / 折扣 / 赠量 / 应收 / 实收 / 坏账 ==='
SELECT order_type,
       count(*)                                            AS orders,
       sum(list_amount)                                    AS list_amount,
       sum(discount_amount)                                AS discount_amount,
       sum(gift_amount)                                    AS gift_amount,
       sum(payable_amount)                                 AS payable_amount,
       sum(paid_amount)                                    AS paid_amount,
       sum(payable_amount - paid_amount)                   AS receivable_balance,
       count(*) FILTER (WHERE policy_no <> '')             AS orders_with_policy
FROM billing_orders
WHERE created_at >= DATE '2026-12-01'
GROUP BY 1
ORDER BY 1;

\echo '=== ⑦ 死额度检查：额度行的单位不在该产品的按单位价目里（应返回 0 行）==='
-- 折算安全阀的应用层版本（unitswitch.Apply 会直接拒绝这种折算）：
-- 例如获客 2027 价目只有 shot/record/video_script，若库里出现 huoke/person 余额，
-- 这条额度没有任何产品入口能扣，等于客户付钱买到用不掉的额度。
SELECT e.tenant_id, e.product_code, e.unit, e.quota_type, e.status,
       e.granted, e.used, e.balance
FROM product_entitlements e
WHERE e.status NOT IN ('expired', 'cleared')
  AND e.balance > 0
  -- 旧单位（hour/round/prompt）按口径保留在库里、客户看不见（D11/D17），不算死额度。
  AND e.unit NOT IN ('hour', 'round', 'prompt')
  AND EXISTS (
      SELECT 1 FROM product_catalog_units u
      WHERE u.product_code = e.product_code AND u.price_model = 'per_unit'
  )
  AND NOT EXISTS (
      SELECT 1 FROM product_catalog_units u
      WHERE u.product_code = e.product_code AND u.unit = e.unit AND u.price_model = 'per_unit'
  )
ORDER BY e.tenant_id, e.product_code, e.unit
LIMIT 50;

\echo '=== ⑧ 2027 价目的 gate_mode 与动作映射是否自洽（应返回 0 行）==='
-- 计量口径只有两个值：per_action（人次型，一次动作 1 人次）/ per_output（交付型，按产出数量）。
SELECT product_code, edition, gate_mode
FROM product_catalog
WHERE price_version = '2027'
  AND edition = 'standard'
  AND (
      (product_code IN ('yingke', 'suifang', 'hegui', 'tingxie') AND gate_mode <> 'per_action')
      OR (product_code = 'huoke' AND gate_mode <> 'per_output')
  )
ORDER BY 1;

\echo '=== ⑨ 发布阻断：active/paused 额度行的 period_id 不得为 NULL（应返回 0 行）==='
-- product_entitlements.period_id 是 contract.ProductActive 的 JOIN 键
-- （internal/contract/contract.go: `JOIN subscription_periods p ON p.id = e.period_id`）。
-- 折算（cmd/billing-unit-switch）新建的人次行如果没写 period_id，JOIN 不上 → 产品被判
-- 「未开通」→ 门户 token 访问产品 API 一律 403。折算工具已改为「继承源行 / 租户当前有效
-- 合同行，都没有就整批拒绝」，本断言用于确认迁移后没有遗留 NULL 行。
SELECT tenant_id, product_code, unit, edition, quota_type, status,
       granted, used, rollover_bal, balance, period_end
FROM product_entitlements
WHERE status IN ('active', 'paused')
  AND period_id IS NULL
ORDER BY tenant_id, product_code, unit, edition, quota_type
LIMIT 50;

\echo '=== ⑩ 发布阻断：受影响 (tenant, product) 的 contract.ProductActive 必须为 true（应返回 0 行）==='
-- 等价于 internal/contract/contract.go ProductActive 的 SQL：
--   e.status='active' OR (e.status='paused' AND e.granted>0)
--   AND p.status='active' AND p.started_on <= 今天 <= p.expired_on
-- 「受影响」= 本批存档行对应的目标额度行仍参与准入判定（active，或 paused 且有发放）。
WITH affected AS (
    SELECT DISTINCT a.tenant_id, a.product_code
    FROM product_entitlements_unit_switch_archive a
    JOIN product_entitlements e
      ON e.tenant_id = a.tenant_id
     AND e.product_code = a.product_code
     AND e.unit = a.target_unit
     AND e.edition = a.edition
     AND e.quota_type = a.quota_type
    WHERE a.batch = :'batch'
      AND a.reverted_at IS NULL
      AND (e.status = 'active' OR (e.status = 'paused' AND e.granted > 0))
),
gated AS (
    SELECT a.tenant_id, a.product_code,
           EXISTS (
               SELECT 1
               FROM product_entitlements e
               JOIN subscription_periods p ON p.id = e.period_id
               WHERE e.tenant_id = a.tenant_id
                 AND e.product_code = a.product_code
                 AND (e.status = 'active' OR (e.status = 'paused' AND e.granted > 0))
                 AND p.status = 'active'
                 AND p.started_on <= CURRENT_DATE
                 AND p.expired_on >= CURRENT_DATE
           ) AS product_active
    FROM affected a
)
SELECT tenant_id, product_code
FROM gated
WHERE NOT product_active
ORDER BY tenant_id, product_code
LIMIT 50;
