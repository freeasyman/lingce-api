-- 额度行新增「行级生效日」，让续费新勾选的产品只在下一期起点开始生效。
--
-- 语义：
--   · effective_from IS NULL：立即生效（全部历史行与本次新增前已存在的写入路径）；
--   · effective_from 非空：该额度行从 effective_from 当天起才参与 gate / 扣量 / 产品准入。
--
-- 只有「续费时新勾选的产品」会写 effective_from = 续费起点（下期起点）；
-- 开通、续费已有行、加产品、赠量、折算等路径保持 NULL，不改现有语义。
--
-- 过滤条件（effective_from IS NULL OR effective_from <= CURRENT_DATE）按租户查询，
-- 单租户额度行很少，已有 product_entitlements_tenant_idx (tenant_id, period_end)
-- 足以支撑 period_end 过滤，因此不为 effective_from 单独加索引。

ALTER TABLE product_entitlements
    ADD COLUMN IF NOT EXISTS effective_from DATE;

COMMENT ON COLUMN product_entitlements.effective_from IS
    '行级生效日：NULL=立即生效（历史行）；非空=从该日起才可用。仅续费新勾选产品写入下期起点。';
