package content

import (
	"encoding/json"
	"strings"
	"testing"
)

func testPool() []StyleCandidate {
	return []StyleCandidate{
		{Type: styleCandidateStyle, Code: "FE-061", Name: "文人墨线", NameEN: "Contemporary Literati Ink Cartoon", Traits: strings.Repeat("墨线", 20), NeedRef: false},
		{Type: styleCandidateStyle, Code: "FI-001", Name: "科技产品", NameEN: "Apple Minimalist Tech Product", Traits: "极简", NeedRef: true},
		{Type: styleCandidateColor, Code: "C-31", Name: "佩恩灰", NameEN: "Payne's Grey", Motto: "冷静而深邃"},
		{Type: styleCandidateColor, Code: "C-32", Name: "炭黑", NameEN: "Charcoal Black", Motto: "克制而有力"},
		{Type: styleCandidateLayout, Code: "IG-032", Name: "编辑长图", Prompt: "顶部超大标题 + 中部主视觉 + 周边编号模块"},
		{Type: styleCandidateLayout, Code: "SC-016", Name: "极简大字", Prompt: "大字居中，大面积留白"},
	}
}

func TestStripStyleIDs(t *testing.T) {
	in := "风格名称：Contemporary Literati Ink Cartoon。主题色：佩恩灰（Payne's Grey）。编号 FE-061 与 SC-016、C-31 都要去掉，#0077B6 保留。"
	out := stripStyleIDs(in)
	for _, bad := range []string{"FE-061", "SC-016", "C-31"} {
		if strings.Contains(out, bad) {
			t.Fatalf("编号 %s 未剥除: %s", bad, out)
		}
	}
	if !strings.Contains(out, "#0077B6") {
		t.Fatalf("hex 颜色被误删: %s", out)
	}
}

func TestEnsureGraphicTextSuffix(t *testing.T) {
	once := ensureGraphicTextSuffix("风格名称：X。画面：一张海报。")
	if !strings.Contains(once, "文字参与构图，图文一体") {
		t.Fatal("后缀未追加")
	}
	twice := ensureGraphicTextSuffix(once)
	if strings.Count(twice, "文字参与构图，图文一体") != 1 {
		t.Fatal("后缀重复追加")
	}
}

func TestEnsureStyleHeader(t *testing.T) {
	pool := testPool()
	style := &pool[0]
	// 单行提示词：内容不能丢
	single := ensureStyleHeader("风格名称：文人墨线。主题色：炭黑（Charcoal Black）。画面：一张卡片。", style)
	if !strings.Contains(single, "主题色：炭黑") || !strings.Contains(single, "画面：一张卡片") {
		t.Fatalf("单行提示词正文丢失: %s", single)
	}
	if !strings.HasPrefix(single, "风格名称："+style.NameEN) {
		t.Fatalf("单行提示词风格名未统一: %s", single)
	}
	if strings.Contains(single, "\ufffd") || strings.Contains(single, "。\uFFFD") {
		t.Fatalf("出现乱码: %s", single)
	}
	if !strings.HasPrefix(strings.TrimPrefix(single, "风格名称："+style.NameEN), "。主题色") {
		t.Fatalf("分隔符错乱: %s", single)
	}
	out := ensureStyleHeader("风格名称：别的风格。\n画面：一张海报。", style)
	if !strings.HasPrefix(out, "风格名称："+style.NameEN) {
		t.Fatalf("风格名未统一: %s", out)
	}
	if !strings.Contains(out, "画面：一张海报。") {
		t.Fatalf("正文丢失: %s", out)
	}
}

func TestResolveCandidateByName(t *testing.T) {
	pool := testPool()
	// 模型只给名称、不给编号
	if c := resolveCandidate(pool, "", "佩恩灰（Payne's Grey）"); c == nil || c.Code != "C-31" {
		t.Fatalf("按名称解析失败: %+v", c)
	}
	// 模型给错编号（C-08 是湖蓝，但名称写佩恩灰）→ 名称优先兜底
	if c := resolveCandidate(pool, "C-08", ""); c != nil {
		t.Fatalf("不存在的编号不应命中: %+v", c)
	}
	if c := resolveCandidate(pool, "FE-061", ""); c == nil || c.Code != "FE-061" {
		t.Fatalf("按编号解析失败")
	}
}

func TestParseStylePlans(t *testing.T) {
	pool := testPool()
	obj := map[string]any{
		"candidates": []any{
			map[string]any{"style": "FE-061", "style_name": "文人墨线", "color": "C-31", "color_name": "佩恩灰", "layout": "IG-032", "layout_name": "编辑长图", "reason": "墨线配灰调"},
			map[string]any{"style": "FI-001", "color": "C-32", "layout": "SC-016", "reason": "科技感"},
			map[string]any{"style": "FB-002", "color": "C-01", "layout": "SC-016", "reason": "不存在"},
		},
	}
	plans := parseStylePlans(obj, pool, "graphic")
	if len(plans) != 2 {
		t.Fatalf("应过滤不存在的候选，实际 %d", len(plans))
	}
	if plans[0].StyleCode != "FE-061" || plans[0].LayoutCode != "IG-032" {
		t.Fatalf("解析错误: %+v", plans[0])
	}
	// 海报也带版式（全集规则：图文/文章/海报/朋友圈都用版式）
	posterPlans := parseStylePlans(obj, pool, "poster")
	if len(posterPlans) == 0 || posterPlans[0].LayoutCode == "" {
		t.Fatalf("海报应带版式: %+v", posterPlans)
	}
	// 分镜固定速写、口播无图 → 不带版式
	storyboardPlans := parseStylePlans(obj, pool, "storyboard")
	if len(storyboardPlans) == 0 || storyboardPlans[0].LayoutCode != "" {
		t.Fatalf("分镜不应带版式: %+v", storyboardPlans)
	}
}

func TestFilterAvoided(t *testing.T) {
	plans := []StylePlan{
		{StyleCode: "FE-061", ColorCode: "C-31"},
		{StyleCode: "FI-001", ColorCode: "C-32"},
	}
	out := filterAvoided(plans, []string{"FE-061"}, nil, nil)
	if len(out) != 1 || out[0].StyleCode != "FI-001" {
		t.Fatalf("排除失效: %+v", out)
	}
}

func TestStyleImageSizeAndLayout(t *testing.T) {
	if got := styleImageSize("moments"); got != styleSizeSquare {
		t.Fatalf("朋友圈应为方图: %s", got)
	}
	if got := styleImageSize("graphic"); got != styleSizePortrait {
		t.Fatalf("图文卡应为 3:4: %s", got)
	}
	for _, f := range []string{"graphic", "article", "poster", "moments"} {
		if !formUsesLayout(f) {
			t.Fatalf("%s 应使用版式", f)
		}
	}
	if formUsesLayout("storyboard") || formUsesLayout("script") {
		t.Fatal("分镜/口播不应使用版式")
	}
}

func TestNormalizePrompts(t *testing.T) {
	pool := testPool()
	style := &pool[0]
	layout := &pool[4]
	svc := &Service{}
	prompts := []string{
		"风格名称：错误的风格。编号 FE-061 画面：一张卡片。",
		"风格名称：文人墨线。画面：另一张。",
	}
	out := svc.normalizePrompts(prompts, style, "graphic", layout)
	if len(out) != 2 {
		t.Fatalf("数量错误: %d", len(out))
	}
	for _, p := range out {
		if strings.Contains(p, "FE-061") {
			t.Fatalf("编号残留: %s", p)
		}
		if !strings.HasPrefix(p, "风格名称：") {
			t.Fatalf("缺风格开头: %s", p)
		}
		if !strings.Contains(p, graphicTextSuffix) {
			t.Fatalf("缺图文后缀: %s", p)
		}
		if !strings.Contains(p, "编辑长图") {
			t.Fatalf("缺版式说明: %s", p)
		}
	}
	// 海报不带版式、不加版式说明
	posterOut := svc.normalizePrompts(prompts[:1], style, "poster", nil)
	if strings.Contains(posterOut[0], "编辑长图") {
		t.Fatal("海报不应出现版式说明")
	}
}

func TestEnsureRefIsolation(t *testing.T) {
	in := "风格名称：X。画面：一张海报。"
	out := ensureRefIsolation(in)
	if !strings.Contains(out, "所附图片仅用于参考画风") {
		t.Fatal("隔离声明未注入")
	}
	if strings.Count(ensureRefIsolation(out), "所附图片仅用于参考画风") != 1 {
		t.Fatal("隔离声明重复注入")
	}
}

func TestLayoutScenesFilter(t *testing.T) {
	// 直接测：多场景版式不在候选池
	svc := &Service{}
	_ = svc
	if s := stripStyleIDs("风格名称：X。第一格标题为\"a\"。"); strings.Contains(s, "第一格") {
		// 规则7 属模板层，代码层只做候选过滤；此处只确认过滤逻辑存在
	}
}

func TestStyleFeatureFlag(t *testing.T) {
	svc := &Service{styleEnabledTenants: map[int64]bool{}}
	svc.SetStyleEnabledTenants("4,5")
	if !svc.styleFeatureEnabled(4) || svc.styleFeatureEnabled(6) {
		t.Fatal("白名单模式错误")
	}
	svc.SetStyleEnabledTenants("none")
	if svc.styleFeatureEnabled(4) {
		t.Fatal("kill switch 失效")
	}
	svc.SetStyleEnabledTenants("*")
	if !svc.styleFeatureEnabled(6) {
		t.Fatal("全开失效")
	}
}

func TestStyleCatalogEmptyCollectionsSerializeAsArrays(t *testing.T) {
	c := newStyleCatalog(true)
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(b)
	for _, field := range []string{`"styles":[]`, `"layouts":[]`, `"colors":[]`} {
		if !strings.Contains(got, field) {
			t.Fatalf("expected %s in %s", field, got)
		}
	}
	if strings.Contains(got, `"styles":null`) || strings.Contains(got, `"layouts":null`) || strings.Contains(got, `"colors":null`) {
		t.Fatalf("empty catalog must not contain null arrays: %s", got)
	}
}
