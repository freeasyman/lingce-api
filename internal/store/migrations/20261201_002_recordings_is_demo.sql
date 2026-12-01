-- 录音增加"示范录音"显式标记：不再靠文件名前缀猜
-- 历史数据回填：demo-* / 示范录音* / source=demo
-- 时间：2026-12-01

ALTER TABLE recordings
    ADD COLUMN IF NOT EXISTS is_demo BOOLEAN NOT NULL DEFAULT FALSE;

UPDATE recordings
SET is_demo = TRUE
WHERE is_demo = FALSE
  AND (
    file_name ~* '^(demo[-_]|示范录音)'
    OR file_name ILIKE '%示范录音%'
    OR COALESCE(source,'') = 'demo'
  );

CREATE INDEX IF NOT EXISTS idx_recordings_tenant_is_demo
    ON recordings (tenant_id, is_demo);
