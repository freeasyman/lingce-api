-- 2027 定价切换 · 第 2 批：把听写病历的 gate 口径改回「人次型」（per_action）。
--
-- 注意：本文件写入的是旧枚举值，随后的 20261213_011 会把整表枚举改成
-- per_action / per_output（本文件只负责把听写从交付型改回人次型）。
--
-- 背景：20261213_009 按当时的工单把听写写成 gate_mode='quota'（交付型，查单位额度）。
-- 2026-12-13 第四轮口径（工单 §14 之后的口径修正）已改为：
--   所有产品都查【开通 + 有效期 + 额度】；gate_mode 只决定计量方式——
--   per_action 人次型：yingke / suifang / hegui / tingxie（一次动作扣 1 人次）
--   per_output 交付型：huoke 三件套（按实际产出数量扣）
-- 因此 tingxie 的计量方式是 per_action，在现有枚举里对应 subscription_only。
--
-- 只改 2027 起的价目行；2026 及以前的历史价目是已审计的旧口径，保持原样（只读镜像）。
-- 幂等：重复执行不会改变结果；且本文件在 011 已应用后也能安全重放：
--   · UPDATE 只匹配仍处于旧交付型枚举（quota）的行——011 已把整表改成 per_action/per_output
--     后，听写行是 per_action，不再回写旧枚举（否则会撞 011 加的 CHECK）；
--   · 自检同时接受旧枚举（011 之前重放）与新枚举（011 之后重放）。

UPDATE product_catalog
SET gate_mode = 'subscription_only',
    updated_at = NOW()
WHERE product_code = 'tingxie'
  AND price_version = '2027'
  AND gate_mode = 'quota';

-- 反向自检（供人工核对）：五产品在 2027 口径下的 gate_mode 应为
-- yingke/suifang/hegui/tingxie = 人次型（subscription_only / 011 改名后的 per_action），
-- huoke = 交付型（quota / 011 改名后的 per_output）。
DO $$
DECLARE
  wrong_count integer;
BEGIN
  SELECT count(*) INTO wrong_count
  FROM product_catalog
  WHERE price_version = '2027'
    AND edition = 'standard'
    AND (
      (product_code IN ('yingke', 'suifang', 'hegui', 'tingxie')
        AND gate_mode NOT IN ('subscription_only', 'per_action'))
      OR (product_code = 'huoke' AND gate_mode NOT IN ('quota', 'per_output'))
    );
  IF wrong_count > 0 THEN
    RAISE EXCEPTION '2027 价目的 gate_mode 与动作映射不一致：% 行', wrong_count;
  END IF;
END $$;
