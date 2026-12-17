-- 录音“对客户端/机构端屏蔽”：平台运营后台仍可见并可解除屏蔽。
-- 屏蔽沿用 deleted_at 作为所有非平台读取路径的统一可见性开关，
-- 额外字段用于区分“机构屏蔽”与真正的全局删除，并记录操作信息。
ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS hidden_from_institution BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS hidden_from_institution_at TIMESTAMPTZ;
ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS hidden_from_institution_by BIGINT;
ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS hidden_from_institution_reason TEXT;

COMMENT ON COLUMN recordings.hidden_from_institution IS
    '是否对客户端和机构端屏蔽；为 TRUE 时 deleted_at 同时非空，平台运营仍可通过后台查看/解除';
COMMENT ON COLUMN recordings.hidden_from_institution_at IS
    '最近一次对客户端/机构端屏蔽的时间';
COMMENT ON COLUMN recordings.hidden_from_institution_by IS
    '最近一次执行屏蔽的运营管理员 ID';
COMMENT ON COLUMN recordings.hidden_from_institution_reason IS
    '最近一次屏蔽原因';
