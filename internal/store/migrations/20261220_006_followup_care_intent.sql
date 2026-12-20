-- 补「关怀/情绪支持」意图（10 条意图：9 类 + 其他）与它的结果枚举。
-- 文档《随访枚举字典 v1》已有该类，数据库种子此前漏了。

INSERT INTO followup_dictionaries (tenant_id, kind, code, label, expected_result, basis_type, typical_trigger, sort) VALUES
(0, 'intent', 'care', '关怀/情绪支持', '患者被安抚、情绪平稳', '医生明确交代的关怀', '术前紧张、术后焦虑、久病情绪低落', 85)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;

INSERT INTO followup_dictionaries (tenant_id, kind, intent_code, code, label, outcome, sort) VALUES
(0, 'result', 'care', 'soothed', '已安抚', 'reached', 10),
(0, 'result', 'care', 'stable_mood', '情绪平稳', 'reached', 20),
(0, 'result', 'care', 'anxious', '仍焦虑', 'not_reached', 30),
(0, 'result', 'care', 'need_doctor', '需医生开导', 'escalate', 40),
(0, 'result', 'care', 'unsure', '无法确认', 'unknown', 50)
ON CONFLICT (tenant_id, kind, intent_code, code) DO NOTHING;
