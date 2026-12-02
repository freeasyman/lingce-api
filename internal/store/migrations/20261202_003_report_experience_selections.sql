-- 经营体检报告：合规/回访体验段的勾选结果
-- 时间：2026-12-02

ALTER TABLE institution_reports
    ADD COLUMN IF NOT EXISTS selected_compliance JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE institution_reports
    ADD COLUMN IF NOT EXISTS selected_followup JSONB NOT NULL DEFAULT '[]'::jsonb;
