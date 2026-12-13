-- 2027 定价切换 · 赠量单据金额（D-7）：赠量的标的是增量包，按「增量包定价（包价）」记账。
--
-- 单据金额 = Σ(包数 × 包价)，在提交单据时固化：审批人看到的就是最终入账的等价金额，
-- 价目在审批期间调整也不改变已提交单据的金额口径（与数量的固化规则一致）。
-- 发放时赠送订单的 gift_amount 直接取单据金额，报表读订单四行——
-- 单据 / 发放 / 报表三处金额一致（新客包 Σ 包价 = 14,200 口径，而非按单位价折算的 13,800）。
--
-- 幂等：重复执行不改变结果。

ALTER TABLE billing_gift_requests ADD COLUMN IF NOT EXISTS amount NUMERIC(12,2) NOT NULL DEFAULT 0;

-- 历史已发放单据回填：以发放时的赠送订单 gift_amount（当时的包价合计）为准。
-- 未发放的历史单据没有可考的发放金额，保持 0（新提交的单据都会写入金额）。
UPDATE billing_gift_requests r
SET amount = o.gift_amount
FROM billing_orders o
WHERE o.id = r.grant_order_id
  AND r.amount = 0
  AND o.gift_amount > 0;

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'billing_gift_requests_amount_check'
  ) THEN
    ALTER TABLE billing_gift_requests
      ADD CONSTRAINT billing_gift_requests_amount_check CHECK (amount >= 0);
  END IF;
END $$;
