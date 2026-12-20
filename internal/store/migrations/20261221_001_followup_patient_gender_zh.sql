-- 随访任务的患者性别统一中文（客户档案里存在 male/female 等英文值，随访界面/报告不应出现英文）。
UPDATE recording_tasks
SET patient_gender = CASE lower(trim(patient_gender))
        WHEN 'male' THEN '男'
        WHEN 'm' THEN '男'
        WHEN 'man' THEN '男'
        WHEN 'female' THEN '女'
        WHEN 'f' THEN '女'
        WHEN 'woman' THEN '女'
        WHEN 'other' THEN '其他'
        WHEN 'unknown' THEN '未知'
        ELSE patient_gender
    END
WHERE lower(trim(patient_gender)) IN ('male', 'm', 'man', 'female', 'f', 'woman', 'other', 'unknown');
