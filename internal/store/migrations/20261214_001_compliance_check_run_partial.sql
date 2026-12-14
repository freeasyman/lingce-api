-- 合规卫士沟通检查：支持“部分丢弃”降级落库。
--
-- 背景：模型输出中单条 finding 校验失败（如引用被「……」压缩）时，旧逻辑把
-- 整次 run 打成 failed、finding_count=0，其余合格的 findings 全部丢失。
-- 本次改为单条丢弃：合格 findings 照常入库，丢弃明细记录在 run 上，
-- status 新增 'partial'，通过 degraded 标记让前端提示“部分结果被丢弃”。
--
-- 幂等：列用 IF NOT EXISTS；status 约束先 DROP 再 ADD 新定义。
--
-- 署名：DeepSeek Harness Agent
-- 时间：2026-12-14

BEGIN;

ALTER TABLE compliance_check_runs
  ADD COLUMN IF NOT EXISTS discarded_count integer NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS discarded_reasons text NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS degraded boolean NOT NULL DEFAULT false;

-- 放宽 status CHECK：加入 'partial'（先 DROP 再 ADD，保证重复执行安全）。
ALTER TABLE compliance_check_runs DROP CONSTRAINT IF EXISTS compliance_check_runs_status_check;
ALTER TABLE compliance_check_runs ADD CONSTRAINT compliance_check_runs_status_check
  CHECK (status IN ('processing', 'completed', 'failed', 'partial'));

COMMIT;
