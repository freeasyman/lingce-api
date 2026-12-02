-- 经营体检报告：勾选进入报告的灵感（JSONB 数组，元素为 content_insights.id）
-- 时间：2026-12-02

ALTER TABLE institution_reports
    ADD COLUMN IF NOT EXISTS selected_insights JSONB NOT NULL DEFAULT '[]'::jsonb;
