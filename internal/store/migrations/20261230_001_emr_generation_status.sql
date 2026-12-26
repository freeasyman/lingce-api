-- 听写病历：AI 生成结果分级落库（创始人原则：接诊过就必须留档）。
--
-- 以前模型返回少一个模板栏位 / 非 JSON / 网关失败时整张病历被 400 拒绝，
-- emr_records 里什么都没有。现在无论合格、需补全还是生成失败，都保存一份可编辑病历：
--   generation_status         合格 / 需补全 / 生成失败（空串表示历史/人工病历，不是 AI 生成）
--   generation_issues_json    问题清单：[{field_code,field_name,type,severity,required,message}]
--   generation_failure_reason 生成失败原因（最近一次）；历史失败在 emr_process_records 中逐条留痕
--   generation_status_at      最近一次生成状态变更时间
--
-- 与 status / quality_status 分开：status 描述病历流转，quality_status 描述完成级质检，
-- generation_status 只描述最近一次 AI 生成结果。所有列均可空/带默认值，历史数据无需回填。
ALTER TABLE public.emr_records
  ADD COLUMN IF NOT EXISTS generation_status VARCHAR(16) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS generation_issues_json JSONB NOT NULL DEFAULT '[]'::jsonb,
  ADD COLUMN IF NOT EXISTS generation_failure_reason TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS generation_status_at TIMESTAMPTZ;

ALTER TABLE public.emr_records DROP CONSTRAINT IF EXISTS emr_records_generation_status_check;
ALTER TABLE public.emr_records ADD CONSTRAINT emr_records_generation_status_check
  CHECK (generation_status IN ('', '合格', '需补全', '生成失败'));

COMMENT ON COLUMN public.emr_records.generation_status IS
  '最近一次 AI 生成结果：合格 / 需补全 / 生成失败；空串=历史或人工病历';
COMMENT ON COLUMN public.emr_records.generation_issues_json IS
  'AI 生成问题清单（缺栏位/格式问题/失败原因），供详情页展示';
COMMENT ON COLUMN public.emr_records.generation_failure_reason IS
  '最近一次 AI 生成失败原因；历史失败同时写入 emr_process_records';
COMMENT ON COLUMN public.emr_records.generation_status_at IS
  '最近一次 AI 生成状态变更时间';

CREATE INDEX IF NOT EXISTS emr_records_generation_status_idx
  ON public.emr_records (tenant_id, generation_status, generation_status_at DESC)
  WHERE generation_status <> '';
