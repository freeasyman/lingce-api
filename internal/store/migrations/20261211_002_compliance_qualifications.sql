-- 资质台账：合规卫士「资质台账」页的人员资质真实数据。
-- 幂等：重复执行不报错；status 由 valid_until 在应用层计算后写入，仅作快照。
-- 署名：DSH
-- 时间：2026-12-11

CREATE TABLE IF NOT EXISTS compliance_qualifications (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    BIGINT NOT NULL,
    person_name  VARCHAR(64) NOT NULL,
    role         VARCHAR(64) NOT NULL DEFAULT '',
    scope        VARCHAR(128) NOT NULL DEFAULT '',
    multi_site   VARCHAR(128) NOT NULL DEFAULT '',
    tech         VARCHAR(255) NOT NULL DEFAULT '',
    main_doctor  VARCHAR(8) NOT NULL DEFAULT '—',
    ad_review    VARCHAR(128) NOT NULL DEFAULT '—',
    status       VARCHAR(16) NOT NULL DEFAULT 'normal',
    note         VARCHAR(255) NOT NULL DEFAULT '',
    valid_until  DATE,
    created_by   BIGINT,
    updated_by   BIGINT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at   TIMESTAMPTZ,
    CONSTRAINT compliance_qualifications_status_check
        CHECK (status IN ('normal', 'expiring', 'expired'))
);

CREATE INDEX IF NOT EXISTS idx_compliance_qualifications_tenant
    ON compliance_qualifications (tenant_id, deleted_at);
