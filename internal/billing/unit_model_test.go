package billing

import (
	"sort"
	"strings"
	"testing"
	"time"
)

// TestUnitDictionaryMatchesModel 校验 Go 侧单位字典与 2027 口径一致。
func TestUnitDictionaryMatchesModel(t *testing.T) {
	definitions := UnitDefinitions()
	if len(definitions) != 5 {
		t.Fatalf("单位字典应有 5 个键（person/shot/record/video_script + 客户总监的 hour），实际 %d", len(definitions))
	}
	keys := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		keys = append(keys, definition.Key)
	}
	wantKeys := []string{"person", "shot", "record", "video_script", "hour"}
	sort.Strings(keys)
	sort.Strings(wantKeys)
	if strings.Join(keys, ",") != strings.Join(wantKeys, ",") {
		t.Fatalf("单位键集合不对：%v", keys)
	}
	// model.go 的 Units（可写白名单）必须覆盖字典里的全部键，否则入库会撞约束。
	for _, definition := range definitions {
		if !IsValidUnit(definition.Key) {
			t.Fatalf("Units 缺少字典键 %s（会撞 product_entitlements_unit_check）", definition.Key)
		}
	}
	// round / prompt 已整体删除：不再有任何单位元数据，也不允许写入。
	for _, retired := range []string{"round", "prompt"} {
		if _, ok := UnitDefinitionOf(retired); ok {
			t.Fatalf("单位 %s 已删除，不应还有元数据", retired)
		}
		if IsValidUnit(retired) {
			t.Fatalf("单位 %s 已删除，不应还能写入", retired)
		}
	}

	cases := []struct {
		unit    string
		integer bool
		kind    string
	}{
		{"person", true, UnitKindPersonTime},
		{"shot", true, UnitKindCount},
		{"record", true, UnitKindCount},
		{"video_script", true, UnitKindCount},
		{"hour", false, UnitKindDuration},
	}
	for _, testCase := range cases {
		definition, ok := UnitDefinitionOf(testCase.unit)
		if !ok {
			t.Fatalf("缺少单位 %s", testCase.unit)
		}
		if definition.IntegerOnly != testCase.integer || definition.Kind != testCase.kind {
			t.Fatalf("%s 元数据不对: %+v", testCase.unit, definition)
		}
	}
	if UnitLabel("video_script") != "条视频脚本" {
		t.Fatalf("video_script 文案应为「条视频脚本」，实际 %q", UnitLabel("video_script"))
	}
}

// TestValidateCatalogUnitPricing2027 校验定价文 §3 的五产品价目全部自洽。
func TestValidateCatalogUnitPricing2027(t *testing.T) {
	cases := []struct {
		product string
		annual  string
		units   []CatalogUnit
	}{
		{
			product: "yingke", annual: "6000",
			units: []CatalogUnit{
				{Unit: "person", BaseQuota: "2000", UnitPrice: "3.0000", IncrementSize: "1000", IncrementPrice: "3200"},
			},
		},
		{
			product: "suifang", annual: "6000",
			units: []CatalogUnit{
				{Unit: "person", BaseQuota: "6000", UnitPrice: "1.0000", IncrementSize: "3000", IncrementPrice: "3600"},
			},
		},
		{
			product: "hegui", annual: "12000",
			units: []CatalogUnit{
				{Unit: "person", BaseQuota: "6000", UnitPrice: "2.0000", IncrementSize: "2000", IncrementPrice: "4000"},
			},
		},
		{
			product: "tingxie", annual: "16800",
			units: []CatalogUnit{
				{Unit: "person", BaseQuota: "6000", UnitPrice: "2.8000", IncrementSize: "2000", IncrementPrice: "5600"},
			},
		},
		{
			product: "huoke", annual: "11000",
			units: []CatalogUnit{
				{Unit: "shot", BaseQuota: "5000", UnitPrice: "1.6000", IncrementSize: "2000", IncrementPrice: "3200"},
				{Unit: "record", BaseQuota: "500", UnitPrice: "3.0000", IncrementSize: "100", IncrementPrice: "300"},
				{Unit: "video_script", BaseQuota: "500", UnitPrice: "3.0000", IncrementSize: "500", IncrementPrice: "1500"},
			},
		},
	}
	for _, testCase := range cases {
		if err := ValidateCatalogUnitPricing(testCase.product, Decimal(testCase.annual), testCase.units); err != nil {
			t.Fatalf("%s 的价目应自洽: %v", testCase.product, err)
		}
	}
}

// TestValidateCatalogUnitPricingRejects 校验三条硬规则：订阅价=Σ量×价、增量≥订阅、整数单位。
func TestValidateCatalogUnitPricingRejects(t *testing.T) {
	base := []CatalogUnit{
		{Unit: "person", BaseQuota: "2000", UnitPrice: "3.0000", IncrementSize: "1000", IncrementPrice: "3200"},
	}
	if err := ValidateCatalogUnitPricing("yingke", "6100", base); err == nil {
		t.Fatalf("订阅价与量×价不一致应报错")
	}

	cheapIncrement := []CatalogUnit{
		{Unit: "person", BaseQuota: "2000", UnitPrice: "3.0000", IncrementSize: "1000", IncrementPrice: "2900"},
	}
	if err := ValidateCatalogUnitPricing("yingke", "6000", cheapIncrement); err == nil {
		t.Fatalf("增量包单价低于订阅单价应报错（定价文 §1 ⑥）")
	}

	fractional := []CatalogUnit{
		{Unit: "person", BaseQuota: "2000.5", UnitPrice: "3.0000", IncrementSize: "1000", IncrementPrice: "3200"},
	}
	if err := ValidateCatalogUnitPricing("yingke", "6000", fractional); err == nil {
		t.Fatalf("人次基础量必须整数（缺口 #11）")
	}

	unknownUnit := []CatalogUnit{
		{Unit: "banana", BaseQuota: "1", UnitPrice: "1.0000"},
	}
	if err := ValidateCatalogUnitPricing("yingke", "1", unknownUnit); err == nil {
		t.Fatalf("未知单位应报错")
	}
}

// TestDeriveSubscriptionPrice2027 校验 D18：标准订阅费 = Σ(基础量 × 单价)，派生而不另存。
func TestDeriveSubscriptionPrice2027(t *testing.T) {
	cases := []struct {
		product string
		units   CatalogUnitSet
		want    string
	}{
		{
			product: "yingke",
			units:   CatalogUnitSet{"person": {BaseQuota: "2000", UnitPrice: "3.0000"}},
			want:    "6000.00",
		},
		{
			product: "suifang",
			units:   CatalogUnitSet{"person": {BaseQuota: "6000", UnitPrice: "1.0000"}},
			want:    "6000.00",
		},
		{
			product: "hegui",
			units:   CatalogUnitSet{"person": {BaseQuota: "6000", UnitPrice: "2.0000"}},
			want:    "12000.00",
		},
		{
			product: "tingxie",
			units:   CatalogUnitSet{"person": {BaseQuota: "6000", UnitPrice: "2.8000"}},
			want:    "16800.00",
		},
		{
			product: "huoke",
			units: CatalogUnitSet{
				"shot":         {BaseQuota: "5000", UnitPrice: "1.6000"},
				"record":       {BaseQuota: "500", UnitPrice: "3.0000"},
				"video_script": {BaseQuota: "500", UnitPrice: "3.0000"},
			},
			want: "11000.00",
		},
	}
	for _, tc := range cases {
		got, ok, err := DeriveSubscriptionPrice(tc.units)
		if err != nil || !ok {
			t.Fatalf("%s 订阅价派生失败: ok=%v err=%v", tc.product, ok, err)
		}
		if string(got) != tc.want {
			t.Fatalf("%s 订阅价应为 %s，实际 %s", tc.product, tc.want, got)
		}
	}

	// legacy 价目（unit_price=0）不派生：调用方继续读 annual_price。
	if _, ok, err := DeriveSubscriptionPrice(CatalogUnitSet{"hour": {BaseQuota: "400", UnitPrice: "0"}}); err != nil || ok {
		t.Fatalf("legacy 价目不应派生订阅价: ok=%v err=%v", ok, err)
	}
	// 4 位小数单价的末位取整：0.3333 × 3 = 0.9999 → 1.00（按分四舍五入）。
	got, ok, err := DeriveSubscriptionPrice(CatalogUnitSet{"person": {BaseQuota: "3", UnitPrice: "0.3333"}})
	if err != nil || !ok || string(got) != "1.00" {
		t.Fatalf("小额单价应四舍五入到分，实际 %s ok=%v err=%v", got, ok, err)
	}
}

// TestBuildInstitutionProductsHidesRetiredUnits 校验已删除的单位不再参与展示：
// round / prompt 即使还在历史额度行里，也不会出现在机构详情的 Products 里；
// hour 仍在 Units 里，客户总监（kehu）照常展示。
func TestBuildInstitutionProductsHidesRetiredUnits(t *testing.T) {
	rows := []entitlementRow{
		{TenantID: 1, ProductCode: "tingxie", Unit: "person", Edition: "standard", QuotaType: "official",
			Granted: "96", Used: "0", Balance: "96", Status: "active"},
		{TenantID: 1, ProductCode: "tingxie", Unit: "round", Edition: "standard", QuotaType: "official",
			Granted: "5000", Used: "0", Balance: "5000", Status: "active"},
		{TenantID: 1, ProductCode: "kehu", Unit: "hour", Edition: "standard", QuotaType: "official",
			Granted: "400", Used: "0", Balance: "400", Status: "active"},
		{TenantID: 1, ProductCode: "huoke", Unit: "prompt", Edition: "standard", QuotaType: "official",
			Granted: "240", Used: "0", Balance: "240", Status: "active"},
	}
	products := buildInstitutionProducts(rows, AccountModeFormal, time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	if _, ok := products["tingxie"]["round"]; ok {
		t.Fatal("round 已删除，不应出现在机构额度展示里")
	}
	if _, ok := products["huoke"]["prompt"]; ok {
		t.Fatal("prompt 已删除，不应出现在机构额度展示里")
	}
	if got := products["tingxie"]["person"]; got.Granted != "96" {
		t.Fatalf("person 额度应保留: %+v", got)
	}
	if got := products["kehu"]["hour"]; got.Granted != "400" {
		t.Fatalf("客户总监的 hour 应照常展示: %+v", got)
	}
}
