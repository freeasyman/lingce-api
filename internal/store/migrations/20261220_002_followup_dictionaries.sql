-- 随访「意图 / 结果 / 原因 / 风险信号」枚举字典（v1）。
-- 来源：《随访分析与运营管理功能设计方案-v2》附录；意图与结果必须走字典，界面不得写死。
-- 枚举归属：task.intent_code = 任务意图；contact.result_code / reason_code / outcome = 本次联系的结果。

ALTER TABLE recording_tasks ADD COLUMN IF NOT EXISTS intent_code VARCHAR(64);

ALTER TABLE followup_task_contacts ADD COLUMN IF NOT EXISTS result_code VARCHAR(64) NOT NULL DEFAULT '';
ALTER TABLE followup_task_contacts ADD COLUMN IF NOT EXISTS reason_code VARCHAR(64) NOT NULL DEFAULT '';
-- outcome：reached 达成 / not_reached 未达成 / escalate 需医生 / unknown 无法确认（由结果枚举决定）。
ALTER TABLE followup_task_contacts ADD COLUMN IF NOT EXISTS outcome VARCHAR(16) NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS followup_dictionaries (
    id BIGSERIAL PRIMARY KEY,
    -- 0 = 系统内置；>0 = 机构自定义（同 kind+intent_code+code 覆盖内置）。
    tenant_id BIGINT NOT NULL DEFAULT 0,
    kind VARCHAR(16) NOT NULL CHECK (kind IN ('intent', 'result', 'reason', 'risk_signal')),
    code VARCHAR(64) NOT NULL,
    label VARCHAR(128) NOT NULL,
    -- result / reason 归属的意图 code；空 = 通用原因。
    intent_code VARCHAR(64) NOT NULL DEFAULT '',
    -- result：reached / not_reached / escalate / unknown
    outcome VARCHAR(16) NOT NULL DEFAULT '',
    -- risk_signal：red 需升级 / yellow 提醒留意 / none 仅记录
    level VARCHAR(16) NOT NULL DEFAULT '',
    expected_result VARCHAR(255) NOT NULL DEFAULT '',
    basis_type VARCHAR(64) NOT NULL DEFAULT '',
    typical_trigger VARCHAR(255) NOT NULL DEFAULT '',
    sort INT NOT NULL DEFAULT 0,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    note TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (tenant_id, kind, intent_code, code)
);

CREATE INDEX IF NOT EXISTS idx_followup_dictionaries_kind
    ON followup_dictionaries (tenant_id, kind, sort);

-- ---------- 意图枚举（8 类 + 其他） ----------
INSERT INTO followup_dictionaries (tenant_id, kind, code, label, expected_result, basis_type, typical_trigger, sort) VALUES
(0, 'intent', 'revisit', '复诊/复查到诊', '患者到诊（或已改期）', '节点类/执行类', '一周后复查、拆线、复诊', 10),
(0, 'intent', 'exam', '检查/检验执行', '已预约/已做检查', '执行类', '去做个胃镜、抽血复查', 20),
(0, 'intent', 'result', '检查结果告知/解读', '已告知并理解（解读转医生）', '执行类', '结果出来告知患者', 30),
(0, 'intent', 'medication', '用药执行确认', '已按医嘱用药', '执行类/节点类', '启动/调整/高危用药', 40),
(0, 'intent', 'observation', '症状/病情观察', '无恶化，或异常已升级', '节点类/执行类', '术后、用药后、慢病节点', 50),
(0, 'intent', 'preop', '术前准备提醒', '已准备（禁食/停药/物品）', '执行类/节点类', '明日手术', 60),
(0, 'intent', 'question', '疑问/困难解答', '已理解/问题已解决', '理解与疑问类', '患者有疑问/困难', 70),
(0, 'intent', 'education', '健康宣教/生活方式', '已接收并理解', '执行类（有明确交代）', '饮食禁忌、康复动作', 80),
(0, 'intent', 'other', '其他', '已联系并记录', '兜底', '难以归类的随访', 90)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;

-- ---------- 结果枚举（随意图；outcome 决定达成判定） ----------
INSERT INTO followup_dictionaries (tenant_id, kind, intent_code, code, label, outcome, sort) VALUES
(0, 'result', 'revisit', 'arrived', '已到诊', 'reached', 10),
(0, 'result', 'revisit', 'not_arrived', '未到诊', 'not_reached', 20),
(0, 'result', 'revisit', 'rescheduled', '已改期', 'reached', 30),
(0, 'result', 'revisit', 'refused', '拒绝', 'not_reached', 40),
(0, 'result', 'revisit', 'unsure', '无法确认', 'unknown', 50),
(0, 'result', 'exam', 'done', '已做', 'reached', 10),
(0, 'result', 'exam', 'booked', '已预约', 'reached', 20),
(0, 'result', 'exam', 'not_done', '未做', 'not_reached', 30),
(0, 'result', 'exam', 'unsure', '无法确认', 'unknown', 40),
(0, 'result', 'result', 'informed', '已告知', 'reached', 10),
(0, 'result', 'result', 'need_doctor', '需医生解读', 'escalate', 20),
(0, 'result', 'result', 'refused', '拒绝了解', 'not_reached', 30),
(0, 'result', 'result', 'unreachable', '未联系上', 'unknown', 40),
(0, 'result', 'medication', 'taken', '已按医嘱', 'reached', 10),
(0, 'result', 'medication', 'partial', '部分执行', 'not_reached', 20),
(0, 'result', 'medication', 'not_taken', '未执行', 'not_reached', 30),
(0, 'result', 'medication', 'unsure', '无法确认', 'unknown', 40),
(0, 'result', 'observation', 'stable', '无变化', 'reached', 10),
(0, 'result', 'observation', 'improved', '改善', 'reached', 20),
(0, 'result', 'observation', 'worse', '加重', 'not_reached', 30),
(0, 'result', 'observation', 'new_symptom', '新症状', 'not_reached', 40),
(0, 'result', 'observation', 'unsure', '无法确认', 'unknown', 50),
(0, 'result', 'preop', 'ready', '已准备', 'reached', 10),
(0, 'result', 'preop', 'not_ready', '未准备', 'not_reached', 20),
(0, 'result', 'preop', 're_remind', '需再次提醒', 'not_reached', 30),
(0, 'result', 'preop', 'unsure', '无法确认', 'unknown', 40),
(0, 'result', 'question', 'solved', '已解决', 'reached', 10),
(0, 'result', 'question', 'partial', '部分解决', 'not_reached', 20),
(0, 'result', 'question', 'unsolved', '未解决', 'not_reached', 30),
(0, 'result', 'question', 'need_doctor', '需医生解释', 'escalate', 40),
(0, 'result', 'education', 'understood', '已理解', 'reached', 10),
(0, 'result', 'education', 'partial', '部分理解', 'not_reached', 20),
(0, 'result', 'education', 'not_understood', '未理解', 'not_reached', 30),
(0, 'result', 'education', 'refused', '拒绝', 'not_reached', 40),
(0, 'result', 'other', 'reached', '已达成', 'reached', 10),
(0, 'result', 'other', 'not_reached', '未达成', 'not_reached', 20),
(0, 'result', 'other', 'escalate', '需医生处理', 'escalate', 30),
(0, 'result', 'other', 'unsure', '无法确认', 'unknown', 40)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;

-- ---------- 原因枚举（未达成时；intent_code 空 = 通用） ----------
INSERT INTO followup_dictionaries (tenant_id, kind, intent_code, code, label, sort) VALUES
(0, 'reason', '', 'forgot', '忘记', 10),
(0, 'reason', '', 'no_time', '没时间', 20),
(0, 'reason', '', 'cost', '费用顾虑', 30),
(0, 'reason', '', 'worry', '担心疗效或副作用', 40),
(0, 'reason', '', 'family', '家人意见', 50),
(0, 'reason', '', 'felt_better', '自觉已好转', 60),
(0, 'reason', '', 'transport', '交通不便', 70),
(0, 'reason', '', 'unreachable', '联系不上', 80),
(0, 'reason', '', 'refused', '拒绝继续', 90),
(0, 'reason', '', 'other', '其他', 100),
(0, 'reason', 'medication', 'self_stop', '自行停药', 10),
(0, 'reason', 'medication', 'forgot_pills', '忘记服', 20),
(0, 'reason', 'medication', 'no_meds', '药没了', 30),
(0, 'reason', 'medication', 'unclear', '服法不清楚', 40)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;

-- ---------- 风险信号（多选，触发升级） ----------
INSERT INTO followup_dictionaries (tenant_id, kind, code, label, level, sort) VALUES
(0, 'risk_signal', 'symptom_worse', '症状加重', 'red', 10),
(0, 'risk_signal', 'new_symptom', '新发症状', 'red', 20),
(0, 'risk_signal', 'pain', '疼痛', 'red', 30),
(0, 'risk_signal', 'bleeding', '出血', 'red', 40),
(0, 'risk_signal', 'fever', '发热', 'red', 50),
(0, 'risk_signal', 'stop_medication', '自行停药', 'red', 60),
(0, 'risk_signal', 'allergy', '过敏反应', 'red', 70),
(0, 'risk_signal', 'self_harm', '自伤倾向', 'red', 80),
(0, 'risk_signal', 'elderly_child_abnormal', '儿童或老年异常', 'red', 90),
(0, 'risk_signal', 'medication_doubt', '用药疑虑', 'yellow', 100),
(0, 'risk_signal', 'low_mood', '情绪低落', 'yellow', 110),
(0, 'risk_signal', 'other', '其他', 'none', 120),
(0, 'risk_signal', 'none', '没有异常', 'none', 130)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;

-- ---------- 回填：现有随访任务的意图（关键词推断，后续由生成器直接给出） ----------
UPDATE recording_tasks
SET intent_code = CASE
    WHEN COALESCE(title, '') ~ '(术前|手术)' THEN 'preop'
    WHEN COALESCE(title, '') ~ '(复查|复诊)' THEN 'revisit'
    WHEN COALESCE(title, '') ~ '(观察|恢复事项)' THEN 'observation'
    WHEN COALESCE(title, '') ~ '(用药|服药|降压药|吃药)' THEN 'medication'
    WHEN COALESCE(title, '') ~ '(检查|检验|抽血|胃镜)' THEN 'exam'
    WHEN COALESCE(title, '') ~ '(结果|告知)' THEN 'result'
    WHEN COALESCE(title, '') ~ '(宣教|饮食|康复|注意)' THEN 'education'
    ELSE 'other'
END
WHERE source_type IN ('follow_up', 'followup') AND COALESCE(intent_code, '') = '';

-- 回填：历史联系记录按旧的 label 归属到 outcome（新记录由结果枚举直接决定）。
UPDATE followup_task_contacts
SET outcome = CASE label
    WHEN 'smooth' THEN 'reached'
    WHEN 'closed' THEN 'reached'
    WHEN 'rescheduled' THEN 'reached'
    WHEN 'issue' THEN 'not_reached'
    WHEN 'unreachable' THEN 'unknown'
    ELSE ''
END
WHERE COALESCE(outcome, '') = '';
