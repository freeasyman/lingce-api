-- 补齐 qwen-flash 的全局模型价格行，修复「身份提取」成本恒 0。
--
-- 背景（2026-12-25 核对生产/开发库）：
--   1) worker 的身份提取固定调用 qwen-flash（internal/analysis/customer.go），
--      并预留 function_type=customer_identity_extraction 的专用模型配置；
--   2) llm_model_configs 中既没有 qwen-flash 的全局价格行，也没有
--      customer_identity_extraction 的配置行；
--   3) gateway 的 LoadGlobalModelPrices 只从 tenant_id=0 的
--      llm_model_configs 读取价格（按 model_code），读不到就回退到静态 JSON；
--      生产部署的静态 JSON 又没有 qwen-flash，于是成功调用也记录
--      pricing_missing=true、total_cost=0。
--
-- 修法（只补价、不改模型）：
--   新增 tenant_id=0 的 qwen-flash 行，function_type 直接使用实际消费方
--   customer_identity_extraction。这样一行同时完成：
--     · gateway 全局计价：按 model_code=qwen-flash 读取；
--     · worker 模型解析：resolveModelSelection 命中该显式配置，行为仍为
--       qwen-flash，不再依赖硬编码兜底。
--   价格为仓库 configs/model_pricing.json 的 qwen-flash 官方价：
--     输入 0.00015/1K、输出 0.0015/1K、缓存命中 0.00003/1K、
--     显式缓存命中 0.000015/1K、缓存创建 0.000188/1K、
--     Batch 输入 0.000075/1K、Batch 输出 0.00075/1K。
--
-- 幂等：tenant_id=0 且 function_type=customer_identity_extraction 下已有未删除
-- 配置时不插入；重复执行影响 0 行。只改模型配置表，不碰业务数据。
--
-- 时间：2026-12-25

INSERT INTO llm_model_configs (
  tenant_id, model_code, model_name, provider, function_type,
  is_default, is_active, model_params, extra_params,
  input_token_price, output_token_price,
  cached_input_token_price, explicit_cached_input_token_price, cache_creation_token_price,
  batch_input_token_price, batch_output_token_price,
  price_currency, price_version, price_effective_from,
  description, created_by, created_at, updated_at
)
SELECT
  0,
  'qwen-flash',
  '通义千问 Flash',
  'dashscope',
  'customer_identity_extraction',
  true,
  true,
  '{"temperature":0.0,"max_tokens":300,"response_format":"json","timeout_seconds":60}'::json,
  '{}'::json,
  0.00015,
  0.0015,
  0.00003,
  0.000015,
  0.000188,
  0.000075,
  0.00075,
  'CNY',
  '2026-11-qwen-flash',
  NOW(),
  '客户身份提取（姓名/电话/性别/年龄）；与网关 qwen-flash 全局计价共用同一价格行',
  0,
  NOW(),
  NOW()
WHERE NOT EXISTS (
  SELECT 1
  FROM llm_model_configs c
  WHERE c.tenant_id = 0
    AND c.function_type = 'customer_identity_extraction'
    AND c.deleted_at IS NULL
);
