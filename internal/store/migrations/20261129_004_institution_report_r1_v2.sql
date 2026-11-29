-- 经营体检报告：第一轮问题识别提示词升级（要求 JSON 输出）
-- code 唯一，按 code 更新
-- 时间：2026-11-29

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$先别动笔写报告。你现在是这家医院的经营分析师，手里是它的真实数据。

请回答：这些数据里，最影响这家医院收入的三件事是什么？

对每件事给出：
- 发现：一句话，不超过 22 字，带具体事实；
- 性质：问题（要补）还是机会（要抓）还是风险（要防）；
- 影响哪个指标：成交 / 复诊 / 获客 / 合规罚款 / 人效；
- 证据：指到录音号或数据条目 + 原话或数字；
- 能算出的后果：多少钱、多少单、多少人；算不出就写"系统内无成交记录"；
- 为什么它比另外两件更值钱：三句以内。

排序规则：能算账的排前面；只有故事、算不出账的，最多放第三个。

【输出格式（必须）】只输出 JSON，不要任何解释：
{"findings":[{"title":"≤22字、带具体事实","kind":"问题|机会|风险","judgment":"≤60字结论","metric":"成交|复诊|获客|合规罚款|人效","evidence":"原话或数字","consequence":"能算出的后果"}]}
字段名固定为 title / kind / judgment / metric / evidence / consequence。
$q$,
    version = 'v2',
    is_active = true,
    updated_at = now()
WHERE code = 'institution_health_report_r1';
