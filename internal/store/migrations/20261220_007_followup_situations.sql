-- 沟通情况（有情况里的"是什么情况"）字典化：默认 6 条；执行页可「+ 新情况」进本机构候选，
-- 医生/管理确认后转正为本机构字典（不做模型圈定）。候选表复用 followup_signal_candidates，用 kind 区分。

ALTER TABLE followup_dictionaries DROP CONSTRAINT IF EXISTS followup_dictionaries_kind_check;
ALTER TABLE followup_dictionaries ADD CONSTRAINT followup_dictionaries_kind_check
    CHECK (kind IN ('intent', 'result', 'reason', 'risk_signal', 'situation'));

ALTER TABLE followup_signal_candidates ADD COLUMN IF NOT EXISTS kind VARCHAR(16) NOT NULL DEFAULT 'risk_signal';

INSERT INTO followup_dictionaries (tenant_id, kind, code, label, specialty, sort) VALUES
(0, 'situation', 'didnt_understand', '没听懂交代', '通用', 10),
(0, 'situation', 'unresolved', '问题没解决', '通用', 20),
(0, 'situation', 'no_time', '说没时间来', '通用', 30),
(0, 'situation', 'cost_concern', '担心费用', '通用', 40),
(0, 'situation', 'bad_mood', '情绪不好', '通用', 50),
(0, 'situation', 'other', '其他', '通用', 60)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;
