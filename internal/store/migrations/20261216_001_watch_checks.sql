-- 手表检测流程（一键检测）：pending → passed / failed
CREATE TABLE IF NOT EXISTS watch_checks (
    id          bigserial PRIMARY KEY,
    device_id   bigint NOT NULL REFERENCES badge_devices(id) ON DELETE CASCADE,
    state       text NOT NULL DEFAULT 'pending',   -- pending / passed / failed
    command_id  bigint,
    created_by  bigint,
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    checks      jsonb NOT NULL DEFAULT '{}'::jsonb,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_watch_checks_device ON watch_checks (device_id, id DESC);
