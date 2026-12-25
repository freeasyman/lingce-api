-- 医生我与患者分析 / 沟通复盘（SEGUE）从 Worker 旧基础分析链路迁到听写病历产品侧后的
-- 持久任务表：EMR 草稿生成成功后 enqueue，产品侧后台轮询生成；失败按退避重试，
-- 同一录音只保留一条任务，重复触发不会重复调用模型。
CREATE TABLE IF NOT EXISTS emr_doctor_patient_jobs (
    tenant_id BIGINT NOT NULL,
    recording_id BIGINT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    force BOOLEAN NOT NULL DEFAULT FALSE,
    attempt_count INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, recording_id)
);
CREATE INDEX IF NOT EXISTS idx_emr_doctor_patient_jobs_pending
    ON emr_doctor_patient_jobs(next_attempt_at) WHERE status = 'pending';
