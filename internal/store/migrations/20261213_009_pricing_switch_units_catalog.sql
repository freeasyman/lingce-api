-- 2027 定价切换 · 第 1 批（数据与目录层）：单位字典、按单位的价目/增量包、折扣与销售政策、折算存档。
--
-- 本迁移只做「新增 + 可回滚的元数据」：
--   1) billing_unit_dict          单位字典（新单位 + 旧单位只读标记）；
--   2) product_catalog_units      一行 = 产品 × 档位 × 价目版本 × 单位 的基础量/单价/增量包规格与包价
--                                 （解决 product_catalog.increment_price 单值无法表达「获客三包三价」）；
--   3) product_catalog 新列       gate_mode（人次型 subscription_only / 交付型 quota）与 pricing_model；
--   4) product_entitlements CHECK 白名单加 video_script（旧单位全部保留，历史行不受影响）；
--   5) billing_orders 新列        门市价 / 折扣额 / 赠量等价 / 政策号（实收与门市价分离，促销与坏账可区分）；
--   6) billing_sales_policy       销售政策登记表（折扣/赠量的政策号）；
--   7) product_entitlements_unit_switch_archive
--                                 hour→人次 等折算的逐行存档，供幂等重跑、回滚与对账（折算脚本自带事务）；
--   8) 价目种子                   price_version='2027'（门市价见《六产品定价方案-定稿v1》§3）；
--   9) 套餐下线                   D10：套餐全部取消，billing_bundles.is_active=FALSE。
--
-- 不删任何旧数据：2026 价目、hour/round/prompt/record/shot 额度行、历史订单 items 全部原样保留。

-- ---------------------------------------------------------------------------
-- 1) 单位字典
-- ---------------------------------------------------------------------------
-- unit_kind：person_time（人次，整数）/ count（张/篇/条/轮/次，整数）/ duration（小时，小数）。
-- is_legacy：旧单位只读——历史流水、旧通知函与客户总监（kehu 另案）仍会读；不允许用于新价目。
-- is_integer：人次/张/篇/条只允许整数，小时/轮/次允许小数（人次小数在 P03 缺口 #11 里被明确否掉）。
CREATE TABLE IF NOT EXISTS billing_unit_dict (
  unit_key    VARCHAR(32) PRIMARY KEY,
  label       VARCHAR(32) NOT NULL,
  unit_kind   VARCHAR(16) NOT NULL DEFAULT 'count',
  is_integer  BOOLEAN     NOT NULL DEFAULT TRUE,
  is_legacy   BOOLEAN     NOT NULL DEFAULT FALSE,
  sort_order  INTEGER     NOT NULL DEFAULT 0,
  is_active   BOOLEAN     NOT NULL DEFAULT TRUE,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
  CONSTRAINT billing_unit_dict_kind_check CHECK (unit_kind IN ('person_time', 'count', 'duration'))
);

INSERT INTO billing_unit_dict (unit_key, label, unit_kind, is_integer, is_legacy, sort_order) VALUES
  ('person',       '人次',        'person_time', TRUE,  FALSE, 10),
  ('shot',         '张图片',      'count',       TRUE,  FALSE, 20),
  ('record',       '篇文章',      'count',       TRUE,  FALSE, 30),
  ('video_script', '条视频脚本',  'count',       TRUE,  FALSE, 40),
  ('hour',         '小时',        'duration',    FALSE, TRUE,  90),
  ('round',        '轮',          'count',       TRUE,  TRUE,  91),
  ('prompt',       '题次',        'count',       TRUE,  TRUE,  92)
ON CONFLICT (unit_key) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 2) 按单位的价目表
-- ---------------------------------------------------------------------------
-- 一行 = 产品 × 档位 × 价目版本 × 单位：
--   base_quota       订阅包含的基础量（按单位）；
--   unit_price       订阅均摊单价（元/单位），用于校验「订阅价 = Σ 基础量 × 单价」与「增量包单价 ≥ 订阅单价」；
--   increment_size   增量包规格（一个包包含多少单位）；
--   increment_price  增量包价格（按单位独立定价，获客三包三价的落点）。
-- price_model：legacy（2026 及以前的单值增量价，由旧 product_catalog 反推）/
--              per_unit（2027 起按单位定价）。
CREATE TABLE IF NOT EXISTS product_catalog_units (
  id              BIGSERIAL PRIMARY KEY,
  product_code    VARCHAR(32)   NOT NULL,
  edition         VARCHAR(16)   NOT NULL,
  price_version   VARCHAR(32)   NOT NULL,
  unit            VARCHAR(32)   NOT NULL,
  price_model     VARCHAR(16)   NOT NULL DEFAULT 'legacy',
  base_quota      NUMERIC(14,2) NOT NULL DEFAULT 0,
  unit_price      NUMERIC(12,4) NOT NULL DEFAULT 0,
  increment_size  NUMERIC(14,2) NOT NULL DEFAULT 0,
  increment_price NUMERIC(12,2) NOT NULL DEFAULT 0,
  created_at      TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  updated_at      TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  CONSTRAINT product_catalog_units_edition_check CHECK (edition IN ('standard', 'light', 'trial')),
  CONSTRAINT product_catalog_units_model_check CHECK (price_model IN ('legacy', 'per_unit')),
  CONSTRAINT product_catalog_units_amount_check CHECK (base_quota >= 0 AND unit_price >= 0
                                                       AND increment_size >= 0 AND increment_price >= 0),
  CONSTRAINT product_catalog_units_identity_uq UNIQUE (product_code, edition, price_version, unit),
  CONSTRAINT product_catalog_units_version_fk
    FOREIGN KEY (product_code, edition, price_version)
    REFERENCES product_catalog (product_code, edition, price_version)
    ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS product_catalog_units_version_idx
  ON product_catalog_units (price_version, product_code, edition);

-- 把已有价目版本（2026 及以前）反推成按单位的行：单值 increment_price 摊到该产品的每个增量单位。
-- 这是「旧价目只读」的镜像，不改 product_catalog 原有 JSONB。
INSERT INTO product_catalog_units
  (product_code, edition, price_version, unit, price_model, base_quota, unit_price, increment_size, increment_price)
SELECT pc.product_code,
       pc.edition,
       pc.price_version,
       u.unit,
       'legacy',
       COALESCE((pc.quotas ->> u.unit)::numeric, 0),
       0,
       COALESCE((pc.increments ->> u.unit)::numeric, 0),
       COALESCE(pc.increment_price, 0)
FROM product_catalog pc
CROSS JOIN LATERAL (
  SELECT key AS unit FROM jsonb_each_text(COALESCE(pc.quotas, '{}'::jsonb))
  UNION
  SELECT key AS unit FROM jsonb_each_text(COALESCE(pc.increments, '{}'::jsonb))
) u
ON CONFLICT (product_code, edition, price_version, unit) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 3) 产品目录：gate 模式 + 定价模型
-- ---------------------------------------------------------------------------
-- gate_mode：subscription_only = 人次型计量（一次动作扣 1 人次）；
--            quota            = 交付型计量（按实际产出数量扣）。
-- 注意：这个字段**只决定计量方式**，不决定查不查额度——所有产品都要查额度（第四轮口径）。
-- 本文件按当时工单把听写写成 quota；20261213_010 已按第四轮口径改回 subscription_only。
-- 客户总监（kehu）本轮不动，保持 quota。
ALTER TABLE product_catalog ADD COLUMN IF NOT EXISTS gate_mode VARCHAR(32) NOT NULL DEFAULT 'quota';
ALTER TABLE product_catalog ADD COLUMN IF NOT EXISTS pricing_model VARCHAR(16) NOT NULL DEFAULT 'legacy';

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'product_catalog_gate_mode_check'
  ) THEN
    ALTER TABLE product_catalog
      ADD CONSTRAINT product_catalog_gate_mode_check CHECK (gate_mode IN ('quota', 'subscription_only'));
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'product_catalog_pricing_model_check'
  ) THEN
    ALTER TABLE product_catalog
      ADD CONSTRAINT product_catalog_pricing_model_check CHECK (pricing_model IN ('legacy', 'per_unit'));
  END IF;
END $$;

-- ---------------------------------------------------------------------------
-- 4) 额度单位白名单：加 video_script（旧单位一个都不删）
-- ---------------------------------------------------------------------------
ALTER TABLE product_entitlements DROP CONSTRAINT IF EXISTS product_entitlements_unit_check;
ALTER TABLE product_entitlements ADD CONSTRAINT product_entitlements_unit_check
  CHECK (unit IN ('hour', 'record', 'round', 'shot', 'prompt', 'person', 'video_script'));

-- ---------------------------------------------------------------------------
-- 5) 订单：门市价 / 折扣 / 赠量 / 政策号
-- ---------------------------------------------------------------------------
-- 语义（与定价文「门市价不折，促销走销售政策」一致）：
--   list_amount     门市价合计（= 价目表算出来的钱，永不因折扣变小）
--   discount_amount 折扣额（销售政策，财务口径「促销」）
--   payable_amount  应收 = list_amount - discount_amount
--   paid_amount     实收（已存在）；应收 - 实收 = 坏账
--   gift_amount     赠量按门市价折算的等价金额（不是应收，只用于区分「送的」与「折的」）
--   policy_no       销售政策号（折扣与赠量同一政策可共用一个号）
ALTER TABLE billing_orders ADD COLUMN IF NOT EXISTS list_amount NUMERIC(12,2) NOT NULL DEFAULT 0;
ALTER TABLE billing_orders ADD COLUMN IF NOT EXISTS discount_amount NUMERIC(12,2) NOT NULL DEFAULT 0;
ALTER TABLE billing_orders ADD COLUMN IF NOT EXISTS gift_amount NUMERIC(12,2) NOT NULL DEFAULT 0;
ALTER TABLE billing_orders ADD COLUMN IF NOT EXISTS policy_no VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE billing_orders ADD COLUMN IF NOT EXISTS policy_reason TEXT NOT NULL DEFAULT '';

-- 历史订单：门市价就是当时录的 total_amount（折扣字段为 0，语义不变）。
UPDATE billing_orders SET list_amount = total_amount WHERE list_amount = 0 AND total_amount <> 0;

-- 新写入的订单必须满足「应收 = 门市价 - 折扣」。
-- 用 NOT VALID 加约束：只约束新行，不因生产历史脏数据阻塞本次迁移（R06 回滚更安全）。
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'billing_orders_list_amount_check'
  ) THEN
    ALTER TABLE billing_orders
      ADD CONSTRAINT billing_orders_list_amount_check
      CHECK (list_amount >= 0 AND discount_amount >= 0 AND gift_amount >= 0
             AND discount_amount <= list_amount)
      NOT VALID;
  END IF;
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'billing_orders_payable_amount_check'
  ) THEN
    ALTER TABLE billing_orders
      ADD CONSTRAINT billing_orders_payable_amount_check
      CHECK (payable_amount = list_amount - discount_amount)
      NOT VALID;
  END IF;
END $$;

-- 兼容直接 INSERT 的旧脚本/测试：没写 list_amount 时自动等于 total_amount。
-- 应用层（开通/录单）都会显式写 list_amount；触发器只兜住「老脚本不写新列」的场景，
-- 避免 NOT VALID 的 payable 校验把历史工具链打断。
CREATE OR REPLACE FUNCTION billing_orders_fill_list_amount() RETURNS TRIGGER AS $$
BEGIN
  IF NEW.list_amount = 0 AND NEW.total_amount <> 0 THEN
    NEW.list_amount := NEW.total_amount;
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS billing_orders_fill_list_amount_trg ON billing_orders;
CREATE TRIGGER billing_orders_fill_list_amount_trg
  BEFORE INSERT OR UPDATE ON billing_orders
  FOR EACH ROW EXECUTE FUNCTION billing_orders_fill_list_amount();

-- ---------------------------------------------------------------------------
-- 6) 销售政策登记表（折扣/赠量的政策号）
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS billing_sales_policy (
  policy_no      VARCHAR(64) PRIMARY KEY,
  name           VARCHAR(128) NOT NULL,
  policy_type    VARCHAR(16)  NOT NULL DEFAULT 'discount',
  discount_mode  VARCHAR(16)  NOT NULL DEFAULT 'amount',
  discount_value NUMERIC(12,2) NOT NULL DEFAULT 0,
  valid_from     DATE         NOT NULL DEFAULT CURRENT_DATE,
  valid_to       DATE,
  approver       VARCHAR(64)  NOT NULL DEFAULT '',
  is_active      BOOLEAN      NOT NULL DEFAULT TRUE,
  note           TEXT         NOT NULL DEFAULT '',
  created_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
  updated_at     TIMESTAMPTZ  NOT NULL DEFAULT NOW(),
  CONSTRAINT billing_sales_policy_type_check CHECK (policy_type IN ('discount', 'gift', 'mixed')),
  CONSTRAINT billing_sales_policy_mode_check CHECK (discount_mode IN ('amount', 'percent')),
  CONSTRAINT billing_sales_policy_value_check CHECK (discount_value >= 0),
  CONSTRAINT billing_sales_policy_window_check CHECK (valid_to IS NULL OR valid_to >= valid_from)
);

-- 首发政策：折扣/赠量的具体金额在开通时按审批单录入，政策号本身先登记，运营可继续增补。
INSERT INTO billing_sales_policy (policy_no, name, policy_type, discount_mode, discount_value,
                                  valid_from, valid_to, approver, note)
VALUES ('POLICY-2027-LAUNCH', '2027 定价切换首发政策', 'mixed', 'amount', 0,
        DATE '2026-12-13', DATE '2027-12-31', '',
        '门市价不折；折扣与赠量按本政策号录入，金额见审批单')
ON CONFLICT (policy_no) DO NOTHING;

-- ---------------------------------------------------------------------------
-- 7) 单位切换存档（hour→人次 等折算的逐行事实，脚本幂等/回滚/对账都靠它）
-- ---------------------------------------------------------------------------
-- 一行 = 一条被折算的源额度行。source_* 是折算前的原值（供回滚原样恢复），
-- target_* 是本次折算到目标单位的数量；switch_key 是流水幂等键（含批次）。
-- 源额度行本身不删：balance 置 0、status='cleared'，granted/used 原值保留（附录 1.3 口径）。
CREATE TABLE IF NOT EXISTS product_entitlements_unit_switch_archive (
  id                BIGSERIAL PRIMARY KEY,
  batch             VARCHAR(32)   NOT NULL,
  tenant_id         BIGINT        NOT NULL,
  product_code      VARCHAR(32)   NOT NULL,
  source_unit       VARCHAR(32)   NOT NULL,
  target_unit       VARCHAR(32)   NOT NULL,
  edition           VARCHAR(16)   NOT NULL,
  quota_type        VARCHAR(16)   NOT NULL,
  source_granted    NUMERIC(14,2) NOT NULL,
  source_used       NUMERIC(14,2) NOT NULL,
  source_rollover   NUMERIC(14,2) NOT NULL,
  source_balance    NUMERIC(14,2) NOT NULL,
  source_period_end DATE          NOT NULL,
  source_status     VARCHAR(16)   NOT NULL,
  factor            NUMERIC(6,2)  NOT NULL,
  target_granted    NUMERIC(14,2) NOT NULL,
  target_rollover   NUMERIC(14,2) NOT NULL,
  target_balance    NUMERIC(14,2) NOT NULL,
  -- target_created=true 表示目标额度行是本次折算新建的（回滚时可整行删除，不留空行）。
  target_created    BOOLEAN       NOT NULL DEFAULT FALSE,
  switch_key        VARCHAR(160)  NOT NULL,
  reverted_at       TIMESTAMPTZ,
  created_at        TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  CONSTRAINT product_entitlements_unit_switch_archive_uq
    UNIQUE (batch, tenant_id, product_code, source_unit, edition, quota_type)
);
CREATE INDEX IF NOT EXISTS product_entitlements_unit_switch_archive_batch_idx
  ON product_entitlements_unit_switch_archive (batch, reverted_at);

-- ---------------------------------------------------------------------------
-- 8) 2027 价目种子（门市价：定价文 §3.1 / §3.2）
-- ---------------------------------------------------------------------------
-- 只新增版本，不改 2026 行；effective_from 固定为定价切换日，避免各环境生效时间漂移。
-- gate_mode：yingke/suifang/hegui = subscription_only；tingxie/huoke = quota。
INSERT INTO product_catalog
  (product_code, product_name, edition, price_version, annual_price, quotas, increment_price, increments,
   gate_mode, pricing_model, effective_from)
VALUES
  ('yingke',  '赢客专家', 'standard', '2027',  6000, '{"person":2000}'::jsonb,
     3200, '{"person":1000}'::jsonb, 'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('yingke',  '赢客专家', 'trial',    '2027',     0, '{"person":38}'::jsonb,
        0, '{}'::jsonb,                'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('suifang', '随访顾问', 'standard', '2027',  6000, '{"person":6000}'::jsonb,
     3600, '{"person":3000}'::jsonb, 'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('suifang', '随访顾问', 'trial',    '2027',     0, '{"person":115}'::jsonb,
        0, '{}'::jsonb,                'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('hegui',   '合规卫士', 'standard', '2027', 12000, '{"person":6000}'::jsonb,
     4000, '{"person":2000}'::jsonb, 'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('hegui',   '合规卫士', 'trial',    '2027',     0, '{"person":115}'::jsonb,
        0, '{}'::jsonb,                'subscription_only', 'per_unit', DATE '2026-12-13'),
  ('tingxie', '听写病历', 'standard', '2027', 16800, '{"person":6000}'::jsonb,
     5600, '{"person":2000}'::jsonb, 'quota', 'per_unit', DATE '2026-12-13'),
  ('tingxie', '听写病历', 'trial',    '2027',     0, '{"person":115}'::jsonb,
        0, '{}'::jsonb,                'quota', 'per_unit', DATE '2026-12-13'),
  ('huoke',   '获客先锋', 'standard', '2027', 11000,
     '{"shot":5000,"record":500,"video_script":500}'::jsonb,
     3200, '{"shot":2000,"record":100,"video_script":500}'::jsonb,
     'quota', 'per_unit', DATE '2026-12-13'),
  ('huoke',   '获客先锋', 'trial',    '2027',     0,
     '{"shot":96,"record":10,"video_script":10}'::jsonb,
        0, '{}'::jsonb,                'quota', 'per_unit', DATE '2026-12-13')
ON CONFLICT (product_code, edition, price_version) DO NOTHING;

-- 获客的三包三价：product_catalog.increment_price / increments 是单值镜像（给旧读法兜底），
-- 真正的按单位包价在 product_catalog_units 里；record/script 的包价覆盖成各自单价。
INSERT INTO product_catalog_units
  (product_code, edition, price_version, unit, price_model, base_quota, unit_price, increment_size, increment_price)
VALUES
  ('yingke',  'standard', '2027', 'person',       'per_unit', 2000,    3.0000, 1000, 3200),
  ('yingke',  'trial',    '2027', 'person',       'per_unit',   38,    3.0000,    0,    0),
  ('suifang', 'standard', '2027', 'person',       'per_unit', 6000,    1.0000, 3000, 3600),
  ('suifang', 'trial',    '2027', 'person',       'per_unit',  115,    1.0000,    0,    0),
  ('hegui',   'standard', '2027', 'person',       'per_unit', 6000,    2.0000, 2000, 4000),
  ('hegui',   'trial',    '2027', 'person',       'per_unit',  115,    2.0000,    0,    0),
  ('tingxie', 'standard', '2027', 'person',       'per_unit', 6000,    2.8000, 2000, 5600),
  ('tingxie', 'trial',    '2027', 'person',       'per_unit',  115,    2.8000,    0,    0),
  ('huoke',   'standard', '2027', 'shot',         'per_unit', 5000,    1.6000, 2000, 3200),
  ('huoke',   'standard', '2027', 'record',       'per_unit',  500,    3.0000,  100,  300),
  ('huoke',   'standard', '2027', 'video_script', 'per_unit',  500,    3.0000,  500, 1500),
  ('huoke',   'trial',    '2027', 'shot',         'per_unit',   96,    1.6000,    0,    0),
  ('huoke',   'trial',    '2027', 'record',       'per_unit',   10,    3.0000,    0,    0),
  ('huoke',   'trial',    '2027', 'video_script', 'per_unit',   10,    3.0000,    0,    0)
ON CONFLICT (product_code, edition, price_version, unit) DO NOTHING;

-- getPricing / 旧读法仍读 product_catalog.increments（{unit:size} 单值镜像）：
-- 获客 record / video_script 的包规格已在上面的 JSONB 里；包价按单位存在 product_catalog_units。
-- 把单值 increment_price 更新为「该产品所有增量单位包价的最小值」，仅作镜像兜底，
-- 真实按单位包价以 product_catalog_units 为准（GetPricing 会把两者一起返回）。
UPDATE product_catalog pc
SET increment_price = sub.min_price,
    updated_at = NOW()
FROM (
  SELECT product_code, edition, price_version, MIN(increment_price) AS min_price
  FROM product_catalog_units
  WHERE price_version = '2027' AND increment_price > 0
  GROUP BY product_code, edition, price_version
) sub
WHERE pc.product_code = sub.product_code
  AND pc.edition = sub.edition
  AND pc.price_version = sub.price_version
  AND pc.price_version = '2027';

-- ---------------------------------------------------------------------------
-- 9) 套餐全部取消（D10），入口由后续批次前端下线；这里只让接口不再返回套餐。
-- ---------------------------------------------------------------------------
UPDATE billing_bundles SET is_active = FALSE, updated_at = NOW() WHERE is_active;
