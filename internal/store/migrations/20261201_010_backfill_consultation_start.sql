-- 接诊能力点上线：为已启用听写病历的医生补「接诊」（consultation.start），保持现有可见性不变。
-- 「查看接诊记录」（consultation.read）仍按原逻辑由管理员按人开启，不自动授予。
UPDATE public.emr_permission_assignments ep
   SET abilities_json = ep.abilities_json || '["consultation.start"]'::jsonb,
       updated_at = NOW()
  FROM public.employees e
 WHERE e.id = ep.employee_id
   AND e.tenant_id = ep.tenant_id
   AND e.role = 'doctor'
   AND ep.enabled = TRUE
   AND NOT ep.abilities_json @> '["consultation.start"]'::jsonb;
