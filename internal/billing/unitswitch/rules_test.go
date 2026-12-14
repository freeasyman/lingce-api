package unitswitch

import (
	"strings"
	"testing"
)

// TestScaleRoundsHalfUp 校验「1 小时 = 6 人次，四舍五入」的取整口径。
func TestScaleRoundsHalfUp(t *testing.T) {
	cases := []struct {
		name   string
		cents  int64
		factor int64
		want   int64
	}{
		// 7189.80 小时 = 43138.8 人次 → 43139（附录 1 的现场示例）
		{"hour_to_person_718980", 718980, 6, 43139},
		// 0.25 小时 = 1.5 人次 → 2（.5 向上）
		{"half_up", 25, 6, 2},
		// 0.24 小时 = 1.44 人次 → 1
		{"round_down", 24, 6, 1},
		// 400 小时 = 2400 人次（整数不丢）
		{"whole", 40000, 6, 2400},
		// 负余额对称取整：-0.25 小时 = -1.5 → -2
		{"negative_half_up", -25, 6, -2},
		// 1:1 单位（record/round → 人次）：50.00 → 50
		{"one_to_one", 5000, 1, 50},
	}
	for _, testCase := range cases {
		if got := Scale(testCase.cents, testCase.factor); got != testCase.want {
			t.Fatalf("%s: Scale(%d, %d) = %d, want %d", testCase.name, testCase.cents, testCase.factor, got, testCase.want)
		}
	}
}

// TestPlanMergesTingxieUnits 校验听写病历的 hour/record/round 合并成一行 person。
func TestPlanMergesTingxieUnits(t *testing.T) {
	rows := []SourceRow{
		// 12 小时发放、用了 2 小时、余 10 小时
		{ID: 1, TenantID: 7, ProductCode: "tingxie", Unit: "hour", Edition: "standard", QuotaType: "official",
			Status: "active", PeriodEnd: "2027-06-30", Granted: 1200, Used: 200, Balance: 1000},
		// 5 份病历
		{ID: 2, TenantID: 7, ProductCode: "tingxie", Unit: "record", Edition: "standard", QuotaType: "official",
			Status: "active", PeriodEnd: "2027-12-31", Granted: 500, Used: 0, Balance: 500},
		// 3 轮质控
		{ID: 3, TenantID: 7, ProductCode: "tingxie", Unit: "round", Edition: "standard", QuotaType: "official",
			Status: "paused", PeriodEnd: "2027-06-30", Granted: 300, Used: 0, Balance: 300},
	}
	groups, skipped, err := Plan(rows)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("不应有跳过行: %+v", skipped)
	}
	if len(groups) != 1 {
		t.Fatalf("三个单位应合并成 1 个目标组，实际 %d", len(groups))
	}
	group := groups[0]
	if group.TargetUnit != "person" {
		t.Fatalf("目标单位应为 person，实际 %s", group.TargetUnit)
	}
	// granted = 12×6 + 5 + 3 = 80；balance = 10×6 + 5 + 3 = 68；used = 12
	if group.Granted != 8000 || group.Balance != 6800 || group.Rollover != 0 {
		t.Fatalf("合并后的额度不对: granted=%d balance=%d rollover=%d", group.Granted, group.Balance, group.Rollover)
	}
	if got := group.Used(); got != 1200 {
		t.Fatalf("used 应为 12.00（1200 分），实际 %d", got)
	}
	// 有 active 源行 → 目标行 active；到期日取最晚
	if group.Status != "active" || group.PeriodEnd != "2027-12-31" {
		t.Fatalf("目标行状态/到期日不对: status=%s period_end=%s", group.Status, group.PeriodEnd)
	}
}

// TestPlanSkipsClearedAndExpired 校验过期/清零行不折算、保留痕迹。
func TestPlanSkipsClearedAndExpired(t *testing.T) {
	rows := []SourceRow{
		{ID: 1, TenantID: 9, ProductCode: "yingke", Unit: "hour", Edition: "standard", QuotaType: "trial",
			Status: "cleared", PeriodEnd: "2026-12-01", Granted: 0, Used: 0, Balance: 0},
		{ID: 2, TenantID: 9, ProductCode: "yingke", Unit: "hour", Edition: "standard", QuotaType: "official",
			Status: "expired", PeriodEnd: "2026-12-01", Granted: 40000, Used: 0, Balance: 0},
		{ID: 3, TenantID: 9, ProductCode: "yingke", Unit: "hour", Edition: "standard", QuotaType: "trial",
			Status: "active", PeriodEnd: "2026-12-20", Granted: 800, Used: 0, Balance: 800},
	}
	groups, skipped, err := Plan(rows)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(skipped) != 2 {
		t.Fatalf("应跳过 2 条（cleared/expired），实际 %d: %+v", len(skipped), skipped)
	}
	if len(groups) != 1 || groups[0].TenantID != 9 || groups[0].Balance != 4800 {
		t.Fatalf("只应折算 active 的 trial 行（8 小时 → 48 人次）: %+v", groups)
	}
}

// TestPlanRejectsUnbalancedRow 校验余额恒等式：源行不自洽直接报错（整批回滚）。
func TestPlanRejectsUnbalancedRow(t *testing.T) {
	rows := []SourceRow{
		{ID: 1, TenantID: 1, ProductCode: "yingke", Unit: "hour", Edition: "standard", QuotaType: "official",
			Status: "active", PeriodEnd: "2027-01-01", Granted: 40000, Used: 100, Balance: 50000},
	}
	if _, _, err := Plan(rows); err == nil {
		t.Fatalf("余额不自洽应报错")
	}
}

// TestPlanRejectsKehu 校验客户总监不进折算（另案）。
func TestPlanRejectsKehu(t *testing.T) {
	rows := []SourceRow{
		{ID: 1, TenantID: 1, ProductCode: "kehu", Unit: "hour", Edition: "standard", QuotaType: "official",
			Status: "active", PeriodEnd: "2027-01-01", Granted: 40000, Used: 0, Balance: 40000},
	}
	if _, _, err := Plan(rows); err == nil {
		t.Fatalf("kehu 不在折算规则里，应报错")
	}
}

// TestPlanRejectsUnknownSourceUnit 校验获客的 record/shot 不换单位（不在规则里）。
func TestPlanRejectsUnknownSourceUnit(t *testing.T) {
	rows := []SourceRow{
		{ID: 1, TenantID: 1, ProductCode: "huoke", Unit: "record", Edition: "standard", QuotaType: "official",
			Status: "active", PeriodEnd: "2027-01-01", Granted: 50000, Used: 0, Balance: 50000},
	}
	if _, _, err := Plan(rows); err == nil {
		t.Fatalf("获客 record 保持篇文章，不在折算源里，应报错")
	}
}

// TestRuleForProductCoversAllSwitchedProducts 校验映射表与已定口径一致。
func TestRuleForProductCoversAllSwitchedProducts(t *testing.T) {
	want := map[string]string{
		"yingke": "person", "suifang": "person", "hegui": "person", "tingxie": "person",
	}
	for product, target := range want {
		rule, ok := RuleForProduct(product)
		if !ok {
			t.Fatalf("缺少产品 %s 的折算规则", product)
		}
		if rule.TargetUnit != target {
			t.Fatalf("%s 的目标单位应为 %s，实际 %s", product, target, rule.TargetUnit)
		}
	}
	if _, ok := RuleForProduct("kehu"); ok {
		t.Fatalf("客户总监本轮不动，不应有折算规则")
	}
	if _, ok := RuleForProduct("unknown"); ok {
		t.Fatalf("未知产品不应有折算规则")
	}

	tingxie, _ := RuleForProduct("tingxie")
	for unit, factor := range map[string]int64{"hour": 6, "record": 1, "round": 1} {
		source, ok := tingxie.SourceUnit(unit)
		if !ok || source.Factor != factor {
			t.Fatalf("听写 %s 的折算系数应为 %d: %+v", unit, factor, source)
		}
	}
	// 获客整体不在折算范围内：它的旧 hour 折成 person 会产出无入口可扣的死额度，
	// 按 A 方案归档作废（见 product_entitlements_archive），不折算。
	if _, ok := RuleForProduct("huoke"); ok {
		t.Fatal("获客不应再有折算规则（旧 hour 按归档作废处理）")
	}
}

// TestPlanEmpty 校验没有源行时返回空结果（调用方按 ErrNothingToDo 处理）。
func TestPlanEmpty(t *testing.T) {
	groups, skipped, err := Plan(nil)
	if err != nil {
		t.Fatalf("Plan(nil): %v", err)
	}
	if len(groups) != 0 || len(skipped) != 0 {
		t.Fatalf("空输入应返回空结果: groups=%d skipped=%d", len(groups), len(skipped))
	}
}

// TestScaleZeroFactor 校验异常系数按 1:1 处理（防御性）。
func TestScaleZeroFactor(t *testing.T) {
	if got := Scale(1234, 0); got != 12 {
		t.Fatalf("factor=0 应按 1:1 取整，实际 %d", got)
	}
	if got := Scale(-1234, 0); got != -12 {
		t.Fatalf("factor=0 负数应按 1:1 取整，实际 %d", got)
	}
}

// TestSwitchKeyIncludesEditionAndQuotaType 校验幂等键含行的完整身份。
//
// product_entitlements 的唯一身份是 (tenant, product, unit, edition, quota_type)：
// 漏掉 edition 会让同一产品同单位的 standard / light 两行共用一个键，
// 第二组在 applyGroup 里被静默当成「已折算」而跳过。
func TestSwitchKeyIncludesEditionAndQuotaType(t *testing.T) {
	base := SourceRow{ID: 1, TenantID: 7, ProductCode: "yingke", Unit: "hour",
		Edition: "standard", QuotaType: "official"}
	other := base
	other.Edition = "light"

	standardKey := switchKey("2027q1", base, "usage")
	lightKey := switchKey("2027q1", other, "usage")
	if standardKey == lightKey {
		t.Fatalf("edition 不同的两行不能共用幂等键：%s", standardKey)
	}
	if !strings.Contains(standardKey, "standard") || !strings.Contains(standardKey, "official") {
		t.Fatalf("幂等键应含 edition 与 quota_type：%s", standardKey)
	}
	if strings.Contains(switchKey("2027q2", base, "usage"), "2027q1") {
		t.Fatal("幂等键必须含批次号")
	}
	if switchKey("2027q1", base, "usage") == switchKey("2027q1", base, "grant") {
		t.Fatal("usage / grant 的键必须不同")
	}

	archive := switchArchiveRow{TenantID: 7, ProductCode: "yingke", SourceUnit: "hour",
		Edition: "standard", QuotaType: "official"}
	archiveOther := archive
	archiveOther.Edition = "light"
	if reverseKey("2027q1", archive, "usage") == reverseKey("2027q1", archiveOther, "usage") {
		t.Fatal("回滚幂等键也必须含 edition")
	}
	if !strings.HasPrefix(reverseKey("2027q1", archive, "usage"), "switchr:") {
		t.Fatal("回滚键必须用 switchr: 前缀，避免与折算流水键冲突")
	}
}

// TestUnpricedTargets 校验「目标单位必须在产品按单位价目里」的检查。
func TestUnpricedTargets(t *testing.T) {
	priced := map[string]map[string]struct{}{
		"yingke": {"person": {}},
		"huoke":  {"shot": {}, "record": {}, "video_script": {}},
	}
	groups := []TargetGroup{
		{TenantID: 1, ProductCode: "yingke", TargetUnit: "person", Sources: []SourceRow{{Unit: "hour"}}},
		{TenantID: 1, ProductCode: "huoke", TargetUnit: "person", Sources: []SourceRow{{Unit: "hour"}}},
	}
	problems := unpricedTargets(groups, priced)
	if len(problems) != 1 {
		t.Fatalf("应只报获客 person 无价目，实际 %v", problems)
	}
	if !strings.Contains(problems[0], "huoke") || !strings.Contains(problems[0], "video_script") {
		t.Fatalf("提示应说明获客可用的单位: %s", problems[0])
	}
}
