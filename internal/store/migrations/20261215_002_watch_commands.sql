-- 手表指令队列（后台下发 → 心跳取走 → 设备 ACK）
CREATE TABLE IF NOT EXISTS watch_commands (
    id           bigserial PRIMARY KEY,
    device_id    bigint NOT NULL REFERENCES badge_devices(id) ON DELETE CASCADE,
    type         text NOT NULL,
    payload      jsonb NOT NULL DEFAULT '{}'::jsonb,
    status       text NOT NULL DEFAULT 'queued',   -- queued / delivered / acked / failed / expired
    created_by   bigint,
    created_at   timestamptz NOT NULL DEFAULT now(),
    delivered_at timestamptz,
    acked_at     timestamptz,
    expires_at   timestamptz,
    result       jsonb
);
CREATE INDEX IF NOT EXISTS idx_watch_commands_device_status ON watch_commands (device_id, status);
