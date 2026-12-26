-- 实时接诊单会话锁与失联收尾。
--
-- 1. 实时接诊在 encounters 上记录最近一次活动时间（音频/心跳/转写纠错），
--    以及结束原因，供“同医生只能有一个进行中实时接诊”的门禁和失联清理判断。
-- 2. encounters 增加 interrupted 状态；正常结束为 completed，异常关闭/失联为
--    interrupted。history 中历史上 ended_at IS NULL 的实时接诊会由清理任务按
--    “最后活动时间”或“最大时长”收敛，不会在上线后把医生锁死。
-- 3. 部分索引只覆盖实时接诊进行中的行，用于门禁查询。

ALTER TABLE public.encounters
  ADD COLUMN IF NOT EXISTS realtime_last_activity_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS realtime_last_activity_kind VARCHAR(32) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS realtime_ended_reason VARCHAR(32) NOT NULL DEFAULT '';

ALTER TABLE public.encounters DROP CONSTRAINT IF EXISTS chk_encounters_status;
ALTER TABLE public.encounters ADD CONSTRAINT chk_encounters_status
  CHECK (status::text = ANY (ARRAY[
    'new','unmatched','matched','analyzed','closed','archived',
    'in_progress','completed','cancelled','interrupted'
  ]::text[]));

CREATE INDEX IF NOT EXISTS idx_encounters_realtime_active
  ON public.encounters (tenant_id, provider_id)
  WHERE source_type = 'realtime' AND ended_at IS NULL;
