-- 检测（验收）的测试录音上传证据：未绑定设备（还没有上传 token）也能做录音测试
ALTER TABLE watch_checks ADD COLUMN IF NOT EXISTS test_uploaded boolean NOT NULL DEFAULT false;
ALTER TABLE watch_checks ADD COLUMN IF NOT EXISTS test_uploaded_at timestamptz;
