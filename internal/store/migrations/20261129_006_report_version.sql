-- 经营体检报告：版本号（同机构同周期可有多版本，已定稿后另存新版本）
-- 时间：2026-11-29

ALTER TABLE institution_reports
    ADD COLUMN IF NOT EXISTS version INT NOT NULL DEFAULT 1;

CREATE INDEX IF NOT EXISTS idx_institution_reports_period
    ON institution_reports (tenant_id, period_from, period_to);
