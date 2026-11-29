-- 经营体检报告：封面可编辑（标题/机构/副标题/日期/专属顾问）
-- 时间：2026-11-29

ALTER TABLE institution_reports
    ADD COLUMN IF NOT EXISTS cover JSONB NOT NULL DEFAULT '{}'::jsonb;
