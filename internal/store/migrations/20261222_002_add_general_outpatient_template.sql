-- 新增平台级「全科门诊病历」模板（general_outpatient）。
--
-- 背景：全科门诊科室 code = general_outpatient，此前没有同名模板，
-- 统一解析器 ResolveCurrentTemplate 一路降级到平台「标准门急诊病历」，
-- 导致全科医生的病历模板名与打印标题不是全科专属。
--
-- 本次按「内科门诊病历」的结构建一份全科模板：14 个字段、顺序、必填标记完全一致，
-- 仅名称 / 适用专科 / 打印标题 / 模板 code 不同。全科医生将命中该模板。

INSERT INTO emr_templates
  (tenant_id, code, name, version_no, document_type, visit_type, department_id, specialty,
   status, print_title, description, created_by, published_by, disabled_by, published_at,
   disabled_at, updated_by, is_current)
VALUES
  (0, 'general_outpatient', '全科门诊病历', '1.0', '门诊病历', '通用', NULL, '全科',
   'published', '全科门诊病历', '平台默认全科门诊病历模板。', 0, 0, NULL, NOW(),
   NULL, 0, TRUE)
ON CONFLICT (tenant_id, code, version_no, visit_type) DO UPDATE SET
  name = EXCLUDED.name,
  document_type = EXCLUDED.document_type,
  specialty = EXCLUDED.specialty,
  status = EXCLUDED.status,
  print_title = EXCLUDED.print_title,
  description = EXCLUDED.description,
  published_by = EXCLUDED.published_by,
  published_at = COALESCE(emr_templates.published_at, EXCLUDED.published_at),
  disabled_by = EXCLUDED.disabled_by,
  disabled_at = EXCLUDED.disabled_at,
  updated_by = EXCLUDED.updated_by,
  is_current = EXCLUDED.is_current,
  updated_at = NOW();

INSERT INTO emr_template_fields
  (tenant_id, template_id, field_id, display_order, is_visible, is_required,
   description, name_override, input_type_override, structure_json)
SELECT
  tf.tenant_id, target.id, tf.field_id, tf.display_order, tf.is_visible, tf.is_required,
  tf.description, tf.name_override, tf.input_type_override, tf.structure_json
FROM emr_template_fields tf
JOIN emr_templates src
  ON src.id = tf.template_id
 AND src.tenant_id = 0
 AND src.code = 'internal_medicine'
 AND src.visit_type = '通用'
 AND src.is_current = TRUE
JOIN emr_templates target
  ON target.tenant_id = 0
 AND target.code = 'general_outpatient'
 AND target.visit_type = '通用'
 AND target.is_current = TRUE
ON CONFLICT (template_id, field_id) DO UPDATE SET
  display_order = EXCLUDED.display_order,
  is_visible = EXCLUDED.is_visible,
  is_required = EXCLUDED.is_required,
  description = EXCLUDED.description,
  name_override = EXCLUDED.name_override,
  input_type_override = EXCLUDED.input_type_override,
  structure_json = EXCLUDED.structure_json,
  updated_at = NOW();
