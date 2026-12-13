-- 2027 定价切换 · 增量包对齐《六产品定价方案-定稿v1》§3.2（发布前阻断项 D-1）。
--
-- 背景：20261213_009 的 2027 种子沿用了工单早期数字，与定稿 v1 §3.2 冲突：
--   随访 suifang  +3,000 = 3,600   →   应为 +1,000 = 1,200
--   合规 hegui    +2,000 = 4,000   →   应为 +1,000 = 2,000
--   听写 tingxie  +2,000 = 5,600   →   应为 +1,000 = 2,800
--   （赢客 yingke 已是 +1,000 = 3,200；获客 huoke 三包 2,000/100/500 = 3,200/300/1,500 均正确，不动。）
--
-- 本迁移把三处旧值一次性对齐，并保持「JSONB 单值镜像」与「按单位价目」一致：
--   1) product_catalog_units（按单位价目，GetPricing 的 inc/incPrices 的真实来源）；
--   2) product_catalog.increments / increment_price（单值 JSONB 镜像，旧读法兜底）；
--   3) 按 009 末尾的 min-price 逻辑重算 2027 各产品的单值 increment_price 镜像，
--      保证 GetPricing 返回的 inc / incPrice / incPrices 三者不再自相矛盾。
--
-- 幂等：重复执行不改变结果；只动 price_version='2027' 的标准档增量行，
-- 2026 及以前的历史价目、trial 档、订阅基础量与单价一律不动。

-- ---------------------------------------------------------------------------
-- 1) 按单位价目：随访/合规/听写 · standard · 2027 · person 的增量包规格与包价
-- ---------------------------------------------------------------------------
UPDATE product_catalog_units
SET increment_size  = 1000,
    increment_price = v.new_price,
    updated_at      = NOW()
FROM (VALUES
    ('suifang', 1200),
    ('hegui',   2000),
    ('tingxie', 2800)
) AS v(product_code, new_price)
WHERE product_catalog_units.product_code = v.product_code
  AND edition = 'standard'
  AND price_version = '2027'
  AND unit = 'person'
  AND price_model = 'per_unit';

-- ---------------------------------------------------------------------------
-- 2) product_catalog 单值 JSONB 镜像：increments 与 increment_price 同步新值
-- ---------------------------------------------------------------------------
UPDATE product_catalog
SET increments      = '{"person":1000}'::jsonb,
    increment_price = v.new_price,
    updated_at      = NOW()
FROM (VALUES
    ('suifang', 1200),
    ('hegui',   2000),
    ('tingxie', 2800)
) AS v(product_code, new_price)
WHERE product_catalog.product_code = v.product_code
  AND edition = 'standard'
  AND price_version = '2027';

-- ---------------------------------------------------------------------------
-- 3) 重算 2027 单值 increment_price 镜像（与 009 末尾同一逻辑：
--    该产品所有增量单位包价的最小值，仅作镜像兜底；真实包价以 units 表为准）
-- ---------------------------------------------------------------------------
UPDATE product_catalog pc
SET increment_price = sub.min_price,
    updated_at = NOW()
FROM (
  SELECT product_code, edition, price_version, MIN(increment_price) AS min_price
  FROM product_catalog_units
  WHERE price_version = '2027' AND increment_price > 0
  GROUP BY product_code, edition, price_version
) sub
WHERE pc.product_code = sub.product_code
  AND pc.edition = sub.edition
  AND pc.price_version = sub.price_version
  AND pc.price_version = '2027';

-- ---------------------------------------------------------------------------
-- 自检：2027 标准档的按单位增量包必须与定稿 v1 §3.2 逐行一致（七行全对）。
-- ---------------------------------------------------------------------------
DO $$
DECLARE
  unit_mismatch integer;
  mirror_mismatch integer;
BEGIN
  SELECT count(*) INTO unit_mismatch
  FROM (
    SELECT product_code, unit, increment_size, increment_price
    FROM product_catalog_units
    WHERE price_version = '2027' AND edition = 'standard' AND price_model = 'per_unit'
      AND increment_size > 0
    EXCEPT
    VALUES
      ('yingke',  'person',       1000::numeric, 3200::numeric),
      ('suifang', 'person',       1000::numeric, 1200::numeric),
      ('hegui',   'person',       1000::numeric, 2000::numeric),
      ('tingxie', 'person',       1000::numeric, 2800::numeric),
      ('huoke',   'shot',         2000::numeric, 3200::numeric),
      ('huoke',   'record',        100::numeric,  300::numeric),
      ('huoke',   'video_script',  500::numeric, 1500::numeric)
  ) AS diff;
  IF unit_mismatch > 0 THEN
    RAISE EXCEPTION '2027 按单位增量包与定稿 v1 §3.2 不一致：% 行', unit_mismatch;
  END IF;

  SELECT count(*) INTO mirror_mismatch
  FROM product_catalog
  WHERE price_version = '2027' AND edition = 'standard'
    AND (
      (product_code = 'yingke'  AND (increments <> '{"person":1000}'::jsonb OR increment_price <> 3200))
      OR (product_code = 'suifang' AND (increments <> '{"person":1000}'::jsonb OR increment_price <> 1200))
      OR (product_code = 'hegui'   AND (increments <> '{"person":1000}'::jsonb OR increment_price <> 2000))
      OR (product_code = 'tingxie' AND (increments <> '{"person":1000}'::jsonb OR increment_price <> 2800))
      OR (product_code = 'huoke'   AND (increments <> '{"shot":2000,"record":100,"video_script":500}'::jsonb
                                        OR increment_price <> 300))
    );
  IF mirror_mismatch > 0 THEN
    RAISE EXCEPTION '2027 价目单值 JSONB 镜像与按单位价目不一致：% 行', mirror_mismatch;
  END IF;
END $$;
