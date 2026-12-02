-- 配图规划（content_article_insert_plan）单独走 qwen3.8-flash，
-- 不再落到 content_generation（qwen3.8-max）。
-- dev 已执行；生产发布时执行同一条（生产 llm_model_configs 表结构一致）。
INSERT INTO llm_model_configs (tenant_id, model_code, model_name, provider, function_type, is_default, is_active)
VALUES (0, 'qwen3.8-flash', 'Qwen3.8 Flash（配图规划）', 'dashscope', 'content_article_insert_plan', true, true)
ON CONFLICT DO NOTHING;

-- 自动匹配风格（content_style_recommend）同样走 flash
INSERT INTO llm_model_configs (tenant_id, model_code, model_name, provider, function_type, is_default, is_active)
VALUES (0, 'qwen3.8-flash', 'Qwen3.8 Flash（样式推荐）', 'dashscope', 'content_style_recommend', true, true)
ON CONFLICT DO NOTHING;
