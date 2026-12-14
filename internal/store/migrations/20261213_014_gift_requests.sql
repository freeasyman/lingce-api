-- 2027 定价切换 · 第 2 批：赠量审批流（提交 → 审批 → 发放）。
--
-- 赠量不再允许「直接挂包」：每一笔都必须有一张单据，记录申请人、对象机构、产品、
-- 单位、数量、理由，再经另一个运营账号审批，最后发放（发放 = 建赠送订单 + 加额度 + 写流水，
-- 与订单同事务）。
--
-- 状态机（只向前）：
--   pending ──approve──▶ approved ──grant──▶ granted
--      └──────reject────▶ rejected
--
-- 数量在提交时按「包数 × 包规格」固化，审批人看到的就是最终发放的数量；
-- 价目在审批期间调整也不会改变已提交单据的数量口径。

CREATE TABLE IF NOT EXISTS billing_gift_requests (
  id              BIGSERIAL PRIMARY KEY,
  request_no      VARCHAR(40)   NOT NULL,
  tenant_id       BIGINT        NOT NULL,
  product_code    VARCHAR(32)   NOT NULL,
  unit            VARCHAR(32)   NOT NULL,
  -- packs 是「几个增量包」；quantity 是换算后的具体单位数量（审批人看这个）
  packs           INTEGER       NOT NULL,
  quantity        NUMERIC(14,2) NOT NULL,
  reason          TEXT          NOT NULL,
  status          VARCHAR(16)   NOT NULL DEFAULT 'pending',
  applicant_id    BIGINT        NOT NULL DEFAULT 0,
  applicant       VARCHAR(64)   NOT NULL DEFAULT '',
  approver_id     BIGINT        NOT NULL DEFAULT 0,
  approver        VARCHAR(64)   NOT NULL DEFAULT '',
  approved_at     TIMESTAMPTZ,
  reject_reason   TEXT          NOT NULL DEFAULT '',
  granted_at      TIMESTAMPTZ,
  grant_order_id  BIGINT,
  created_at      TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  updated_at      TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
  CONSTRAINT billing_gift_requests_no_uq UNIQUE (request_no),
  CONSTRAINT billing_gift_requests_status_check
    CHECK (status IN ('pending', 'approved', 'rejected', 'granted')),
  CONSTRAINT billing_gift_requests_amount_check
    CHECK (tenant_id > 0 AND packs >= 1 AND quantity > 0),
  CONSTRAINT billing_gift_requests_applicant_check
    CHECK (status = 'pending' OR applicant_id > 0)
);

CREATE INDEX IF NOT EXISTS billing_gift_requests_status_idx
  ON billing_gift_requests (status, created_at DESC);
CREATE INDEX IF NOT EXISTS billing_gift_requests_tenant_idx
  ON billing_gift_requests (tenant_id, created_at DESC);

-- 审批人不能是申请人：数据库层也挡一次（应用层已挡，双保险；历史数据不追溯）。
DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'billing_gift_requests_approver_check'
  ) THEN
    ALTER TABLE billing_gift_requests
      ADD CONSTRAINT billing_gift_requests_approver_check
      CHECK (approver_id = 0 OR approver_id <> applicant_id);
  END IF;
END $$;
