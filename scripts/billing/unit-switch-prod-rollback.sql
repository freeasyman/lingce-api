-- 生产折算回滚（一次性脚本，人工执行）
--
-- 背景：生产迁移不提供程序化回滚（billing-unit-switch -mode rollback 在 env=prod 直接拒绝）。
-- 折算前的原值已逐行存档在 product_entitlements_unit_switch_archive（这就是「备份表」），
-- 需要回滚时由 DBA 按本脚本执行，并在每一步之间人工核对。
--
-- 用法：
--   psql "$PROD_DSN" -v batch='2027q1' -v operator='dba:release-window' \
--        -f scripts/billing/unit-switch-prod-rollback.sql
--
-- 执行前必须做（只读）：
--   1) bash scripts/billing/verify-unit-switch.sh            -- 复核折算结果
--   2) SELECT * FROM product_entitlements_archive_guard ...   -- 或直接看下面的「步骤 0」
--   3) 确认回滚窗口内没有新业务写目标额度（加量/赠送/续费/扣量）
--
-- 脚本行为（整段一个事务，任何一步抛错都会整体回滚）：
--   步骤 0  守卫：目标额度被消耗过 / 目标行被后续业务改过 → 直接 RAISE EXCEPTION，什么都不做
--   步骤 1  逐行反向流水：usage -target_granted（switchr: 键）、grant source_balance
--   步骤 2  恢复源额度行为折算前原值（granted/used/rollover/balance/period_end/status）
--   步骤 3  撤销目标额度：本次新建的目标行整行删除；合并进已有行的按存档回减
--   步骤 4  存档打 reverted_at
--
-- 幂等：已打 reverted_at 的行不再处理；重复执行等于空操作。

\set ON_ERROR_STOP on

BEGIN;

-- psql 变量在 dollar-quoted 的 DO 块里不会被替换，先写进会话配置供守卫读取。
SELECT set_config('unit_switch.batch', :'batch', true),
       set_config('unit_switch.operator', :'operator', true);

-- ---------------------------------------------------------------------------
-- 步骤 0 · 守卫（不满足就中止，绝不半途改数据）
-- ---------------------------------------------------------------------------
DO $$
DECLARE
  batch_id   text := current_setting('unit_switch.batch');
  missing    integer;
  consumed   integer;
  drifted    integer;
BEGIN
  SELECT count(*) INTO missing
  FROM product_entitlements_unit_switch_archive
  WHERE batch = batch_id AND reverted_at IS NULL;
  IF missing = 0 THEN
    RAISE NOTICE '批次 % 没有待回滚的存档行（可能已回滚），脚本退出', batch_id;
    RETURN;
  END IF;

  -- 目标额度被消耗：当前余额 < 本批次写入的余额合计
  SELECT count(*) INTO consumed
  FROM (
    SELECT a.tenant_id, a.product_code, a.target_unit, a.edition, a.quota_type,
           sum(a.target_balance) AS expected_balance
    FROM product_entitlements_unit_switch_archive a
    WHERE a.batch = batch_id AND a.reverted_at IS NULL
    GROUP BY 1, 2, 3, 4, 5
  ) g
  JOIN product_entitlements e
    ON e.tenant_id = g.tenant_id AND e.product_code = g.product_code
   AND e.unit = g.target_unit AND e.edition = g.edition AND e.quota_type = g.quota_type
  WHERE e.balance < g.expected_balance;
  IF consumed > 0 THEN
    RAISE EXCEPTION '拒绝回滚：目标额度已被消耗（% 组），原样回滚会凭空多出额度', consumed;
  END IF;

  -- 目标行被后续业务改过：只对「本次新建」的组做精确比较
  SELECT count(*) INTO drifted
  FROM (
    SELECT a.tenant_id, a.product_code, a.target_unit, a.edition, a.quota_type,
           sum(a.target_granted)  AS expected_granted,
           sum(a.target_rollover) AS expected_rollover,
           sum(a.target_balance)  AS expected_balance
    FROM product_entitlements_unit_switch_archive a
    WHERE a.batch = batch_id AND a.reverted_at IS NULL
    GROUP BY 1, 2, 3, 4, 5
    HAVING bool_and(a.target_created)
  ) g
  LEFT JOIN product_entitlements e
    ON e.tenant_id = g.tenant_id AND e.product_code = g.product_code
   AND e.unit = g.target_unit AND e.edition = g.edition AND e.quota_type = g.quota_type
  WHERE e.id IS NULL
     OR e.granted <> g.expected_granted
     OR e.rollover_bal <> g.expected_rollover
     OR e.balance <> g.expected_balance;
  IF drifted > 0 THEN
    RAISE EXCEPTION '拒绝回滚：目标额度行在折算后被别的业务改过（% 组），人工核对后再处理', drifted;
  END IF;
END $$;

-- ---------------------------------------------------------------------------
-- 步骤 1 · 反向流水（幂等键 switchr:<batch>:...）
-- ---------------------------------------------------------------------------
INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
SELECT a.tenant_id, a.product_code, a.target_unit, 'usage',
       -a.target_granted, 'correction',
       '单位切换回滚：人次→小时（撤销 switch 批次 ' || :'batch' || '）',
       'switchr:' || :'batch' || ':' || a.tenant_id || ':' || a.product_code || ':' ||
       a.source_unit || ':' || a.edition || ':' || a.quota_type || ':usage',
       :'operator'
FROM product_entitlements_unit_switch_archive a
WHERE a.batch = :'batch' AND a.reverted_at IS NULL
ON CONFLICT DO NOTHING;

INSERT INTO entitlement_ledger
    (tenant_id, product_code, unit, type, amount, source, reason, idempotency_key, operator)
SELECT a.tenant_id, a.product_code, a.source_unit, 'grant',
       a.source_balance, 'correction',
       '单位切换回滚：人次→小时（撤销 switch 批次 ' || :'batch' || '）',
       'switchr:' || :'batch' || ':' || a.tenant_id || ':' || a.product_code || ':' ||
       a.source_unit || ':' || a.edition || ':' || a.quota_type || ':grant',
       :'operator'
FROM product_entitlements_unit_switch_archive a
WHERE a.batch = :'batch' AND a.reverted_at IS NULL
ON CONFLICT DO NOTHING;

-- ---------------------------------------------------------------------------
-- 步骤 2 · 恢复源额度行原值
-- ---------------------------------------------------------------------------
UPDATE product_entitlements e
SET granted = a.source_granted,
    used = a.source_used,
    rollover_bal = a.source_rollover,
    balance = a.source_balance,
    period_end = a.source_period_end,
    status = a.source_status,
    updated_at = NOW()
FROM product_entitlements_unit_switch_archive a
WHERE a.batch = :'batch' AND a.reverted_at IS NULL
  AND e.tenant_id = a.tenant_id AND e.product_code = a.product_code
  AND e.unit = a.source_unit AND e.edition = a.edition AND e.quota_type = a.quota_type;

-- ---------------------------------------------------------------------------
-- 步骤 3 · 撤销目标额度
--      3a. 本次新建（组内全部 target_created）→ 整行删除
--      3b. 合并进已有行 → 按存档回减
-- ---------------------------------------------------------------------------
DELETE FROM product_entitlements e
USING (
  SELECT a.tenant_id, a.product_code, a.target_unit, a.edition, a.quota_type
  FROM product_entitlements_unit_switch_archive a
  WHERE a.batch = :'batch' AND a.reverted_at IS NULL
  GROUP BY 1, 2, 3, 4, 5
  HAVING bool_and(a.target_created)
) g
WHERE e.tenant_id = g.tenant_id AND e.product_code = g.product_code
  AND e.unit = g.target_unit AND e.edition = g.edition AND e.quota_type = g.quota_type;

UPDATE product_entitlements e
SET granted = e.granted - g.target_granted,
    rollover_bal = e.rollover_bal - g.target_rollover,
    balance = e.balance - g.target_balance,
    used = (e.granted - g.target_granted) + (e.rollover_bal - g.target_rollover)
           - (e.balance - g.target_balance),
    updated_at = NOW()
FROM (
  SELECT a.tenant_id, a.product_code, a.target_unit, a.edition, a.quota_type,
         sum(a.target_granted) AS target_granted,
         sum(a.target_rollover) AS target_rollover,
         sum(a.target_balance) AS target_balance
  FROM product_entitlements_unit_switch_archive a
  WHERE a.batch = :'batch' AND a.reverted_at IS NULL
  GROUP BY 1, 2, 3, 4, 5
  HAVING NOT bool_and(a.target_created)
) g
WHERE e.tenant_id = g.tenant_id AND e.product_code = g.product_code
  AND e.unit = g.target_unit AND e.edition = g.edition AND e.quota_type = g.quota_type;

-- ---------------------------------------------------------------------------
-- 步骤 4 · 存档打标
-- ---------------------------------------------------------------------------
UPDATE product_entitlements_unit_switch_archive
SET reverted_at = NOW()
WHERE batch = :'batch' AND reverted_at IS NULL;

COMMIT;

-- 回滚后请再跑一次 bash scripts/billing/verify-unit-switch.sh，
-- 确认：源单位额度已恢复、目标单位没有残留、恒等式异常 0 行。
