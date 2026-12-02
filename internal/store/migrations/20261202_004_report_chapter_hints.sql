-- 经营体检报告：章节提示词入库（DB 为唯一可编辑源；代码仅保留兜底默认）
-- 时间：2026-12-02

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写数据基础：1–2 段，80–160 字，只陈述事实；若数据包给了数据完备性提示（无转写/未分析的通数），必须如实写出，不得省略。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_basics';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_basics', '经营体检报告·章节提示词·basics', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写数据基础：1–2 段，80–160 字，只陈述事实；若数据包给了数据完备性提示（无转写/未分析的通数），必须如实写出，不得省略。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_basics');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写一个发现：钩子→证据→转折→判断（落到经营后果）。400–700 字。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_finding';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_finding', '经营体检报告·章节提示词·finding', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写一个发现：钩子→证据→转折→判断（落到经营后果）。400–700 字。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_finding');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写一个真实场景案例：四类句子、对句标题、洞察结尾。500–700 字。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_case';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_case', '经营体检报告·章节提示词·case', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写一个真实场景案例：四类句子、对句标题、洞察结尾。500–700 字。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_case');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写第三章「已具备的经营资产」的 3.1 小节：第一行写小节标题「### 获客 · 内容素材」，正文 350–550 字。先定量总账（本期灵感 N 条、高价值 M 条、类型分布、已发布 0 条），再多平台叙事（朋友圈/海报/图文/短视频/公众号，用户主动刷这些平台；AI 回答只是其中一条渠道，一句话带过），结尾一句钩子。硬约束：1. 禁止说「全部在展台里」——展台只放被勾选的那几条（用实际条数，如「其中 5 条摆在了下面的展台里」）；2. 灵感是原料，不是成品：只挖出了患者原话、传播点和一条起好的钩子，文案与图片还没有做，定位是「我们已经替你做了前半段，最后一步还需要人来发」；3. 禁止复述或改写入选灵感的原话，引用用指代（如“展台里那条『薄不等于轻』”）；4. 不得出现产品名；5. 展台由系统自动排版在你这段之后，结尾不要写「下面就是展台」之类的过渡句，直接收束。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_insight_review';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_insight_review', '经营体检报告·章节提示词·insight_review', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写第三章「已具备的经营资产」的 3.1 小节：第一行写小节标题「### 获客 · 内容素材」，正文 350–550 字。先定量总账（本期灵感 N 条、高价值 M 条、类型分布、已发布 0 条），再多平台叙事（朋友圈/海报/图文/短视频/公众号，用户主动刷这些平台；AI 回答只是其中一条渠道，一句话带过），结尾一句钩子。硬约束：1. 禁止说「全部在展台里」——展台只放被勾选的那几条（用实际条数，如「其中 5 条摆在了下面的展台里」）；2. 灵感是原料，不是成品：只挖出了患者原话、传播点和一条起好的钩子，文案与图片还没有做，定位是「我们已经替你做了前半段，最后一步还需要人来发」；3. 禁止复述或改写入选灵感的原话，引用用指代（如“展台里那条『薄不等于轻』”）；4. 不得出现产品名；5. 展台由系统自动排版在你这段之后，结尾不要写「下面就是展台」之类的过渡句，直接收束。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_insight_review');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写第三章「已具备的经营资产」的 3.2 小节：第一行写小节标题「### 合规 · 风险识别」，正文 300–450 字。先定量总账（本期 N 次合规预警、类型分布、0 次人工核实），再「说出去就收不回」叙事（诊室里的口语落在纸面上就成了证据；一旦被截图、被投诉，就要写说明），结尾一句钩子（安排一个人每天核实一遍）。硬约束：1. 禁止复述或改写「入选合规条目」里的原话，引用用指代；2. 不得出现产品名；3. 展台由系统自动排版在你这段之后，结尾不要写过渡句，直接收束。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_compliance_review';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_compliance_review', '经营体检报告·章节提示词·compliance_review', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写第三章「已具备的经营资产」的 3.2 小节：第一行写小节标题「### 合规 · 风险识别」，正文 300–450 字。先定量总账（本期 N 次合规预警、类型分布、0 次人工核实），再「说出去就收不回」叙事（诊室里的口语落在纸面上就成了证据；一旦被截图、被投诉，就要写说明），结尾一句钩子（安排一个人每天核实一遍）。硬约束：1. 禁止复述或改写「入选合规条目」里的原话，引用用指代；2. 不得出现产品名；3. 展台由系统自动排版在你这段之后，结尾不要写过渡句，直接收束。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_compliance_review');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写第三章「已具备的经营资产」的 3.3 小节：第一行写小节标题「### 回访 · 随访话术」，正文 300–450 字。先定量总账（本期 N 条回访任务、M 条已写好话术、0 通拨出），再「话都替你写好了，只差按下拨号键」叙事（话术里连医生的名字、患者的担心都写进去了），结尾一句钩子（安排一个人每天按名单拨）。硬约束：1. 禁止复述或改写「入选回访条目」里的话术，引用用指代；2. 不得出现产品名；3. 展台由系统自动排版在你这段之后，结尾不要写过渡句，直接收束。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_followup_review';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_followup_review', '经营体检报告·章节提示词·followup_review', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写第三章「已具备的经营资产」的 3.3 小节：第一行写小节标题「### 回访 · 随访话术」，正文 300–450 字。先定量总账（本期 N 条回访任务、M 条已写好话术、0 通拨出），再「话都替你写好了，只差按下拨号键」叙事（话术里连医生的名字、患者的担心都写进去了），结尾一句钩子（安排一个人每天按名单拨）。硬约束：1. 禁止复述或改写「入选回访条目」里的话术，引用用指代；2. 不得出现产品名；3. 展台由系统自动排版在你这段之后，结尾不要写过渡句，直接收束。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_followup_review');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写「发现与应对」章：一段归类 + 一张表 + 一段收尾。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_holes';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_holes', '经营体检报告·章节提示词·holes', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写「发现与应对」章：一段归类 + 一张表 + 一段收尾。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_holes');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写「行动建议」章：六个产品块，口号逐字取产品配置。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_products';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_products', '经营体检报告·章节提示词·products', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写「行动建议」章：六个产品块，口号逐字取产品配置。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_products');

UPDATE recording_analysis_prompts
SET user_prompt_template = $q$写「预期变化」章：6 条以内 + 一句可兑现承诺 + 紧迫感收尾。$q$, version='v1', is_active=true, updated_at=now()
WHERE code = 'institution_health_report_hint_closing';

INSERT INTO recording_analysis_prompts (code, name, description, category, system_prompt, user_prompt_template, version, is_active, usage_count, created_at)
SELECT 'institution_health_report_hint_closing', '经营体检报告·章节提示词·closing', '报告章节写作提示（DB 可编辑）', 'report', '', $q$写「预期变化」章：6 条以内 + 一句可兑现承诺 + 紧迫感收尾。$q$, 'v1', true, 0, now()
WHERE NOT EXISTS (SELECT 1 FROM recording_analysis_prompts WHERE code = 'institution_health_report_hint_closing');
