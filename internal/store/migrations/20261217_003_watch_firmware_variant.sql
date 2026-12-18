-- 固件区分 测试版/正式版；出厂整包（USB 烧录用）与 OTA 用的 app 镜像分开存
ALTER TABLE watch_firmware ADD COLUMN IF NOT EXISTS variant TEXT NOT NULL DEFAULT 'release';
ALTER TABLE watch_firmware ADD COLUMN IF NOT EXISTS factory_data BYTEA;
ALTER TABLE watch_firmware ADD COLUMN IF NOT EXISTS factory_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE watch_firmware ADD COLUMN IF NOT EXISTS factory_size INTEGER NOT NULL DEFAULT 0;

-- 设备自己上报的固件类型（test/release）
ALTER TABLE badge_devices ADD COLUMN IF NOT EXISTS firmware_variant TEXT;
