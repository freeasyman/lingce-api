-- 发布包字段统一：graphic 补 title、去掉 cta/publish_time；article 去掉 publish_time。
-- 唯一事实源：internal/content/content_generation.go 的 publishPackageFields。
-- 发布时间不属于发布包（进发布计划），任何形式都不再生成 publish_time。

UPDATE recording_analysis_prompts
SET output_schema = jsonb_set(
      output_schema::jsonb,
      '{properties,publish_package}',
      '{"type":"object","properties":{"title":{"type":"string"},"copy":{"type":"string"},"tags":{"type":"array","items":{"type":"string"}},"pinned_comment":{"type":"string"}},"required":["title","copy","tags","pinned_comment"],"additionalProperties":false}'::jsonb
    )::json,
    updated_at = now()
WHERE code = 'content_graphic_gen' AND is_active = true;

UPDATE recording_analysis_prompts
SET output_schema = jsonb_set(
      output_schema::jsonb,
      '{properties,publish_package}',
      '{"type":"object","properties":{"copy":{"type":"string"},"tags":{"type":"array","items":{"type":"string"}},"pinned_comment":{"type":"string"},"cta":{"type":"string"}},"required":["copy","tags","pinned_comment","cta"],"additionalProperties":false}'::jsonb
    )::json,
    updated_at = now()
WHERE code = 'content_article_gen' AND is_active = true;
