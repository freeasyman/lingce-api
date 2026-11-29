-- 经营体检报告：第一轮问题识别提示词
-- 时间：2026-11-29

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_r1', '经营体检报告·问题识别', '第一轮：最影响收入的三件事', 'report', '', $q$先别动笔写报告。你现在是这家医院的经营分析师，手里是它的真实数据。

请回答：这些数据里，最影响这家医院收入的三件事是什么？

对每件事给出：
- 发现：一句话，不超过 22 字，带具体事实；
- 性质：问题（要补）还是机会（要抓）还是风险（要防）；
- 影响哪个指标：成交 / 复诊 / 获客 / 合规罚款 / 人效；
- 证据：指到录音号或数据条目 + 原话或数字；
- 能算出的后果：多少钱、多少单、多少人；算不出就写"系统内无成交记录"；
- 为什么它比另外两件更值钱：三句以内。

排序规则：能算账的排前面；只有故事、算不出账的，最多放第三个。
$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code='institution_health_report_r1' AND version='v1');
