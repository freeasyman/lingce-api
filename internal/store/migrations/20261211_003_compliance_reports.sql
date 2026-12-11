-- 合规卫士历史报告：每次月度报告导出成功后落一份 docx 二进制快照。
-- 幂等：重复执行不报错；列表与下载均按 tenant_id 隔离，跨租户一律 404。
-- 署名：DSH
-- 时间：2026-12-11

CREATE TABLE IF NOT EXISTS compliance_reports (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   BIGINT NOT NULL,
    period      VARCHAR(32) NOT NULL,
    mode        VARCHAR(8) NOT NULL DEFAULT 'real',
    title       VARCHAR(128) NOT NULL DEFAULT '',
    doc_no      VARCHAR(64) NOT NULL DEFAULT '',
    filename    VARCHAR(160) NOT NULL DEFAULT '',
    content     BYTEA NOT NULL,
    created_by  BIGINT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT compliance_reports_mode_check
        CHECK (mode IN ('real', 'sample'))
);

CREATE INDEX IF NOT EXISTS idx_compliance_reports_tenant_created
    ON compliance_reports (tenant_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_compliance_reports_tenant_period
    ON compliance_reports (tenant_id, period);
