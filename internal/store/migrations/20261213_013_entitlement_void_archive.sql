-- 2027 定价切换 · 第 2 批（归档作废）：额度行的「归档作废」能力。
--
-- 用途（死额度处置 A 方案）：折算过后发现某个产品的旧额度无法被任何新单位承接
-- （例：获客旧 hour 折成了 person，但获客新价目只有 shot/record/video_script），
-- 这批额度不能折成任何获客单位，也不能继续挂在余额里。处置方式：
--   1) 把该行的原值（granted/used/rollover/balance/period_end/status）整行存档；
--   2) 标记作废原因与批次；
--   3) 余额清零、status='voided'，并写一条 usage 流水留痕（保持 balance = granted - used）；
--   4) 客户按新订阅重新开通。
--
-- 归档表只增不改：作废是终态，不提供程序化回滚（生产若需纠正，走一次性脚本 + 人工确认）。

-- product_entitlements.status 增加 voided（作废）：它不参与任何可用额度计算。
ALTER TABLE product_entitlements DROP CONSTRAINT IF EXISTS product_entitlements_status_check;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'product_entitlements_status_check'
  ) THEN
    ALTER TABLE product_entitlements
      ADD CONSTRAINT product_entitlements_status_check
      CHECK (status IN ('active', 'paused', 'expired', 'cleared', 'voided'));
  END IF;
END $$;

CREATE TABLE IF NOT EXISTS product_entitlements_archive (
  id            BIGSERIAL PRIMARY KEY,
  -- batch 是作废批次（与折算批次区分，便于对账与审计）
  batch         VARCHAR(32)   NOT NULL,
  -- source_row_id 是 product_entitlements.id；同一条额度行只允许归档一次
  source_row_id BIGINT        NOT NULL,
  tenant_id     BIGINT        NOT NULL,
  product_code  VARCHAR(32)   NOT NULL,
  unit          VARCHAR(32)   NOT NULL,
  edition       VARCHAR(16)   NOT NULL,
  quota_type    VARCHAR(16)   NOT NULL,
  granted       NUMERIC(14,2) NOT NULL,
  used          NUMERIC(14,2) NOT NULL,
  rollover_bal  NUMERIC(14,2) NOT NULL,
  balance       NUMERIC(14,2) NOT NULL,
  period_end    DATE          NOT NULL,
  status        VARCHAR(16)   NOT NULL,
  -- void_reason 是给运营/财务看的作废原因（必填，不能只写「清理」）
  void_reason   TEXT          NOT NULL,
  operator      VARCHAR(64)   NOT NULL,
  voided_at     TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  CONSTRAINT product_entitlements_archive_row_uq UNIQUE (source_row_id)
);

CREATE INDEX IF NOT EXISTS product_entitlements_archive_batch_idx
  ON product_entitlements_archive (batch, voided_at);
CREATE INDEX IF NOT EXISTS product_entitlements_archive_tenant_idx
  ON product_entitlements_archive (tenant_id, product_code, unit);
