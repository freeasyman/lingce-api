-- 手表固件表（OTA：版本、sha256、签名、说明、发布状态、固件二进制）
CREATE TABLE IF NOT EXISTS watch_firmware (
    id           bigserial PRIMARY KEY,
    version      text NOT NULL,
    model        text NOT NULL DEFAULT 'watch',
    channel      text NOT NULL DEFAULT 'stable',
    size         integer NOT NULL DEFAULT 0,
    sha256       text NOT NULL,
    signature    text NOT NULL DEFAULT '',
    filename     text NOT NULL DEFAULT '',
    notes        text NOT NULL DEFAULT '',
    status       text NOT NULL DEFAULT 'draft',   -- draft / published / paused / retired
    data         bytea NOT NULL,
    created_by   bigint,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz
);
CREATE INDEX IF NOT EXISTS idx_watch_firmware_status ON watch_firmware (status, id DESC);
