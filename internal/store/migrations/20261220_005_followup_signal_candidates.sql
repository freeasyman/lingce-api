-- 信号子集与候选（执行页「+ 新信号」）。
-- 生成侧接入前 signal_subset 为空，前端按默认子集兜底；候选进机构候选池，医生/管理确认后转正进机构字典（tenant_id = 机构）。

ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS signal_subset JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE followup_task_contacts ADD COLUMN IF NOT EXISTS candidate_signals JSONB NOT NULL DEFAULT '[]'::jsonb;

CREATE TABLE IF NOT EXISTS followup_signal_candidates (
    id BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    label VARCHAR(128) NOT NULL,
    -- pending 待确认 / confirmed 转正（红）/ yellow 转正（黄）/ rejected 不通过
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'confirmed', 'yellow', 'rejected')),
    level VARCHAR(16) NOT NULL DEFAULT 'red',
    source_task_id BIGINT,
    created_by BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    reviewed_by BIGINT,
    reviewed_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, label)
);

CREATE INDEX IF NOT EXISTS idx_followup_signal_candidates_status
    ON followup_signal_candidates (tenant_id, status, created_at);

CREATE INDEX IF NOT EXISTS idx_followup_signal_candidates_task
    ON followup_signal_candidates (tenant_id, source_task_id);
