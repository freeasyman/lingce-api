-- 2026-12-08 客户总监任务结构统一：历史数据回填（可重复执行）
-- 前置：已执行 internal/store/migrations/20261208_001_patient_task_driver_script.sql（driver/script 两列）
-- 建议先备份：
--   CREATE TABLE bak_patient_operation_tasks_20261208 AS SELECT * FROM patient_operation_tasks;
--   CREATE TABLE bak_patient_operation_records_20261208 AS SELECT * FROM patient_operation_records;

BEGIN;

-- 1) 计划任务：driver=plan；话术入 script；content=匹配依据；evidence 只留病情摘要
UPDATE patient_operation_tasks
SET driver = 'plan'
WHERE plan_id IS NOT NULL AND COALESCE(driver, '') = '';

UPDATE patient_operation_tasks
SET script = CASE WHEN COALESCE(script, '') = '' THEN content ELSE script END,
    content = CASE
        WHEN position('；匹配依据' IN evidence) > 0
            THEN trim(substr(evidence, position('；匹配依据' IN evidence) + 1))
        WHEN position('匹配依据：' IN evidence) > 0
            THEN trim(substr(evidence, position('匹配依据：' IN evidence)))
        ELSE content
    END,
    evidence = CASE
        WHEN position('；匹配依据' IN evidence) > 0
            THEN trim(substr(evidence, 1, position('；匹配依据' IN evidence) - 1))
        ELSE evidence
    END
WHERE driver = 'plan'
  AND COALESCE(content, '') <> ''
  AND content NOT LIKE '匹配依据%'
  AND content NOT LIKE '顾虑%';

-- 2) 销售计划任务类型：活动触达 → 咨询推进（subtype 保留“产品推荐”）
UPDATE patient_operation_tasks
SET task_type = '咨询推进'
WHERE driver = 'plan' AND task_type = '活动触达';

-- 3) 录音任务：driver=recording；content=洞察记录中的“顾虑判断 / 建议动作 / 关系人线索”
WITH rec AS (
    SELECT DISTINCT ON (customer_id) customer_id, content
    FROM patient_operation_records
    WHERE record_type = 'insight'
    ORDER BY customer_id, id DESC
), parsed AS (
    SELECT r.customer_id,
           NULLIF(string_agg(p.line, '；'), '') AS reason
    FROM rec r
    CROSS JOIN LATERAL (
        SELECT btrim(regexp_replace(x, '^(顾虑判断：|建议动作：|关系人线索：)', '')) AS line
        FROM regexp_split_to_table(r.content, E'\n') AS x
        WHERE x ~ '^(顾虑判断：|建议动作：|关系人线索：)'
    ) p
    WHERE p.line NOT IN ('', '无', '无明确顾虑表达')
    GROUP BY r.customer_id
)
UPDATE patient_operation_tasks t
SET driver = 'recording',
    content = COALESCE(p.reason, '跟进上次沟通，确认下一步')
FROM parsed p
WHERE COALESCE(t.driver, '') = ''
  AND t.task_subtype = 'follow_up'
  AND p.customer_id = t.customer_id;

COMMIT;

-- 4) 校验
-- SELECT COALESCE(driver,''), task_type, count(*) FROM patient_operation_tasks GROUP BY 1,2 ORDER BY 3 DESC;
