-- 卡通画风预设（LX 组，4 款；LX 为自建组，避开 handraw 的 FG-001~025）—— dev 环境种子数据
-- 说明：reference_url 指向 dev OSS（lingce-test）里现生成的样张；
--      prod 上线前需在 prod bucket 生成/上传同样的 4 张样张，替换 URL 后再执行。
BEGIN;
INSERT INTO content_style_templates (tenant_id, level, industry, type, name, reference_url, extracted_style) VALUES
(0,'global','','style','圆润粘土3D卡通',
 'https://lingce-test.oss-cn-beijing.aliyuncs.com/content/card/1/20261202115438_844000.png',
 '{"code":"LX-001","group":"LX","name_en":"Soft Clay 3D Cartoon","traits":"圆润黏土质感、大眼萌系角色、柔和棚拍光、果冻高光与厚边、低饱和奶气配色、玩具般的体积感。","need_ref":false}'::jsonb),
(0,'global','','style','日系Q版诊疗漫画',
 'https://lingce-test.oss-cn-beijing.aliyuncs.com/content/card/1/20261202115602_535000.png',
 '{"code":"LX-002","group":"LX","name_en":"Japanese Chibi Manga","traits":"二头身Q版人物、大眼夸张表情、细线加网点阴影、大量留白、轻松吐槽的分镜感。","need_ref":false}'::jsonb),
(0,'global','','style','美式复古报纸漫画',
 'https://lingce-test.oss-cn-beijing.aliyuncs.com/content/card/1/20261202115737_598000.png',
 '{"code":"LX-003","group":"LX","name_en":"Vintage American Comic","traits":"粗墨线勾边、橡皮管四肢、半调网点、红黄黑三色、复古广告腔的扁平构图。","need_ref":false}'::jsonb),
(0,'global','','style','童趣蜡笔涂鸦',
 'https://lingce-test.oss-cn-beijing.aliyuncs.com/content/card/1/20261202115852_781000.png',
 '{"code":"LX-004","group":"LX","name_en":"Crayon Doodle Kids","traits":"蜡笔颗粒质感、歪扭手写线、糖果色明快平涂、儿童画比例、粗糙纸面留白。","need_ref":false}'::jsonb)
ON CONFLICT DO NOTHING;
COMMIT;
SELECT extracted_style->>'code', name FROM content_style_templates
WHERE tenant_id=0 AND type='style' AND extracted_style->>'group'='LX' ORDER BY 1;
