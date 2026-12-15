-- 手表日志回传（pull_logs 指令）：设备把最近日志 POST 上来，后台按设备查看
CREATE TABLE IF NOT EXISTS watch_device_logs (
    id         bigserial PRIMARY KEY,
    device_id  bigint NOT NULL REFERENCES badge_devices(id) ON DELETE CASCADE,
    content    text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_watch_device_logs_device ON watch_device_logs (device_id, id DESC);
