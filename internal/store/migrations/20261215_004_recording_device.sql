-- 录音归属到手表设备（上传时绑定快照）
ALTER TABLE recordings ADD COLUMN IF NOT EXISTS device_id bigint;
CREATE INDEX IF NOT EXISTS idx_recordings_device_id ON recordings (device_id);
