-- 随访闭环：就诊快照、每次联系记录、升级/医生回复轮次、医生邮件提醒配置与投递记录。
-- 纯加法：不改 recording_tasks 现有状态的语义；execution_status 仍是 status 的生成列。

ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS visit_at TIMESTAMPTZ;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS diagnosis TEXT;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS treatment_summary TEXT;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS doctor_orders TEXT;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS medications TEXT;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS doctor_employee_id BIGINT;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS last_contact_round INT NOT NULL DEFAULT 0;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS last_escalation_round INT NOT NULL DEFAULT 0;
ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS reopened_from_round INT;

-- 每次联系一条记录（第 1、2、3… 次），轮次唯一。
CREATE TABLE IF NOT EXISTS followup_task_contacts (
    id BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    task_id BIGINT NOT NULL,
    round INT NOT NULL,
    label VARCHAR(24) NOT NULL DEFAULT '',
    execution_result VARCHAR(24) NOT NULL DEFAULT '',
    signals JSONB NOT NULL DEFAULT '[]'::jsonb,
    issue_tags JSONB NOT NULL DEFAULT '[]'::jsonb,
    key_facts TEXT NOT NULL DEFAULT '',
    reason VARCHAR(32) NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    channel VARCHAR(24) NOT NULL DEFAULT '',
    contacted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_by BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (task_id, round)
);

CREATE INDEX IF NOT EXISTS idx_followup_task_contacts_task
    ON followup_task_contacts (task_id, round);
CREATE INDEX IF NOT EXISTS idx_followup_task_contacts_tenant
    ON followup_task_contacts (tenant_id, created_at DESC);

-- 每一轮升级一条（医助上报 → 医生查看 → 医生回复 → 医助办结）。
CREATE TABLE IF NOT EXISTS followup_task_escalations (
    id BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    task_id BIGINT NOT NULL,
    round INT NOT NULL,
    severity VARCHAR(8) NOT NULL DEFAULT 'red',
    report_text TEXT NOT NULL DEFAULT '',
    issue_summary TEXT NOT NULL DEFAULT '',
    reported_by BIGINT NOT NULL DEFAULT 0,
    reported_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    viewed_at TIMESTAMPTZ,
    viewed_by BIGINT,
    reply TEXT,
    reply_kind VARCHAR(16),
    replied_at TIMESTAMPTZ,
    closed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (task_id, round)
);

CREATE INDEX IF NOT EXISTS idx_followup_task_escalations_tenant
    ON followup_task_escalations (tenant_id, reported_at DESC);
CREATE INDEX IF NOT EXISTS idx_followup_task_escalations_task
    ON followup_task_escalations (task_id, round);

-- 随访顾问邮件提醒路由（沿用赢客专家的「谁收 / 谁抄送」配置模型）。
CREATE TABLE IF NOT EXISTS followup_alert_routes (
    id BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    owner_employee_id BIGINT NOT NULL,
    event_type VARCHAR(24) NOT NULL DEFAULT 'escalation' CHECK (event_type IN ('escalation')),
    to_employee_ids BIGINT[] NOT NULL DEFAULT '{}',
    cc_employee_ids BIGINT[] NOT NULL DEFAULT '{}',
    created_by BIGINT NOT NULL DEFAULT 0,
    updated_by BIGINT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, owner_employee_id, event_type)
);

CREATE INDEX IF NOT EXISTS idx_followup_alert_routes_tenant
    ON followup_alert_routes (tenant_id, owner_employee_id);

-- 随访顾问邮件逐收件人投递记录（幂等键：同一升级同一员工只投递一次）。
CREATE TABLE IF NOT EXISTS followup_email_deliveries (
    id BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL,
    task_id BIGINT NOT NULL DEFAULT 0,
    escalation_id BIGINT NOT NULL DEFAULT 0,
    recipient_employee_id BIGINT NOT NULL DEFAULT 0,
    email TEXT NOT NULL DEFAULT '',
    kind VARCHAR(8) NOT NULL DEFAULT 'to' CHECK (kind IN ('to', 'cc')),
    status VARCHAR(16) NOT NULL DEFAULT 'skipped' CHECK (status IN ('sent', 'failed', 'skipped')),
    message_id TEXT NOT NULL DEFAULT '',
    error TEXT NOT NULL DEFAULT '',
    sent_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (escalation_id, recipient_employee_id)
);

CREATE INDEX IF NOT EXISTS idx_followup_email_deliveries_tenant
    ON followup_email_deliveries (tenant_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_followup_email_deliveries_escalation
    ON followup_email_deliveries (escalation_id);

-- 就诊时间快照回填：已有任务先用录音时间兜底（新任务按定格字段写入）。
UPDATE recording_tasks rt
SET visit_at = r.recorded_at
FROM recordings r
WHERE r.id = rt.recording_id AND r.tenant_id = rt.tenant_id AND rt.visit_at IS NULL;

-- 医生绑定回填：同租户内按医生姓名唯一匹配员工。
UPDATE recording_tasks rt
SET doctor_employee_id = e.id
FROM employees e
WHERE e.tenant_id = rt.tenant_id
  AND e.name = rt.doctor_name
  AND e.deleted_at IS NULL
  AND rt.doctor_employee_id IS NULL;
