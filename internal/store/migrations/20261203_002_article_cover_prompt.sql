-- 公众号文章封面/内图的图位约定写进提示词：
--   第 1 条 = 封面（2.35:1 横版，标题与主体放中间安全区）
--   其余按章节顺序 = 内图（4:3）
-- 不改这条约定，模型不知道哪一条是封面，会把封面当普通内图写。

UPDATE recording_analysis_prompts
SET user_prompt_template = replace(
      user_prompt_template,
      '【图位数量】{{count}}',
      '【图位数量】{{count}}
【图位约定】article（公众号文章）：第 1 条提示词是封面（2.35:1 横版，标题与主体放在中间安全区，左右留边，避免分享时被裁成 1:1 切掉），其余按章节顺序是内图（4:3）；graphic/moments/poster 图位之间无特殊顺序。'),
    updated_at = now()
WHERE code = 'content_style_prompts'
  AND user_prompt_template NOT LIKE '%【图位约定】%';
