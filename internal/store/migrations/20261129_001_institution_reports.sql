-- 经营体检报告：报告主表 / 章节任务 / 修订记录；tenant_documents 增加 report 类型。
-- 署名：DSH
-- 时间：2026-11-29

CREATE TABLE IF NOT EXISTS institution_reports (
    id                  BIGSERIAL PRIMARY KEY,
    tenant_id           BIGINT NOT NULL,
    period_from         DATE NOT NULL,
    period_to           DATE NOT NULL,
    status              VARCHAR(24) NOT NULL DEFAULT 'draft',
    prompt_version      VARCHAR(64) NOT NULL DEFAULT '',
    template_version    VARCHAR(32) NOT NULL DEFAULT 'v1',
    model_code          VARCHAR(64) NOT NULL DEFAULT '',
    content             JSONB NOT NULL DEFAULT '{}'::jsonb,
    qa                  JSONB NOT NULL DEFAULT '{}'::jsonb,
    data_snapshot       JSONB NOT NULL DEFAULT '{}'::jsonb,
    advisor_employee_id BIGINT,
    generated_by        BIGINT,
    reviewed_by         BIGINT,
    reviewed_at         TIMESTAMPTZ,
    document_id         BIGINT,
    error_message       TEXT NOT NULL DEFAULT '',
    trace_id            VARCHAR(64) NOT NULL DEFAULT '',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT institution_reports_status_check
        CHECK (status IN ('draft','generating','awaiting_review','approved','rendered','failed','rejected'))
);
CREATE INDEX IF NOT EXISTS idx_institution_reports_tenant
    ON institution_reports (tenant_id, created_at DESC);

CREATE TABLE IF NOT EXISTS institution_report_jobs (
    id             BIGSERIAL PRIMARY KEY,
    report_id      BIGINT NOT NULL REFERENCES institution_reports(id) ON DELETE CASCADE,
    chapter        VARCHAR(64) NOT NULL,
    round          INT NOT NULL DEFAULT 1,
    status         VARCHAR(24) NOT NULL DEFAULT 'pending',
    attempt        INT NOT NULL DEFAULT 0,
    prompt_code    VARCHAR(128) NOT NULL DEFAULT '',
    prompt_version VARCHAR(64) NOT NULL DEFAULT '',
    error_message  TEXT NOT NULL DEFAULT '',
    started_at     TIMESTAMPTZ,
    finished_at    TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS idx_institution_report_jobs_report
    ON institution_report_jobs (report_id, id);

CREATE TABLE IF NOT EXISTS institution_report_revisions (
    id         BIGSERIAL PRIMARY KEY,
    report_id  BIGINT NOT NULL REFERENCES institution_reports(id) ON DELETE CASCADE,
    chapter    VARCHAR(64) NOT NULL,
    content_md TEXT NOT NULL,
    edited_by  BIGINT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_institution_report_revisions_report
    ON institution_report_revisions (report_id, created_at DESC);

-- 文档类型增加 report（经营体检报告 PDF 留档）
ALTER TABLE tenant_documents DROP CONSTRAINT IF EXISTS tenant_documents_doc_type_check;
ALTER TABLE tenant_documents ADD CONSTRAINT tenant_documents_doc_type_check
    CHECK (doc_type IN ('trial_notice','service_confirm','report'));
