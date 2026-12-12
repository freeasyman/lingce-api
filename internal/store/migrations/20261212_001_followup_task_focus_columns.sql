-- 随访任务新增内部执行帮助字段。
-- question_focus：本任务要听患者回答的核心问题；
-- escalation_hint：什么情况需要勾选“需要医生关注”。
-- 两者都是内部字段，只给随访人员看，不发给患者。
-- 署名：Codex
-- 时间：2026-12-12

ALTER TABLE recording_tasks
    ADD COLUMN IF NOT EXISTS question_focus text,
    ADD COLUMN IF NOT EXISTS escalation_hint text;

COMMENT ON COLUMN recording_tasks.question_focus IS '本任务要听患者回答的核心问题（内部字段，不发给患者）';
COMMENT ON COLUMN recording_tasks.escalation_hint IS '什么情况需要勾选需要医生关注（内部字段，不发给患者）';
