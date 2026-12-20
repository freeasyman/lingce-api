-- 处方回填：病历（emr_records）里中医等有 prescription（处方）字段；
-- 取每个客户最近一份非空处方写入任务 medications（医生页「当时的情况」显示为「处方」）。
-- 没有处方的患者（多数眼科术前）保持为空，医生页不显示该行。

UPDATE recording_tasks rt
SET medications = p.prescription, updated_at = NOW()
FROM (
    SELECT DISTINCT ON (tenant_id, customer_id)
        tenant_id, customer_id, content_json::jsonb ->> 'prescription' AS prescription
    FROM emr_records
    WHERE COALESCE(content_json::jsonb ->> 'prescription', '') <> ''
    ORDER BY tenant_id, customer_id, created_at DESC
) p
WHERE p.tenant_id = rt.tenant_id
  AND p.customer_id = rt.customer_id
  AND rt.source_type IN ('follow_up', 'followup')
  AND COALESCE(rt.medications, '') = '';
