-- 经营体检报告：数据基础提示词写明有效录音口径（≥60 秒，与运营后台一致）
-- 时间：2026-12-02

UPDATE recording_analysis_prompts SET user_prompt_template=$q$写数据基础：1–2 段，80–160 字，只陈述事实；若数据包给了数据完备性提示（无转写/未分析的通数），必须如实写出，不得省略。必须写明口径：接诊录音 N 通（已剔除时长不足 60 秒的无效片段）。$q$, version='v2', updated_at=now()
WHERE code='institution_health_report_hint_basics';
