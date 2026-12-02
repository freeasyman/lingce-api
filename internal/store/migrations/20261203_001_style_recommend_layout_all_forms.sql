-- 版式全集规则：图文/文章/海报/朋友圈都要给版式（候选集里有版式就必填），
-- 只有分镜/口播（候选集无版式）才允许为空。
-- 背景：formUsesLayout 已放开到四个单图形式，但 DB 里的推荐提示词仍写着
-- "海报/朋友圈的 layout 必须为空字符串"，导致推荐返回空版式 → 解析退回自动。

UPDATE recording_analysis_prompts
SET user_prompt_template = replace(
      replace(
        replace(user_prompt_template,
          '【形式】{{form}}（poster=海报 / card=图文卡 / moments=朋友圈）',
          '【形式】{{form}}（graphic=图文卡 / article=公众号文章 / poster=知识海报 / moments=朋友圈 / script=口播稿 / storyboard=分镜）'),
        '2. 海报/朋友圈的 layout 必须为空字符串；图文卡必须给 layout；',
        '2. graphic（图文卡）/ article（文章）/ poster（海报）/ moments（朋友圈）必须给 layout，且必须来自【版式候选】；只有候选集里没有【版式候选】时（分镜/口播）才允许 layout 为空字符串；'),
      '"layout":"版式编号或空字符串"',
      '"layout":"版式编号（有版式候选时必填）"'),
    updated_at = now()
WHERE code = 'content_style_recommend'
  AND user_prompt_template LIKE '%海报/朋友圈的 layout 必须为空字符串%';
