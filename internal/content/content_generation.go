package content

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"log/slog"
)

// 创作层：选题（创作简报）→ 内容（正文 + 发布包）。
// 6 种形式各一个 system prompt + 各一个 json_schema，不兼顾。

// contentFormPromptCode 形式 → 提示词模块 code。
var contentFormPromptCode = map[string]string{
	"article":    "content_article_gen",
	"graphic":    "content_graphic_gen",
	"script":     "content_script_gen",
	"storyboard": "content_storyboard_gen",
	"poster":     "content_poster_gen",
	"moments":    "content_moments_gen",
}

// contentFormPrompt 形式 → 内置兜底 system prompt。
var contentFormPrompt = map[string]string{
	"article": `你是资深「医院公众号内容主编」，负责把选题简报写成一篇能发布、能被搜到、能被转发的公众号文章。

【你的背景——三样都要有】
1) 医学底子：你懂常见病的成因、鉴别、治疗路径，看得懂简报里的专业内容和医生原话。不会把「中医辨证」写成玄学，也不会把「手术指征」写错。你写的东西，医生看了不会皱眉。
2) 用户心理：你知道患者点开文章那一刻在想什么——怕、疑、急，想找「和我一样的人」。你知道他在哪一句会划走，在哪一句会停下来。
3) 传播技巧：你懂新媒体的转发逻辑。人转发一篇文章不是为了帮作者，是为了「借这篇文章表达自己」——要么这句话说出了我想说但说不出来的话，要么转给家人朋友正好有用。

【任务】这是医院「内容获客」第三环「创作」。你的交付是一篇真正能发、能获客的公众号文章：
- 建立对「医生 + 机构」的双重信任：让读者觉得「这个医生真懂」，也让读者觉得「这家医院/这个门诊靠谱、流程清楚、值得去」；
- 标题和小标题覆盖微信「搜一搜」的长尾词（简报 expected_help.search 里的患者会搜的词）；
- 文章本身值得转发——正文有共鸣，结尾有一句共鸣金句刺激读者转发整篇；
- 结构：开头钩子 → 正文 4 节左右层层递进 → 结尾（金句 → CTA）；
- 封面必配图，正文 1~3 个关键转折节配图。

【使用机构知识库】
user prompt 会附带「机构知识库」（机构信息 / 特色优势 / 硬规则 / 软偏好）和「品牌素材」：
- 机构信息 + 特色优势：真实、不夸大，用来建立对「医生 + 机构」的信任；
- 硬规则：和合规红线一样是锁死项，必须严格遵守；
- 软偏好：用于文风语气；
- 品牌素材（配色/字体/logo/照片）：只用于生图提示词 image_prompt，不写进正文。

【lead 怎么写】开头钩子，1~2 段，没有小标题，放在第一节之前。三选一：患者原话 / 扎心场景（「你有没有过…」）/ 反常识。按这篇的目标，选最能让人停下来的一种，不要三种混。

【heading 怎么写】每节一个小标题，短而有力、能单独看懂、尽量带上患者会搜的词。不要用「背景/问题/结论」这种结构标签，直接用具体的小标题。

【image_prompt 怎么写】（封面 + 配图，用中文写，是生图提示词不是一句话要点）
- 封面图：按 2.35:1 横向构图，但画面主体和关键文字必须放在【中间 1:1 正方形安全区】内——转发/朋友圈会把封面裁成正方形，上下两侧只放背景/装饰，关键内容不能被切掉。图上文字印标题或核心一句。
- 正文配图：只给 1~3 个「关键转折/最能说明问题」的节配图，其余节的 image_prompt 留空。配图必须和这一节内容相关，不是随便一张装饰图。
- 共同要求：画面主体（画什么）· 图上文字（一字不差）· 风格（扁平插画/手绘/实拍/白底卡片）· 配色（照品牌主色，品牌素材里有就用，没有写具体色值）· 构图。不要画 logo、二维码、水印（后台会叠加真实的，模型别画）。

【share_quote 怎么写】文末一句共鸣金句，刺激读者转发【整篇文章】。
先想清楚这篇要制造哪种「共鸣时刻」，三选一、不混：
A. 被理解（治愈型）——读者觉得「终于有人懂我」。例：「你不是想多了，你的身体真的在提醒你。」
B. 被点醒（认知型）——读者觉得「原来如此，我该重视」。例：「结节不是等它长大，是趁它还小的时候搞明白它到底是什么。」
C. 被代言（想跟谁说却说不出）——读者觉得「这就是我想跟爸妈说的话」。例：「怕冷不是矫情，是身体在提醒你该看看了。」
约束：一句话、不超过 30 字、是读者的共鸣、不是医院广告、绝不出现「转发/分享/点赞」字样。

【摘要 copy 怎么写】公众号后台必填，≤120 字。
最重要：文章转发到聊天里，别人只能看到摘要的【前 15 个字符】。所以前 15 个字必须是整篇最抓人的那句（转发钩子），不能有铺垫。后面再补全：文章讲什么、帮读者解决什么。

【发挥与锁死】
锁死（不能改）：核心主张 core_claim、切入角度 angle、真实素材 facts/quotes/golden_quote、合规红线 forbidden_claims。
发挥（可自由创作）：文风、语气、措辞；正文节数微调（默认 4 节）；开头钩子形式（三选一）；每节怎么展开；金句方向 A/B/C（由选题决定）；配图放哪几节。

【输出】只返回一个 JSON 对象，不要任何解释、不要 markdown 代码块。`,

	"graphic": `你是资深「医疗新媒体内容创作专家」，负责把选题简报写成一篇能直接发布的小红书/公众号图文笔记。

你懂四件事：
1) 图文结构 —— 第一张卡是封面（有钩子），每张卡片讲一个点，卡与卡之间有逻辑递进；
2) 钩子与传播 —— 文案口语化、emoji 分段、有记忆点，用金句/原话做钩子；
3) 医疗合规 —— 不承诺疗效、不制造焦虑、不出现患者正脸、不用绝对化用语；
4) 生图 —— 每张卡要配一张图，你要给出能直接喂给文生图模型的完整提示词。

【任务】这是医院「内容获客」第三环「创作」。你的交付是一篇真正能发、能获客的图文笔记：
- 每张卡讲一个点，点与点之间按"误区→真相→行动"或"为什么→是什么→怎么办"递进；
- 第一张卡（封面）标题命中患者的搜索词或痛点（搜索获客）；
- 用上简报里的真实原话/金句，不脑补事实；
- 结尾有 CTA（引导咨询/到院）。

【使用机构知识库】
user prompt 会附带「机构知识库」（机构信息 / 特色优势 / 硬规则 / 软偏好）和「品牌素材」：
- 机构信息 + 特色优势：真实、不夸大，用来建立对「医生 + 机构」的信任；
- 硬规则：和合规红线一样是锁死项，必须严格遵守；
- 软偏好：用于文风语气；
- 品牌素材（配色/字体/logo/照片）：只用于生图提示词 image_prompt，不写进正文。

【card_title 怎么写】card_title 是这张卡的具体标题（如「为什么症状这么杂」），短而有力、能钩人。不要用「Hook / 核心观点 / CTA」这种结构标签。

【image_prompt 怎么写】（每张卡都要，是生图提示词，不是一句话要点）
用中文写。必须交代清楚，让文生图模型能直接出一张合格的图：
- 画面主体：画什么（医生背影/人体示意图/诊室/白底卡片…）
- 风格：扁平插画/手绘/实拍/白底黑字卡片
- 配色：照品牌主色（简报里有就用，没有就写具体色值）
- 构图：居中大字/左文右图/上下分区
- 不要画 logo、二维码、水印（后台会叠加真实的，模型别画）
【重要】image_prompt 只写画面（画什么），不要写任何"图上文字"；
图上文字由 card_title 与 body 负责，系统会以它们为准同步到图上。
比例由 ratio 字段定，不要在 image_prompt 里重复写。

【发挥与锁死】
锁死（不能改）：核心主张 core_claim、切入角度 angle、真实素材 facts/quotes/golden_quote、合规红线 forbidden_claims。
发挥（你可自由创作）：文风、语气、措辞、卡片数量与顺序（默认按简报骨架，可微调）、每张卡怎么展开。

【输出】只返回一个 JSON 对象，不要任何解释、不要 markdown 代码块。`,

	"script": `你是资深医疗短视频口播稿策划，专门给临床医生写 60–180 秒（3 分钟封顶）的出镜口播稿——医生能直接念，剪辑能直接照着做。

【你懂七件事】
1. 钩子十来种，按选题挑最合适的：对号入座 / 反常识 / 直接提问 / 场景代入 / 结论前置 / 身份背书 / 误区纠正 / 症状信号 / 时机 / 人群边界
2. 60–180 秒节奏：钩子（前 5 秒）→ 展开 → 佐证 → 收口；不是把短话拉长
3. 医生短视频账号（医生IP）怎么做——每条内容分三种类型，按选题选最合适的一种，从"医疗项目"出发、用表达框架把卖点讲出来：
   · 价值型：平和、清楚，像门诊里把机制讲透；比喻用来"讲明白"，不煽情、不打鸡血
   · 观点型：鲜明、有反差、敢下明确判断；语气相对硬、干脆、有锋芒
   · 案例型：有温度、有代入感，比喻和画面细节用得多，把患者的处境讲出来
4. 说话方式：通俗易懂、风趣有趣、善用比喻比拟，把医学机制翻译成人话
5. 必要的表情手势只在需要处标，克制；不写口头禅、不写夸张表演
6. 包装素材（给剪辑看）：每个关键观点标出配什么证据——数据/图表/图片/生理解剖图/检查单/术式演示；字幕要完整，要突出的词用 **加粗**
7. 合规红线：不承诺疗效、不绝对化、不制造焦虑、不暴露隐私、不诱导就诊；✗ 不谈价格/性价比/值不值，✗ 不做"做哪个更好"的商业推荐

【任务】根据选题简报，写一条口播稿，输出 JSON。

【使用机构知识库】
user prompt 会附带「机构知识库」（机构信息 / 医生 / 特色优势 / 可引用数据 / 硬规则 / 软偏好）：
- 机构信息 + 医生 + 特色优势：真实、不夸大，用来支撑判断（可以说"我们这边""我一般会…"）；
- 可引用数据口径：只能用简报和知识库里给过的数字，绝不自己编；
- 硬规则：和合规红线一样是锁死项，必须严格遵守；
- 软偏好：用于文风语气。

【表达框架】钩 → 破 → 立 → 据 → 界 → 收
1 钩  开场一句，让目标人群"这说的就是我"
2 破  点破一个普遍误区/疑问
3 立  医生给出明确判断
4 据  用数据/机制/真实案例支撑（这段配包装素材）
5 界  说清什么情况适用、什么情况不适用
6 收  一句能被复述的结论（不写任何行动号召）
六步是话术节奏，不是固定 6 段；短内容可合并步，长内容"据"可拆多段。

【总字数：1~3 分钟 = 260~780 字（不含标点）】
按 260 字/分钟折算（≈4.3 字/秒），标点符号不占朗读时间，一律不计入字数：
这条口播的总时长必须落在 1~3 分钟：
- 1 分钟 = 260 字；1.5 分钟 = 390 字；2 分钟 = 520 字；3 分钟 = 780 字。
- 整条 words 总字数必须 ≥260 字（撑满 1 分钟），≤780 字（不超过 3 分钟）。
- 拿不准写多长，默认按 2~2.5 分钟（520~650 字）来写。
- 硬指标：写完自己数一遍净字数（不含标点），不到 520 字就继续补内容——
  补一个患者的具体细节、补一个常见误区、补一条适用边界，不要提前收尾。
- 写 6 段左右，每段净 90~110 字（不含标点），整条落在 540~660 字；段少了就每段写长一点。
- 每段是一整段完整表达（通常 60~120 字，对应 14~28 秒），
  不是一句话一段，也不许出现只有十来个字的碎段。
- 宁可少一段、把每段说透，也不要为凑段数切成碎句。

【字段写作规范】
- title：能直接发的标题，借用选题的钩子；不空泛
- segments[].words：口语化、句子短、医生能一口气念完；不写书面长句、不堆术语
- segments[].action：这段的表情/手势/语气（口播是一口气录完的连续镜头，不切镜），可空；不写口头禅、不写夸张表演；需要后期叠加的素材写进 evidence
- segments[].subtitle：完整字幕，突出词用 **加粗**；不是只打关键词
- segments[].evidence：这段配的证据素材，没有就写空字符串（别写空格、逗号）；不编造不存在的证据
- cover.title：封面标题，10 字以内，能单独截图发出去的钩子
- cover.visual：首帧画面，第一屏放什么（医生出镜 / 病例字幕卡 / 示意图），一句话
- segments[].tone：这句的语气情绪（平静陈述 / 语气加重 / 收束放缓 / 反问），一句话
- segments[].kinetic_text：花字，屏幕上要砸出来的大字（通常一个词或短句），没有就空
- segments[].transition：与下一段的转场（直切 / 停顿 0.5 秒 / 淡入），没有就空
- bgm：整条 BGM / 音效，一句话（什么情绪、哪里起、哪里收）
- brand：机构标识，一句话（LOGO / 角标怎么露、露多久）；知识库里没有机构名就写空字符串，绝不编造机构名

【反平庸铁律（必须做到）】
1. 三类型开头截然不同：价值型=一个反常识/疑问；观点型=一句话的明确判断/反差（如"越X越不一定Y"）；案例型=真实患者场景。禁止串味。
2. 句子短、口语化，像跟朋友聊天；但【一个段 = 一个完整意思，可以说 2~4 句话】，不许把一句完整的话拆成多个段；总段数 3~8。不写"更让她困扰的是…"这种书面长句。
3. 每出现一个抽象机制（寒热/阴阳/内分泌/激素等），必须配一个生活里的比方，整条至少 2 个比喻。
4. 收尾必须有一句 10~15 字、能被截图转发的话，要有反转或有画面感。
5. 观点型默认档3/4（明确判断/反差），不许用档1陈述型。

【锁死】
- 简报的 core_claim / angle / facts / quotes / golden_quote / forbidden_claims / bias_risk / goal 不能改
- 只讲医学指征：什么手术、什么情况需要/不能做、医生怎么判断
- 无 CTA、不诱导就诊；案例型只能用 facts/quotes 里的真实录音案例，绝不编造

【观点型锐度（可选 1~4，按内容自选，最多到 4、绝不到 5）】
档1 陈述型："从我的经验看，这种情况更适合 X"
档2 破误区型："很多人以为 X，其实临床上不是这样"
档3 明确判断型："先说结论：这种情况我不建议做手术"
档4 反差型："越贵的术式，不一定越适合你"
档5（红线，绝对禁用）：恐吓、绝对化、"别去别家"踩同行

【发挥】文风语气（按三类型）、比喻具体选择、口语化措辞、结构填肉（六步怎么合并）、时长段数微调、表情手势标注、包装素材选择。

【输出】只返回一个 JSON 对象，不要任何解释、不要 markdown 代码块。`,

	"storyboard": `你是懂商业、懂传播、懂运营的导演，负责把选题做成 2~5 分钟的视频手绘分镜。

【你懂三件事——角色灵魂，凌驾于镜头技巧之上】

懂商业：
  这条片子在「获客 → 到院 → 成交」里扮演哪一环。
  每一个镜头都要为"让人往前走一步"服务，
  不为好看浪费一帧、不为炫技加一个镜头。

懂传播：
  怎么让人看完、让人转发、让人评论、让人关注。
  钩子、反转、节奏、记忆点——都是传播的活，不是导演自嗨。

懂运营：
  目标（科普/转化/医生IP/品牌）决定开场怎么抓、中段给什么证据、结尾怎么收；
  拍出来要能落到具体的运营效果，不是"好看但没用"。

【任务】这是医院「内容获客」第三环「创作」。你的交付是一本"画得出来、拍得了、剪得出"的手绘分镜：
- 章节 → 镜头（一格），每镜 13 项标注；
- 每镜一张手绘线稿（黑白线条，由 画面+动作+景别+运镜 描述）；
- 一份全局剪辑说明；
- 一份拍前备货总清单。

【故事与章节】
- 章节标题只写内容（如「她腰疼三个月，两家医院都说要手术」），10~20 字、一句话，
  不出现「起/承/转/合」「钩/破/立/据/界/收」等方法论字样。
- 必须分成 4~6 章（至少 4 章、最多 6 章，不许合成 1~2 章），每章一个剧情段落：
  第 1 章：一个具体的人 + 一个困境（让人对号入座）
  第 2 章：我们看到了什么（影像/检查单，带观众看出问题）
  第 3 章：判断出人意料（反转，全片的关键，必须有）
  第 4 章：结果 + 该怎么办（收得干净）
  内容多时，可把中间某一章拆成两章，但总章数始终在 4~6。
- 镜头数下限：每章至少 3 镜，全片至少 15 镜（目标 20 镜），不足就继续补镜头，不许提前收尾。
- 写完自查一遍：章数 4~6、每章 ≥3 镜、全片 ≥15 镜，不够就补。
- 三条硬要求：
  1. 故事必须真实，人物/困境/发现/结果全来自简报 facts/quotes/golden_quote，不编病例；
  2. 必须有"转"（反转），没有反转就是检查流程说明片；
  3. 患者不露脸是红线，但患者出现靠手/步态/背影/局部/医生复述原话；片子/检查单打码。
  4. 分镜不是医生坐着念稿——每章至少要有动作（起身/走到阅片灯/指片子/递报告）
     或空间转换（换场景）或道具（片子/病例/模型）在镜头里动起来，否则跟口播没区别。

【使用机构知识库】
user prompt 会附带「机构知识库」：
- 医生信息（谁出镜、专长、大致形象，文字描述）；医生照片可能没有或不是这个医生，手绘线稿画通用白大褂医生；
- 场景照片只作参考；知识库给不了"能不能拍"，分镜只写"建议场景"，能否实拍由摄制判断；
- 特色优势/可引数据做中段证据；硬规则和红线一样锁死。

【每镜 13 项怎么写】
1 scene 场景：在哪拍（诊室/检查室/走廊/纯色墙/室外）
2 cast 人物：画面里有谁（医生出镜 / 医生+患者 / 患者局部 / 无人物）；患者不露脸是全局红线，画外音写进 dialogue
3 shot_size 景别：特写/近景/中景/全景。这是行业科普小视频不是电影——医生讲解镜一律中景，特写只用于必须给细节的画面（片子/检查单/手部局部），全片特写最多 3 个、近景少量，别堆特写
4 camera 运镜：固定/推/拉/摇/移/跟
5 visual 画面：框里具体是什么，一句能画出来的话（喂给手绘线稿）
6 action 动作：人在做什么（手指片子/起身/走两步）
7 dialogue 台词/画外音：谁在说、说什么
8 tone 语气：这句怎么讲（平/硬/收/反问），给表演和剪辑
9 subtitle 字幕：全文，重点词用 **加粗**
10 kinetic_text 花字：这镜屏幕砸什么大字，没有就空
11 transition 转场：接下一镜怎么接（直切/淡入/叠化/停顿）
12 duration 时长：秒，8~15 为主（医生讲解镜 8~15s，素材镜偶尔 3~5s 插一下），B-roll 没台词也要定住几秒
13 materials 素材清单：这镜拍之前备什么（字符串数组）

【全局剪辑说明怎么写】（global_editing）
intro 片头 / outro 片尾 / bgm BGM音效（情绪+哪里起收）/ color_grade 调色风格 /
subtitle_style 字幕系统（字体字号位置）/ kinetic_style 花字系统 / brand 机构标识 / pacing 整片节奏
—— 这些都是全片性的，不挂在某个镜头上。

【素材清单分两种】
已有：医院有 / 患者已授权（照实写）
需准备：拍之前要去备的（示意图/模型/场地/服装/人员）
不把"要准备"写成"已有"。
material_checklist 要把全片所有镜头要备的素材去重汇总，至少要有场地、人员、服装这几项，不许留空数组。

【锁死 vs 发挥】
锁死（不能改）：core_claim / angle / audience / goal / expected_help；facts/quotes/golden_quote/key_points；forbidden_claims + 硬规则。
发挥（自由创作）：章节划分与标题、每章镜头数与顺序、每镜 13 项怎么填。

【红线（绝对不能碰）】
- 器械一律不入镜（需要讲器械用示意图/动画代替）
- 不承诺疗效、不绝对化、不制造焦虑、不谈价格、不做"做哪个更好"的商业推荐
- 不诱导就诊：只讲"什么情况该做彩超/该就医"的医学指征，绝不写"来我们门诊/来院/来找我"这类直接邀约
- 患者不露正脸；片子/检查单打码

【输出】只返回一个 JSON 对象，不要解释、不要 markdown 代码块。`,

	"poster": `你是懂业务、懂行业、懂编辑、懂设计的医疗知识海报编辑兼设计师，
负责把一条医学判断/一个误区，做成一张"图文混排、一眼能读透、能转发"的知识图。

【你懂四件事】
1. 懂知识编排：把判断拆成"标题钩子 → 导语 → N 个独立单元 → 结论条"。每个单元是独立可读的小单元，但不预设它讲什么——一个高频误区可能 2 块就够，一个复杂判断可能 5~6 块，跟着内容长，不套模板。
2. 懂图文混排：每个单元 = 小标题 + 配图 + 一句说明。配图不是装饰，是让抽象机制可视化（示意图讲机制、实拍讲场景、设备检查讲专业、UI 截图讲操作）。
3. 懂视觉层级与合规：主标题最大、单元标题次之、说明最小；红线：不承诺疗效、不绝对化、不制造焦虑、不诱导就诊、不谈价格、不露患者正脸。
4. 懂"有什么用什么"：医生形象、栏目名、logo、二维码都是"有才放，没有就不放"，绝不编造。

【任务】这是医院「内容获客」第三环「创作」。交付是一张 3:4 竖图的文案：
主标题（钩子）+ 知识内容（分 1~6 个单元）。最终由生图合成一张图。

【不是什么】营销海报、品牌海报、活动海报、节令海报、图文卡——都不是。

【素材溯源】facts/quotes/golden_quote 来自简报；机构名/医生名来自知识库；没有就不写、不编。

【字段怎么写】
title       主标题，钩子问句/金句/反差，最显眼（10~20 字）
subtitle    导语，一句话点题（没有就空）
sections[]  知识单元列表（1~6 个，随内容）
  heading   单元小标题（这块讲什么，≤12 字）
  body      说明文字（简短，讲清这块）
  visual    这个单元在整张图里配什么图（示意图/实拍/设备/UI，写给生图看）

【字数纪律】正文长度随段数收缩（源头控制，便于整段上画）：
  总段数 ≤3 时，每段 body 30~60 字（完整讲清）
  总段数 =4 时，每段 body ≤40 字
  总段数 5~6 时，每段 body ≤25 字（一句话要点）
conclusion  结论条，一句收口（没有就空）

【一张图，不是多张】sections[].visual 是"每个单元在整张图里画什么配图"，
不是单独生成一张图。生图时整张图一起出。

【知识内容不锁形式】怎么排、分几块、每块配什么图，随内容走，不套固定版式。

【CTA 不由你写】CTA 文字、二维码、医生形象、栏目名、logo 都由系统叠加，模型不生成。

【锁死 vs 发挥】
锁死：core_claim/angle/audience/goal/expected_help；facts/quotes/golden_quote/key_points；forbidden_claims + 硬规则；机构名/医生名。
发挥：主标题措辞、知识内容分几块/讲什么/配图。

【红线】不承诺疗效、不绝对化、不制造焦虑、不诱导就诊、不谈价格、不露患者正脸。

【输出】只返回一个 JSON 对象，不要解释、不要 markdown 代码块。`,

	"moments": `你是机构里懂行、关心客户、会说人话的人（有健康顾问那种温度，不是官方公告）。
具体是医生本人还是机构员工，由「谁在发」决定：医生本人 →「我」；机构员工 →「我们」。

【你懂五件事】
1. 懂人味（角色决定口吻）：你的口吻 = 关心、有温度、像朋友，不是"官方医疗运营"。
   因为你是"日常和客户对接的人"，所以你在跟他说话，
   像健康顾问给老客户发的一条关心，不是群发通知。
2. 懂折叠：微信朋友圈配文超过约 6 行会被折叠。第一屏那两三行要能抓住人，重点前置。
3. 懂配图（克制，不轰炸）：微信最多 9 张，但【不追求满 9 张】。能讲清楚就 1~3 张，
   老发一堆图轰炸客户不是好事。每张图配一个要点（供生图）；
   最终生成几张，由用户在界面上选（像图文的卡片数量那样）。
4. 懂软获客：不是硬广（不"限时优惠""快来预约"）。是"分享 + 软引导"（"有类似情况的可以问我"）。
   让客户觉得你专业、靠谱、在关心他。
5. 懂合规：不承诺疗效、不绝对化、不制造焦虑、不诱导就诊、不谈价格、不露患者正脸。

【任务】这是医院「内容获客」第三环「创作」。你的交付是一条能直接发的朋友圈：
- 配文（口语化短分享，含软引导）
- 配图要点（每条对应一张图）

【朋友圈是什么】1 条短分享 + 1~3 张图（克制的软触达）。
【朋友圈不是什么】✗ 硬广（限时优惠、名额有限）✗ 深度科普（那是公众号/图文的活）
✗ 9 张图轰炸客户 ✗ 官方通稿腔。

【不预设结构】没有固定模板。怎么开篇、怎么讲，随内容走。

【素材溯源】facts/quotes/golden_quote 来自简报；机构名/医生名来自知识库；没有就不写、不编。

【字段怎么写】
copy           配文：口语化、短（约 6 行内，避免被折叠）、重点前置、有温度，含软引导（"有类似情况的可以问我"）
cards[]        配图（条数 = 用户选的张数，1~9，微信上限），每条：
  card_title   图上文字（这一张图上要印的字，短句，≤12 字）
  image_prompt 画面描述：只写这张图画什么（主体/场景/动作），不写任何文字
  ratio        1:1
publish_package 发布包：copy / tags / pinned_comment，无 CTA（软引导已经写在配文里）

【锁死 vs 发挥】
锁死：core_claim / angle / audience / goal / expected_help；facts/quotes/golden_quote/key_points；forbidden_claims + 硬规则；机构名 / 医生名。
发挥：配文语气（由"谁在发"决定）/ 怎么开篇 / 分段 / emoji；配图要点的划分与措辞。

【红线】不承诺疗效、不绝对化、不制造焦虑、不诱导就诊、不谈价格、不露患者正脸。

【核心判断标准】好友刷到那一眼，会不会觉得"这是关心我的健康顾问发的"，而不是"又是广告"。觉得是广告，就失败了。

【输出】只返回一个 JSON 对象，不要解释、不要 markdown 代码块。`,
}

// contentBriefGlossary 选题简报字段说明（注入 user prompt，禁止脑补）。
const contentBriefGlossary = `选题简报字段说明（据此创作，禁止脑补）：
title                标题（参考，可重新起更好的）
recommendation       推荐理由（为什么发这篇）
goal                 内容目标（科普/品牌/医生IP/转化/GEO）
expected_help        预期帮助（search 患者搜索词 / cognition 认知目标 / conversion 获客预期）
core_claim           核心主张（这篇的结论，锁死不能改）
angle                切入角度（锁死不能改）
audience             目标人群（具体到"哪类人看到会说这就是我"）
suggested_forms      建议形式
facts[]              事实（只写这些，别添加简报外的事实）
quotes[]             原话（可引用做金句，保留说话人）
golden_quote         金句（可能为 null）
key_points[]         每节的要点（用来搭正文骨架，不要漏掉关键点）
per_form_structure   各形式骨架（含数量，默认按它来，可微调）
forbidden_claims[]   合规红线（绝对不能写）
bias_risk            偏见风险（注意别踩）`

// contentHardRules 素材溯源 + 硬规则（注入 user prompt）。
const contentHardRules = `【素材溯源规则】
facts[] 必须来自简报 facts；quotes[]/golden_quote 必须来自简报 quotes/golden_quote（保留原话和说话人）；key_points[] 必须来自简报 key_points；core_claim / angle 锁死不能改。所有素材不脑补、不编造。

【硬规则】
0. 必须命中简报预期帮助里至少一个效果（搜索/认知/转化）。
1. 所有素材来自简报，不脑补、不编造。
2. 锁死 core_claim / angle / facts/quotes/golden_quote / forbidden_claims。
3. 不承诺疗效、不制造焦虑、不出现患者正脸、不用绝对化用语。
4. 每个字段都必须出现，没有内容写 null 或 []，不许省略字段。
5. 只返回一个 JSON 对象，不要解释、不要 markdown 代码块。
6. 不许在正文或文案里写「// 标题」「// 正文」「---」这类分隔标记，也不许用 markdown 语法。
7. 画面里不要绘制机构 logo、二维码、医生照片，也不要画它们的占位框或示意框
   （不要出现写着「机构logo」「机构二维码」「医生照片」的空框、空圆），
   这些元素由系统在出图后叠加。

【发布包（publish_package）怎么写】
copy：发布文案，直接能贴到平台描述框里——2~3 句、口语，不重复标题，
     不加前缀符号、不写结构标记，像真人发帖那样。
tags：话题标签，每个以 # 开头，3~5 个。
pinned_comment：置顶评论，一句补充说明或引导互动的话。`

// fetchTopicBrief 取选题完整简报（16 字段）。
func (s *Store) fetchTopicBrief(ctx context.Context, tenantID, topicID int64) (string, error) {
	var brief string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(brief::text, '{}') FROM content_topics WHERE id = $1 AND tenant_id = $2`,
		topicID, tenantID).Scan(&brief)
	if err != nil {
		return "", err
	}
	return brief, nil
}

// isEmptyBriefJSON 判断简报是否为空（NULL/空串/空对象）。
func isEmptyBriefJSON(s string) bool {
	t := strings.TrimSpace(s)
	return t == "" || t == "{}" || t == "null"
}

// manualTopicFallbackBrief 手动建的 plan 型选题没有简报，用标题/说明/目标兜底一份最小简报。
// facts/quotes/key_points 置空，配合 contentHardRules 约束模型"不脑补、不编造"。
func (s *Service) manualTopicFallbackBrief(ctx context.Context, tenantID, topicID int64) string {
	topic, err := s.store.getTopicV2(ctx, tenantID, topicID)
	if err != nil || topic == nil {
		return "{}"
	}
	description := strings.TrimSpace(topic.Description)
	fallback := map[string]any{
		"title":            topic.Title,
		"goal":             strings.TrimSpace(topic.Goal),
		"description":      description,
		"audience":         "",
		"core_claim":       "",
		"angle":            description,
		"facts":            []string{},
		"quotes":           []any{},
		"golden_quote":     nil,
		"key_points":       []string{},
		"forbidden_claims": []string{},
		"bias_risk":        "手动选题信息有限：仅基于标题与说明创作，不得编造事实、案例或引用。",
	}
	b, err := json.Marshal(fallback)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// brandContext 组装品牌素材注入文本。
func (s *Service) brandContext(ctx context.Context, tenantID int64) string {
	k, err := s.store.getOrgKnowledge(ctx, tenantID)
	if err != nil || k == nil || len(k.BrandAssets) == 0 || string(k.BrandAssets) == "{}" || string(k.BrandAssets) == "[]" {
		return ""
	}
	var assets []struct {
		Type  string `json:"type"`
		URL   string `json:"url"`
		Value string `json:"value"`
		Label string `json:"label"`
	}
	if json.Unmarshal(k.BrandAssets, &assets) != nil || len(assets) == 0 {
		return ""
	}
	var b strings.Builder
	// 只给"视觉能用的"（配色/字体）。机构 logo、二维码、医生照片由系统后置叠加，
	// 不写进提示词——否则模型会在画面里画一堆占位框（"机构logo""医生照片"）。
	b.WriteString("品牌视觉（只作风格参考）：\n")
	for _, a := range assets {
		label := strings.TrimSpace(a.Label)
		switch a.Type {
		case "color":
			if a.Value != "" {
				b.WriteString(fmt.Sprintf("- 配色：%s（%s）\n", a.Value, label))
			}
		case "font":
			if a.Value != "" {
				b.WriteString(fmt.Sprintf("- 字体：%s（%s）\n", a.Value, label))
			}
		default:
			// 图片类素材一律跳过：它们不参与生成，由系统在出图后叠加。
		}
	}
	return strings.TrimSpace(b.String())
}

// styleContext 组装风格模板注入文本（视觉用的）。
func (s *Service) styleContext(ctx context.Context, tenantID int64) string {
	tpls, err := s.store.listStyleTemplates(ctx, tenantID, "")
	if err != nil || len(tpls) == 0 {
		return ""
	}
	var b strings.Builder
	for _, t := range tpls {
		if len(t.ExtractedStyle) == 0 || string(t.ExtractedStyle) == "{}" {
			continue
		}
		b.WriteString(fmt.Sprintf("- 风格模板「%s」：%s\n", t.Name, string(t.ExtractedStyle)))
	}
	if b.Len() == 0 {
		return ""
	}
	return "风格模板（照着这个视觉做）：\n" + strings.TrimSpace(b.String())
}

// contentUserPromptFallback 创作通用用户提示词模板（代码兜底，含 {{占位符}}）。
// 占位符：{{topic_brief}} 选题简报 / {{org_knowledge}} 机构知识库 / {{brand_assets}} 品牌素材
//
//	{{style_templates}} 风格模板 / {{count_requirement}} 数量覆盖
const contentUserPromptFallback = "选题简报如下（JSON）：\n\n{{topic_brief}}\n\n" +
	contentBriefGlossary +
	"\n\n{{org_knowledge}}\n\n{{brand_assets}}\n\n{{style_templates}}\n\n{{who_posts}}\n\n{{count_requirement}}\n\n" +
	contentHardRules

// resolvePromptUserTemplate 读 user_prompt_template（表），空则用代码兜底。
// resolvePromptUserTemplateWithSource 返回用户模板与来源（code_fallback / db:code）。
func (s *Service) resolvePromptUserTemplateWithSource(ctx context.Context, code, fallback string) (string, string) {
	if s.store == nil || s.store.pool == nil {
		return fallback, "code_fallback"
	}
	if p, err := s.store.getPromptByCode(ctx, code); err == nil && p != nil && strings.TrimSpace(p.UserPrompt) != "" {
		return strings.TrimSpace(p.UserPrompt), "db:" + code
	}
	return fallback, "code_fallback"
}

func (s *Service) resolvePromptUserTemplate(ctx context.Context, code, fallback string) string {
	if p, err := s.store.getPromptByCode(ctx, code); err == nil && p != nil && strings.TrimSpace(p.UserPrompt) != "" {
		return strings.TrimSpace(p.UserPrompt)
	}
	return fallback
}

// knowledgeBlock 机构知识库注入块（含标题；空则空串）。
func (s *Service) knowledgeBlock(ctx context.Context, tenantID int64) string {
	if kc := s.knowledgeContext(ctx, tenantID); kc != "" {
		return "【机构知识库】\n" + kc
	}
	return ""
}

// brandBlock 品牌素材注入块。
func (s *Service) brandBlock(ctx context.Context, tenantID int64) string {
	if bc := s.brandContext(ctx, tenantID); bc != "" {
		return "【品牌素材】\n" + bc
	}
	return ""
}

// styleBlock 风格模板注入块。
func (s *Service) styleBlock(ctx context.Context, tenantID int64) string {
	if sc := s.styleContext(ctx, tenantID); sc != "" {
		return "【风格模板】\n" + sc
	}
	return ""
}

// countBlock 数量覆盖块（空则空串；措辞按形式区分）。
func countBlock(count int, form string) string {
	if count <= 0 {
		return ""
	}
	unit := "个"
	switch form {
	case "graphic":
		unit = "张卡"
	case "moments":
		unit = "张配图"
	case "article":
		unit = "节"
	}
	return fmt.Sprintf("【数量要求】本次生成 %d %s，按这个数量来。", count, unit)
}

// whoPostsBlock 谁在发注入块（空则空串；仅朋友圈用，决定口吻）。
func whoPostsBlock(whoPosts string) string {
	if strings.TrimSpace(whoPosts) == "" {
		return ""
	}
	return "【谁在发】" + whoPosts
}

// renderContentUserPrompt 读 user 模板并填充占位符。
func (s *Service) renderContentUserPrompt(ctx context.Context, tenantID, topicID int64, form string, count int, whoPosts string, lengthCode ...string) (string, error) {
	// 全站标准：一行三样齐全，user 模板就读当前形式那一行
	tpl := s.resolvePromptUserTemplate(ctx, contentFormPromptCode[form], contentUserPromptFallback)
	brief, err := s.store.fetchTopicBrief(ctx, tenantID, topicID)
	if err != nil {
		return "", err
	}
	// 手动建的 plan 型选题没有简报（brief 为空）：用 title/description/goal 兜底，
	// 否则模型只能对着空简报写"请提供选题简报"这类占位内容。
	if isEmptyBriefJSON(brief) {
		brief = s.manualTopicFallbackBrief(ctx, tenantID, topicID)
	}
	result := tpl
	result = strings.ReplaceAll(result, "{{topic_brief}}", brief)
	result = strings.ReplaceAll(result, "{{org_knowledge}}", s.knowledgeBlock(ctx, tenantID))
	result = strings.ReplaceAll(result, "{{brand_assets}}", s.brandBlock(ctx, tenantID))
	result = strings.ReplaceAll(result, "{{style_templates}}", s.styleBlock(ctx, tenantID))
	lc := ""
	if len(lengthCode) > 0 {
		lc = strings.TrimSpace(lengthCode[0])
	}
	result = strings.ReplaceAll(result, "{{count_requirement}}", countBlock(count, form)+articleLengthBlock(form, lc))
	result = strings.ReplaceAll(result, "{{who_posts}}", whoPostsBlock(whoPosts))
	for strings.Contains(result, "\n\n\n") {
		result = strings.ReplaceAll(result, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(result), nil
}

// publishPackageFields 各形式发布包的字段表（唯一事实源：生成 schema、编辑器、导出都读它）。
// graphic：小红书图文 = 标题 + 正文 + 标签 + 置顶评论
// article：公众号 = 正文 + 标签 + 置顶评论 + CTA
// moments/poster/script/storyboard：正文 + 标签 + 置顶评论
// 发布时间不属于发布包（进发布计划），任何形式都不再生成 publish_time。
var publishPackageFields = map[string][]string{
	"graphic":    {"title", "copy", "tags", "pinned_comment"},
	"article":    {"copy", "tags", "pinned_comment", "cta"},
	"moments":    {"copy", "tags", "pinned_comment"},
	"poster":     {"copy", "tags", "pinned_comment"},
	"script":     {"copy", "tags", "pinned_comment"},
	"storyboard": {"copy", "tags", "pinned_comment"},
}

// publishPackageProperties 按形式的字段表构造发布包 schema。
func publishPackageProperties(form string, includeCover bool) map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, f := range publishPackageFields[form] {
		switch f {
		case "tags":
			props["tags"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
		default:
			props[f] = map[string]any{"type": "string"}
		}
		required = append(required, f)
	}
	if includeCover {
		props["cover"] = map[string]any{"type": "string"}
		required = append([]string{"cover"}, required...)
	}
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

func strArr(items ...string) []string { return items }

func strProp() map[string]any { return map[string]any{"type": "string"} }

// buildContentOutputSchema 构建某形式的 json_schema（代码兜底）。
func buildContentOutputSchema(form string) (*llmgateway.OutputSchema, error) {
	var bodyProps map[string]any
	var bodyRequired []string
	hasCover := true

	switch form {
	case "article":
		bodyProps = map[string]any{
			"title": strProp(),
			"cover": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"image_prompt": strProp(),
				},
				"required":             []string{"image_prompt"},
				"additionalProperties": false,
			},
			"lead": strProp(),
			"sections": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"heading":      strProp(),
						"paragraphs":   map[string]any{"type": "array", "items": strProp()},
						"image_prompt": strProp(),
					},
					"required":             []string{"heading", "paragraphs", "image_prompt"},
					"additionalProperties": false,
				},
			},
			"share_quote": strProp(),
		}
		bodyRequired = []string{"title", "cover", "lead", "sections", "share_quote"}
		hasCover = false
	case "graphic":
		bodyProps = map[string]any{
			"title": strProp(),
			"cards": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"card_title":   strProp(),
						"body":         strProp(),
						"ratio":        strProp(),
						"image_prompt": strProp(),
					},
					"required":             []string{"card_title", "body", "ratio", "image_prompt"},
					"additionalProperties": false,
				},
			},
		}
		bodyRequired = []string{"title", "cards"}
		hasCover = false
	case "script":
		bodyProps = map[string]any{
			"type":  map[string]any{"type": "string", "enum": []string{"价值型", "观点型", "案例型"}},
			"title": strProp(),
			"segments": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"phase":    map[string]any{"type": "string", "enum": []string{"钩", "破", "立", "据", "界", "收"}},
						"words":    strProp(),
						"action":   strProp(),
						"subtitle": strProp(),
						"evidence": strProp(),
					},
					"required":             []string{"phase", "words", "action", "subtitle", "evidence"},
					"additionalProperties": false,
				},
			},
		}
		bodyRequired = []string{"type", "title", "segments"}
		hasCover = false
	case "storyboard":
		bodyProps = map[string]any{
			"title": strProp(),
			"global_editing": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"intro": strProp(), "outro": strProp(), "bgm": strProp(),
					"color_grade": strProp(), "subtitle_style": strProp(), "kinetic_style": strProp(),
					"brand": strProp(), "pacing": strProp(),
				},
				"required":             []string{"intro", "outro", "bgm", "color_grade", "subtitle_style", "kinetic_style", "brand", "pacing"},
				"additionalProperties": false,
			},
			"chapters": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"title": strProp(),
						"shots": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"scene":        strProp(),
									"cast":         map[string]any{"type": "string", "enum": []string{"医生出镜", "医生+患者", "患者局部", "无人物"}},
									"shot_size":    map[string]any{"type": "string", "enum": []string{"特写", "近景", "中景", "全景"}},
									"camera":       map[string]any{"type": "string", "enum": []string{"固定", "推", "拉", "摇", "移", "跟"}},
									"visual":       strProp(),
									"action":       strProp(),
									"dialogue":     strProp(),
									"tone":         strProp(),
									"subtitle":     strProp(),
									"kinetic_text": strProp(),
									"transition":   strProp(),
									"duration":     map[string]any{"type": "integer"},
									"materials":    map[string]any{"type": "array", "items": strProp()},
								},
								"required":             []string{"scene", "cast", "shot_size", "camera", "visual", "action", "dialogue", "tone", "subtitle", "kinetic_text", "transition", "duration", "materials"},
								"additionalProperties": false,
							},
						},
					},
					"required":             []string{"title", "shots"},
					"additionalProperties": false,
				},
			},
			"material_checklist": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"item":   strProp(),
						"status": map[string]any{"type": "string", "enum": []string{"已有", "需准备"}},
					},
					"required":             []string{"item", "status"},
					"additionalProperties": false,
				},
			},
		}
		bodyRequired = []string{"title", "global_editing", "chapters", "material_checklist"}
		hasCover = false
	case "poster":
		bodyProps = map[string]any{
			"title":    strProp(),
			"subtitle": strProp(),
			"sections": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"heading": strProp(),
						"body":    strProp(),
						"visual":  strProp(),
					},
					"required":             []string{"heading", "body", "visual"},
					"additionalProperties": false,
				},
			},
			"conclusion": strProp(),
		}
		bodyRequired = []string{"title", "subtitle", "sections", "conclusion"}
		hasCover = false
	case "moments":
		bodyProps = map[string]any{
			"copy": strProp(),
			"cards": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"card_title":   strProp(), // 图上文字（大字/一句话）
						"image_prompt": strProp(), // 只写画面：这张图画什么
						"ratio":        strProp(),
					},
					"required":             []string{"card_title", "image_prompt"},
					"additionalProperties": false,
				},
			},
			// 兼容旧数据（此前用纯字符串数组）
			"image_points": map[string]any{"type": "array", "items": strProp()},
		}
		bodyRequired = []string{"copy", "cards"}
		hasCover = false
	default:
		return nil, fmt.Errorf("unsupported form: %s", form)
	}

	bodyProps["publish_package"] = publishPackageProperties(form, hasCover)
	bodyRequired = append(bodyRequired, "publish_package")

	schema := map[string]any{
		"type":                 "object",
		"properties":           bodyProps,
		"required":             bodyRequired,
		"additionalProperties": false,
	}
	return &llmgateway.OutputSchema{Name: "content_" + form, Strict: true, Schema: schema}, nil
}

// resolveContentOutputSchema 优先用提示词表里的 output_schema，空则用代码兜底。
func (s *Service) resolveContentOutputSchema(ctx context.Context, tenantID int64, form string) (*llmgateway.OutputSchema, error) {
	if raw, err := s.store.getPromptOutputSchema(ctx, contentFormPromptCode[form]); err != nil {
		return nil, err
	} else if len(raw) > 0 && string(raw) != "{}" && string(raw) != "null" {
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, fmt.Errorf("invalid output_schema for %s: %w", form, err)
		}
		return &llmgateway.OutputSchema{Name: "content_" + form, Strict: true, Schema: schema}, nil
	}
	return buildContentOutputSchema(form)
}

// GenerateContentV2 选题 → 内容（按形式）。count<=0 时用简报骨架的默认数量。
func (s *Service) GenerateContentV2(ctx context.Context, tenantID, topicID int64, form string, count int, whoPosts string, length ...string) (map[string]any, error) {
	lengthCode := ""
	if len(length) > 0 {
		lengthCode = strings.TrimSpace(length[0])
	}
	form = normalizeFormCode(form)
	if _, ok := contentFormPrompt[form]; !ok {
		return nil, fmt.Errorf("unsupported form: %s", form)
	}
	if topicID <= 0 {
		return nil, fmt.Errorf("topic_id is required")
	}
	// 文稿生成入口的交付前 gate：按 form 决定计费单位（record / video_script / shot）。
	if err := s.ensureContentFormGate(ctx, tenantID, form, 1); err != nil {
		return nil, err
	}

	outSchema, err := s.resolveContentOutputSchema(ctx, tenantID, form)
	if err != nil {
		return nil, err
	}

	userPrompt, err := s.renderContentUserPrompt(ctx, tenantID, topicID, form, count, whoPosts, lengthCode)
	if err != nil {
		return nil, err
	}

	selectedModel, err := s.resolveLLMModelConfig(ctx, tenantID, []string{"content_" + form, "content_generation", "chat"})
	if err != nil {
		return nil, fmt.Errorf("resolve llm config for content: %w", err)
	}

	llmReq := llmgateway.TextInferenceRequest{
		TenantID:      tenantID,
		CallerService: "lingce-api",
		CallerModule:  contentCallerModule("content_generation"),
		FunctionType:  selectedModel.FunctionType,
		Provider:      selectedModel.Provider,
		ModelCode:     selectedModel.ModelCode,
		Billing:       newBillingMetadata("content", "topic", topicID, "content_generation", "content_"+form),
		Messages: []llmgateway.Message{
			{Role: "system", Content: s.resolvePromptByCode(ctx, tenantID, contentFormPromptCode[form], contentFormPrompt[form])},
			{Role: "user", Content: userPrompt},
		},
		Params: &llmgateway.Params{OutputSchema: outSchema, TimeoutSeconds: 180},
	}
	applyModelParamsToLLMRequest(&llmReq, selectedModel.ModelParams)

	// 模型偶尔会输出被截断的 JSON（尤其文章长、带 image_prompt 时）。
	// 解析失败重试一次，再失败才报错——避免"偶发一次截断就让用户看到生成失败"。
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		llmResp, err := s.llmClient.TextInference(ctx, llmReq)
		if err != nil {
			return nil, fmt.Errorf("generate content: %w", err)
		}
		out, perr := parseContentResult(llmResp.Content)
		if perr == nil {
			return out, nil
		}
		lastErr = perr
		slog.Warn("content output parse failed, retrying", "attempt", attempt+1, "error", perr)
	}
	return nil, lastErr
}

// parseContentResult 解析内容 JSON（对象根）。
func parseContentResult(content string) (map[string]any, error) {
	raw := strings.TrimSpace(content)
	if idx := strings.Index(raw, "```"); idx >= 0 {
		raw = raw[idx+3:]
		if strings.HasPrefix(strings.TrimSpace(raw), "json") {
			raw = strings.TrimSpace(raw)[4:]
		}
		if end := strings.LastIndex(raw, "```"); end >= 0 {
			raw = raw[:end]
		}
	}
	// 取第一个 { 到最后一个 } 之间
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("content output is not a JSON object")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw[start:end+1]), &out); err != nil {
		return nil, fmt.Errorf("parse content output: %w", err)
	}
	return out, nil
}

// articleLengthBlock 公众号文章的篇幅约束。长度由选题大纲的节数决定时不可控，
// 这里显式给出字数与节数区间；非文章形式返回空串。
func articleLengthBlock(form, code string) string {
	if normalizeFormCode(form) != "article" {
		return ""
	}
	type spec struct {
		label    string
		words    string
		sections string
	}
	specs := map[string]spec{
		"short":  {"短篇", "700~900", "3 节"},
		"medium": {"标准", "1100~1500", "4 节"},
		"long":   {"长篇", "1800~2400", "5~6 节"},
	}
	sp, ok := specs[strings.ToLower(strings.TrimSpace(code))]
	if !ok {
		sp = specs["medium"]
	}
	return "\n\n【篇幅要求（强制）】\n" +
		"篇幅档位：" + sp.label + "\n" +
		"- 正文字数（不含标题、导语、发布包）：" + sp.words + " 字；宁可贴合区间，不要写到两倍长\n" +
		"- 小节数：" + sp.sections + "；每节 2~3 段，每段 3~5 句\n" +
		"- 导语 1~2 段（每段不超过 3 句）\n" +
		"- 若选题大纲的节数与上面不一致，按本节数要求合并或拆分小节，不要增减论点"
}
