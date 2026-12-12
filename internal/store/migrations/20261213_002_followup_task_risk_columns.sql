-- 随访任务风险与合规内部字段。
-- risk_level：normal / attention / high；risk_notes：风险点一句话；compliance_notes：沟通红线一句话。
-- 均为内部字段，只给随访人员看，不发给患者。
-- 署名：Codex
-- 时间：2026-12-13

ALTER TABLE recording_tasks
    ADD COLUMN IF NOT EXISTS risk_level text,
    ADD COLUMN IF NOT EXISTS risk_notes text,
    ADD COLUMN IF NOT EXISTS compliance_notes text;

COMMENT ON COLUMN recording_tasks.risk_level IS '风险等级：normal/attention/high（内部字段，不发给患者）';
COMMENT ON COLUMN recording_tasks.risk_notes IS '风险点一句话（内部字段，不发给患者）';
COMMENT ON COLUMN recording_tasks.compliance_notes IS '沟通红线一句话（内部字段，不发给患者）';
