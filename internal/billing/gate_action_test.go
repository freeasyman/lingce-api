package billing

// 动作 → 产品 / 单位 / 计量方式的映射表测试（第 2 批 G01-G12）。
//
// 这些断言是「第 3 批扣费点」的前置契约：扣费入口按 action_code 调 gate，
// 映射表错一个单位就是「口播稿扣了篇文章」这类漏账，所以用测试把表钉死。

import (
	"testing"
)

// sixProductCodes 是本次切换的六个产品（客户总监 kehu 另案，不在 gate 表里）。
var sixProductCodes = []string{"yingke", "suifang", "hegui", "tingxie", "huoke"}

func TestGateActionTableCoversProducts(t *testing.T) {
	byProduct := make(map[string][]GateAction, len(sixProductCodes))
	for _, action := range GateActions() {
		byProduct[action.ProductCode] = append(byProduct[action.ProductCode], action)
	}
	for _, code := range sixProductCodes {
		if len(byProduct[code]) == 0 {
			t.Fatalf("产品 %s 没有任何 gate 动作（第 3 批的扣费点会没有闸门可调）", code)
		}
	}
	if len(byProduct) != len(sixProductCodes) {
		t.Fatalf("gate 表里出现了六产品之外的产品：%v", byProduct)
	}
	// 客户总监另案，不能出现在表里（它的 person/hour 与四产品共用键，混进来会拆掉它的额度闸门）。
	if _, ok := byProduct["kehu"]; ok {
		t.Fatal("客户总监（kehu）本轮不动，不应出现在 gate 映射表")
	}
}

func TestGateActionUnitsAndMetering(t *testing.T) {
	want := []struct {
		code     string
		product  string
		unit     string
		metering GateMetering
	}{
		{"deal.analysis", "yingke", UnitPerson, GateMeteringPerAction},
		{"followup.analysis", "suifang", UnitPerson, GateMeteringPerAction},
		{"compliance.check", "hegui", UnitPerson, GateMeteringPerAction},
		{"emr.visit", "tingxie", UnitPerson, GateMeteringPerAction},
		{"content.image.generate", "huoke", UnitShot, GateMeteringPerOutput},
		{"content.article.generate", "huoke", UnitRecord, GateMeteringPerOutput},
		{"content.script.generate", "huoke", UnitVideoScript, GateMeteringPerOutput},
	}
	for _, item := range want {
		action, ok := GateActionOf(item.code)
		if !ok {
			t.Fatalf("动作 %s 未登记", item.code)
		}
		if action.ProductCode != item.product || action.Unit != item.unit || action.Metering != item.metering {
			t.Fatalf("动作 %s 映射不对: %+v", item.code, action)
		}
		if item.metering == GateMeteringPerAction && action.DefaultAmount != "1" {
			t.Fatalf("人次型动作 %s 的默认扣量应为 1 人次，实际 %s", item.code, action.DefaultAmount)
		}
	}

	// 白送动作：只查开通+有效期，不扣额度；归属 huoke。
	for _, code := range []string{"content.insight", "content.ai_visibility", "emr.quality"} {
		action, ok := GateActionOf(code)
		if !ok {
			t.Fatalf("白送动作 %s 未登记", code)
		}
		if action.Metering != GateMeteringFree || action.Unit != "" {
			t.Fatalf("白送动作 %s 不应有计费单位: %+v", code, action)
		}
		if code == "content.insight" || code == "content.ai_visibility" {
			if action.ProductCode != "huoke" {
				t.Fatalf("白送动作 %s 应归属 huoke（未开通 huoke 时 gate 拒绝），实际 %s", code, action.ProductCode)
			}
		}
	}
	// 别名/口语化动作码能命中同一行。
	for alias, canonical := range gateActionAliases {
		action, ok := GateActionOf(alias)
		if !ok {
			t.Fatalf("别名 %s 未解析", alias)
		}
		if action.Code != canonical {
			t.Fatalf("别名 %s 应解析为 %s，实际 %s", alias, canonical, action.Code)
		}
	}
	if _, ok := GateActionOf("content.unknown"); ok {
		t.Fatal("未登记的动作不应被解析")
	}
}

func TestContentFormBillingUnit(t *testing.T) {
	cases := map[string]string{
		"article":    UnitRecord,
		// 最终口径（2026-12-14）：图类 form 文字白送、只按图扣。
		"xhs_note":   UnitShot,
		"moments":    UnitShot,
		"poster":     UnitShot,
		"script":     UnitVideoScript,
		"storyboard": UnitVideoScript,
		// D12：图文笔记并进「张图片」，文字不额外计费。
		"graphic":          UnitShot,
		"shot":             UnitShot,
		"image":            UnitShot,
		"STORYBOARD_IMAGE": UnitShot,
	}
	for form, want := range cases {
		got, ok := ContentFormBillingUnit(form)
		if !ok || got != want {
			t.Fatalf("form %q 应映射到 %s，实际 %q ok=%v", form, want, got, ok)
		}
	}
	if _, ok := ContentFormBillingUnit("video"); ok {
		t.Fatal("未登记的 form 不应被猜成某个单位")
	}
	// 映射必须与动作表共用同一份表，避免两处漂移。
	action, _ := GateActionOf("content.form.generate")
	for form, unit := range gateContentFormUnits {
		if action.FormUnits[form] != unit {
			t.Fatalf("form %s 在动作表与 form 映射里不一致", form)
		}
	}
}

// TestResolveGateDemandRules 覆盖 items 的三种形态：缺省 1 人次、按产出数量、白送必须为空。
func TestResolveGateDemandRules(t *testing.T) {
	deal, _ := GateActionOf("deal.analysis")
	demand, err := resolveGateDemand(1, deal, UnitPerson, nil)
	if err != nil || len(demand) != 1 || demand[0].unit != UnitPerson || demand[0].cents != 100 {
		t.Fatalf("人次型不传 items 应默认 1 人次: %+v, %v", demand, err)
	}

	image, _ := GateActionOf("content.image.generate")
	demand, err = resolveGateDemand(1, image, UnitShot, []DeductItem{{Unit: UnitShot, Amount: 5}})
	if err != nil || len(demand) != 1 || demand[0].cents != 500 {
		t.Fatalf("交付型应按产出数量算需求: %+v, %v", demand, err)
	}
	if _, err := resolveGateDemand(1, image, UnitShot, nil); err == nil {
		t.Fatal("交付型不传 items 应报错（不能默认 1）")
	}
	if _, err := resolveGateDemand(1, image, UnitShot, []DeductItem{{Unit: UnitRecord, Amount: 1}}); err == nil {
		t.Fatal("交付型传了不属于该动作的单位应报错")
	}

	insight, _ := GateActionOf("content.insight")
	if _, err := resolveGateDemand(1, insight, "", nil); err != nil {
		t.Fatalf("白送动作 items=[] 应通过: %v", err)
	}
	if _, err := resolveGateDemand(1, insight, "", []DeductItem{{Unit: UnitShot, Amount: 1}}); err == nil {
		t.Fatal("白送动作传 items 应报错（防止误把收费动作当白送）")
	}

	// 人次只允许整数（缺口 #11：不允许 0.33 人次）。
	if _, err := resolveGateDemand(1, deal, UnitPerson, []DeductItem{{Unit: UnitPerson, Amount: 0.5}}); err == nil {
		t.Fatal("0.5 人次应被拒绝")
	}
}
