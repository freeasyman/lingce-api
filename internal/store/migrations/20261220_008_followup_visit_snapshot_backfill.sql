-- 就诊快照回填：把分析结果（doctor_patient_supporting_details_v1 的 work_record）里的
-- 诊断 / 治疗计划 / 医嘱 写进任务快照，供医生「需要我处理」「我的患者随访」的「当时的情况」显示。
-- 没有 work_record 的录音（如 9683）保持为空，不编造。

UPDATE recording_tasks rt
SET diagnosis = COALESCE(NULLIF(rt.diagnosis, ''), x.diagnosis),
    treatment_summary = COALESCE(NULLIF(rt.treatment_summary, ''), x.treatment_plan),
    doctor_orders = COALESCE(NULLIF(rt.doctor_orders, ''), x.medical_orders),
    medications = COALESCE(NULLIF(rt.medications, ''), x.medications),
    updated_at = NOW()
FROM (
    SELECT
        r.tenant_id,
        r.recording_id,
        (SELECT elem->>'value' FROM jsonb_array_elements(r.result_data::jsonb->'work_record'->'fields') elem WHERE elem->>'key' = 'diagnosis' LIMIT 1) AS diagnosis,
        (SELECT elem->>'value' FROM jsonb_array_elements(r.result_data::jsonb->'work_record'->'fields') elem WHERE elem->>'key' = 'treatment_plan' LIMIT 1) AS treatment_plan,
        (SELECT elem->>'value' FROM jsonb_array_elements(r.result_data::jsonb->'work_record'->'fields') elem WHERE elem->>'key' = 'medical_orders' LIMIT 1) AS medical_orders,
        (SELECT elem->>'value' FROM jsonb_array_elements(r.result_data::jsonb->'work_record'->'fields') elem WHERE elem->>'key' IN ('medications', 'prescription', '用药') LIMIT 1) AS medications
    FROM recording_analysis_results r
    WHERE r.prompt_code = 'doctor_patient_supporting_details_v1'
      AND (r.result_data::jsonb ? 'work_record')
      AND r.id = (
          SELECT MAX(r2.id) FROM recording_analysis_results r2
          WHERE r2.recording_id = r.recording_id AND r2.prompt_code = r.prompt_code
      )
) x
WHERE rt.tenant_id = x.tenant_id
  AND rt.recording_id = x.recording_id
  AND rt.source_type IN ('follow_up', 'followup');
