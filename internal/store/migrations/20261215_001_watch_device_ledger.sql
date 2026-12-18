-- 手表并入工牌设备台账（D-37）
-- 只加列 / 加表，不改旧列语义：现有行全部是 badge，旧接口默认只看 badge。
ALTER TABLE badge_devices ADD COLUMN IF NOT EXISTS device_type text NOT NULL DEFAULT 'badge';
CREATE INDEX IF NOT EXISTS idx_badge_devices_type ON badge_devices (device_type) WHERE deleted_at IS NULL;

-- 手表设备凭证：secret 首次认领（哈希存这里；设备端只存原值）
CREATE TABLE IF NOT EXISTS watch_device_secrets (
    device_id   bigint PRIMARY KEY REFERENCES badge_devices(id) ON DELETE CASCADE,
    secret_hash text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- 手表设备 token（不透明随机串，服务端只存哈希）
CREATE TABLE IF NOT EXISTS watch_device_tokens (
    id           bigserial PRIMARY KEY,
    device_id    bigint NOT NULL REFERENCES badge_devices(id) ON DELETE CASCADE,
    token_hash   text NOT NULL UNIQUE,
    issued_at    timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    revoked_at   timestamptz,
    last_used_at timestamptz
);
CREATE INDEX IF NOT EXISTS idx_watch_device_tokens_device ON watch_device_tokens (device_id);

-- 我方手表制造方（导入批次需要 manufacturer_id / app_id / device_uid，工牌模块的导入 SQL 会用到）
INSERT INTO badge_manufacturers (code, name, app_id, auth_type, status)
VALUES ('lingce', '灵策', 'lingce-watch', 'none', 'enabled')
ON CONFLICT (code) DO NOTHING;
