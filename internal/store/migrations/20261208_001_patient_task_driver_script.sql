-- 客户总监任务结构统一：driver（驱动来源）+ script（对客户话术）。
ALTER TABLE patient_operation_tasks ADD COLUMN IF NOT EXISTS driver TEXT NOT NULL DEFAULT '';
ALTER TABLE patient_operation_tasks ADD COLUMN IF NOT EXISTS script TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_patient_operation_tasks_driver ON patient_operation_tasks(tenant_id, driver);
