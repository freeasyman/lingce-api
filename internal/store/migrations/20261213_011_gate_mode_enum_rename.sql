-- 2027 定价切换 · 第 2 批（删除旧口径）：把 gate_mode 的枚举从「查不查额度」改成「怎么计量」。
--
-- 旧枚举 subscription_only / quota 的问题是名字直接描述「查不查额度」，与第四轮口径
-- （所有产品都查开通+有效期+额度，gate_mode 只决定计量方式）相反，代码里到处要写注释解释。
-- 新枚举：
--   per_action  人次型：一次动作扣 1 人次（yingke / suifang / hegui / tingxie）
--   per_output  交付型：按实际产出数量扣（huoke 三件套）
--
-- 旧值只在本次迁移里转换一次，之后代码与接口只出现 per_action / per_output。
-- 幂等：重复执行不会改变结果。

ALTER TABLE product_catalog DROP CONSTRAINT IF EXISTS product_catalog_gate_mode_check;

UPDATE product_catalog
SET gate_mode = CASE gate_mode
                    WHEN 'quota' THEN 'per_output'
                    WHEN 'subscription_only' THEN 'per_action'
                    ELSE gate_mode
                END,
    updated_at = NOW()
WHERE gate_mode IN ('quota', 'subscription_only');

ALTER TABLE product_catalog ALTER COLUMN gate_mode SET DEFAULT 'per_output';

DO $$
BEGIN
  IF NOT EXISTS (
    SELECT 1 FROM pg_constraint WHERE conname = 'product_catalog_gate_mode_check'
  ) THEN
    ALTER TABLE product_catalog
      ADD CONSTRAINT product_catalog_gate_mode_check
      CHECK (gate_mode IN ('per_action', 'per_output'));
  END IF;
END $$;

-- 自检：2027 标准档五个产品的计量口径必须与动作映射表一致。
DO $$
DECLARE
  wrong_count integer;
BEGIN
  SELECT count(*) INTO wrong_count
  FROM product_catalog
  WHERE price_version = '2027'
    AND edition = 'standard'
    AND (
      (product_code IN ('yingke', 'suifang', 'hegui', 'tingxie') AND gate_mode <> 'per_action')
      OR (product_code = 'huoke' AND gate_mode <> 'per_output')
    );
  IF wrong_count > 0 THEN
    RAISE EXCEPTION '2027 价目的 gate_mode 与动作映射不一致：% 行', wrong_count;
  END IF;
END $$;
