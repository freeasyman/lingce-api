-- 经营体检报告：一个机构一个周期只允许一份「当前报告」（未出 PDF 的唯一）
-- 已出 PDF 的历史版本不占用名额，可继续另存新版本
-- 时间：2026-12-01

CREATE UNIQUE INDEX IF NOT EXISTS uq_institution_reports_period_current
    ON institution_reports (tenant_id, period_from, period_to)
    WHERE status <> 'rendered';
