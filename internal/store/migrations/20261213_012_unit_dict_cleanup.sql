-- 2027 定价切换 · 第 2 批（删除旧口径）：单位字典只保留现在真正在用的单位。
--
-- 删除内容：
--   · round（轮质控）与 prompt（题次）从字典里删除——它们已整体退休
--     （质控并入人次接诊、AI 诊断白送），代码里不再有定义、校验、展示；
--     历史额度行与历史流水仍保留它们的字符串，那是归档数据，不再被读取为「可用单位」。
--   · is_legacy 列删除——不再有「旧单位只读」这个概念：不在 Units 里的单位就不在字典里，
--     不需要再用一个布尔标记区分。
--
-- 保留 hour：客户总监（kehu）另案仍按小时计费，它的价目表与字典里都还有 hour。
--
-- product_entitlements.unit 的 CHECK 白名单**不缩窄**：历史行里仍有 hour/round/prompt，
-- 缩窄会让老数据无法通过约束校验；白名单是「归档数据的合法取值」，不是「可写单位表」。
--
-- 幂等：重复执行不会改变结果。

DELETE FROM billing_unit_dict WHERE unit_key IN ('round', 'prompt');

UPDATE billing_unit_dict SET label = '小时（客户总监）', updated_at = NOW()
WHERE unit_key = 'hour' AND label = '小时';

ALTER TABLE billing_unit_dict DROP COLUMN IF EXISTS is_legacy;

-- 自检：字典只能有 5 个键（person/shot/record/video_script/hour）。
DO $$
DECLARE
  dict_count integer;
  bad_count  integer;
BEGIN
  SELECT count(*) INTO dict_count FROM billing_unit_dict;
  IF dict_count <> 5 THEN
    RAISE EXCEPTION '单位字典应剩 5 个键，实际 % 个', dict_count;
  END IF;
  SELECT count(*) INTO bad_count FROM billing_unit_dict
  WHERE unit_key NOT IN ('person', 'shot', 'record', 'video_script', 'hour');
  IF bad_count > 0 THEN
    RAISE EXCEPTION '单位字典出现已删除的单位：% 行', bad_count;
  END IF;
END $$;
