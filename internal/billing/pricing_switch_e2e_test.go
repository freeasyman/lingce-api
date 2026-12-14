package billing_test

// 2027 定价切换 · 第 1 批（数据与目录层）的集成测试：
// 价目目录、按单位增量包、一步开通（选产品 + 选订阅）、折扣与政策号、试用同比例、咨询师校验。

import (
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// TestPricingCatalog2027 校验 /pricing 的 2027 口径：单位、基础量、按单位包价、gate 模式与订阅。
func TestPricingCatalog2027(t *testing.T) {
	env := newBillingTestEnv(t)
	pricing, err := env.svc.GetPricing(env.ctx)
	if err != nil {
		t.Fatalf("GetPricing: %v", err)
	}
	products := make(map[string]billing.ProductDefinition, len(pricing.Products))
	for _, product := range pricing.Products {
		products[product.Code] = product
	}

	yingke, ok := products["yingke"]
	if !ok {
		t.Fatalf("缺少赢客价目")
	}
	if yingke.GateMode != billing.GateModePerAction {
		t.Fatalf("赢客 gate 应为 per_action，实际 %s", yingke.GateMode)
	}
	if yingke.PricingModel != billing.CatalogPricingPerUnit {
		t.Fatalf("赢客价目模型应为 per_unit，实际 %s", yingke.PricingModel)
	}
	if yingke.Price.String() != "6000.00" {
		t.Fatalf("赢客订阅价应为 6,000，实际 %s", yingke.Price)
	}
	if money(string(yingke.Units["person"])) != "2000.00" {
		t.Fatalf("赢客应含 2,000 人次成交分析，实际 %v", yingke.Units)
	}
	if money(string(yingke.IncPrices["person"])) != "3200.00" {
		t.Fatalf("赢客增量包价应为 3,200，实际 %v", yingke.IncPrices)
	}
	if yingke.UnitPrices["person"].String() != "3.0000" {
		t.Fatalf("赢客人次单价应为 3.0，实际 %v", yingke.UnitPrices)
	}
	if len(yingke.Subscriptions) != 1 || yingke.Subscriptions[0].Code != billing.StandardSubscriptionCode {
		t.Fatalf("赢客应有一个 standard 订阅，实际 %+v", yingke.Subscriptions)
	}
	if yingke.Subscriptions[0].Price.String() != "6000.00" || money(string(yingke.Subscriptions[0].Quotas["person"])) != "2000.00" {
		t.Fatalf("订阅内容不对: %+v", yingke.Subscriptions[0])
	}

	huoke := products["huoke"]
	if huoke.GateMode != billing.GateModePerOutput {
		t.Fatalf("获客 gate 应为 quota，实际 %s", huoke.GateMode)
	}
	if huoke.Price.String() != "11000.00" {
		t.Fatalf("获客订阅价应为 11,000，实际 %s", huoke.Price)
	}
	wantIncPrices := map[string]string{"shot": "3200.00", "record": "300.00", "video_script": "1500.00"}
	for unit, want := range wantIncPrices {
		if got := money(string(huoke.IncPrices[unit])); got != want {
			t.Fatalf("获客 %s 包价应为 %s，实际 %s", unit, want, got)
		}
	}
	if huoke.IncPrices["shot"].String() == huoke.IncPrices["record"].String() {
		t.Fatalf("获客三包应三价，不能退回单值 increment_price")
	}
	for unit, want := range map[string]string{"shot": "5000.00", "record": "500.00", "video_script": "500.00"} {
		if got := huoke.Units[unit].String(); got != want {
			t.Fatalf("获客订阅基础量 %s 应为 %s，实际 %s", unit, want, got)
		}
	}
	if _, ok := huoke.Units["hour"]; ok {
		t.Fatalf("获客 2027 口径不应再有 hour: %v", huoke.Units)
	}

	// 听写 6,000 人次接诊；随访/合规同样是人次型。
	// 第四轮口径：听写也是 per_action（一次动作扣 1 人次），gate_mode=per_action；
	// 第 1 批曾按旧文档写成交付型，由迁移 20261213_010/011 纠正。
	tingxie := products["tingxie"]
	if money(string(tingxie.Units["person"])) != "6000.00" || tingxie.Price.String() != "16800.00" ||
		tingxie.GateMode != billing.GateModePerAction {
		t.Fatalf("听写口径不对: %+v", tingxie)
	}
	for code, price := range map[string]string{"suifang": "6000.00", "hegui": "12000.00"} {
		product := products[code]
		if money(string(product.Units["person"])) != "6000.00" || product.Price.String() != price ||
			product.GateMode != billing.GateModePerAction {
			t.Fatalf("%s 口径不对: %+v", code, product)
		}
	}

	// 定稿 v1 §3.2：随访/合规/听写的增量包统一 +1,000 人次（1,200 / 2,000 / 2,800）；
	// 赢客 +1,000=3,200。GetPricing 的 inc / incPrice / incPrices 三者必须一致，
	// 不能像 D-1 那样「inc 已是新值、incPrice 还是旧值」自相矛盾（迁移 015 修复）。
	wantPersonPack := map[string]string{
		"yingke":  "3200.00",
		"suifang": "1200.00",
		"hegui":   "2000.00",
		"tingxie": "2800.00",
	}
	for code, wantPrice := range wantPersonPack {
		product := products[code]
		if got := money(string(product.Inc["person"])); got != "1000.00" {
			t.Fatalf("%s 的 inc.person 应为 1,000，实际 %s（inc=%v）", code, got, product.Inc)
		}
		if got := money(string(product.IncPrices["person"])); got != wantPrice {
			t.Fatalf("%s 的 incPrices.person 应为 %s，实际 %s（incPrices=%v）", code, wantPrice, got, product.IncPrices)
		}
		if got := money(string(product.IncPrice)); got != wantPrice {
			t.Fatalf("%s 的单值 incPrice 应为 %s（镜像必须与按单位包价一致），实际 %s", code, wantPrice, got)
		}
		if len(product.IncPrices) != 1 {
			t.Fatalf("%s 是单单位产品，incPrices 应只有 person，实际 %v", code, product.IncPrices)
		}
	}

	// 客户总监本轮不动：仍是 2026 口径与 quota。
	kehu := products["kehu"]
	if kehu.Price.String() != "10800.00" || kehu.GateMode != billing.GateModePerOutput {
		t.Fatalf("客户总监本轮应保持 2026 口径: %+v", kehu)
	}
	if _, ok := kehu.Units["hour"]; !ok {
		t.Fatalf("客户总监应保留 hour: %v", kehu.Units)
	}
}

// TestActivateFormalWithSubscriptionAndDiscount 校验「选产品 + 选订阅」一步开通 + 折扣/政策号落库。
func TestActivateFormalWithSubscriptionAndDiscount(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("一步开通")
	institution := env.createInstitution("一步开通门诊", "口腔", []string{"口腔科"}, channelName, salesName)
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")
	today := time.Now().Format("2006-01-02")

	activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		Selections: []billing.ProductSelection{
			{ProductCode: "yingke", Subscription: billing.StandardSubscriptionCode},
		},
		EndDate:           endDate,
		AllowNoConsultant: true,
		PolicyNo:          "POLICY-2027-LAUNCH",
		DiscountAmount:    "1000",
		PolicyReason:      "老客户转签优惠",
		Payment:           billing.ActivationPayment{Mode: "paid", Amount: "5000", Date: today, Method: "对公转账"},
	}, env.adminID)
	if err != nil {
		t.Fatalf("一步开通失败: %v", err)
	}
	// 门市价不动：额度按 2,000 人次发。
	if got := activated.Products["yingke"]["person"].Granted; got != "2000.00" {
		t.Fatalf("折扣不应改门市价额度，实际 %s", got)
	}

	var listAmount, discountAmount, payable, paid, policyNo, policyReason string
	if err := env.pool.QueryRow(ctx, `
SELECT list_amount::text, discount_amount::text, payable_amount::text, paid_amount::text, policy_no, policy_reason
FROM billing_orders WHERE tenant_id = $1 ORDER BY id DESC LIMIT 1`, institution.ID).
		Scan(&listAmount, &discountAmount, &payable, &paid, &policyNo, &policyReason); err != nil {
		t.Fatalf("读取订单金额失败: %v", err)
	}
	// 门市价 6,000 - 折扣 1,000 = 应收 5,000；实收 5,000 → 坏账 0。
	if money(listAmount) != "6000.00" || money(discountAmount) != "1000.00" ||
		money(payable) != "5000.00" || money(paid) != "5000.00" {
		t.Fatalf("门市价/折扣/应收/实收不对: list=%s discount=%s payable=%s paid=%s",
			listAmount, discountAmount, payable, paid)
	}
	if policyNo != "POLICY-2027-LAUNCH" || !strings.Contains(policyReason, "老客户转签优惠") {
		t.Fatalf("政策号/说明未落库: policy=%q reason=%q", policyNo, policyReason)
	}
	if got := activated.Receivables[0].Amount; money(string(got)) != "5000.00" {
		t.Fatalf("应收应为 5,000，实际 %s", got)
	}

	// 有折扣不填政策号 → 400。
	other := env.createInstitution("无政策门诊", "口腔", []string{"口腔科"}, channelName, salesName)
	if _, err := env.svc.ActivateFormal(ctx, other.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"suifang"}, EndDate: endDate, DiscountAmount: "100",
	}, env.adminID); err == nil {
		t.Fatalf("有折扣但不填政策号应被拒绝")
	}
	// 政策号不存在 → 400。
	if _, err := env.svc.ActivateFormal(ctx, other.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"suifang"}, EndDate: endDate, DiscountAmount: "100", PolicyNo: "NOPE-404",
	}, env.adminID); err == nil {
		t.Fatalf("政策号不存在应被拒绝")
	}
	// 折扣超过政策上限（金额模式）→ 400。
	if _, err := env.pool.Exec(ctx, `
INSERT INTO billing_sales_policy (policy_no, name, policy_type, discount_mode, discount_value, valid_from, valid_to)
VALUES ('TEST-POLICY-LIMIT-' || $1, '测试限额政策', 'discount', 'amount', 100, CURRENT_DATE, CURRENT_DATE + 30)
ON CONFLICT (policy_no) DO NOTHING`, env.suffix); err != nil {
		t.Fatalf("插入测试政策失败: %v", err)
	}
	if _, err := env.svc.ActivateFormal(ctx, other.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"suifang"}, EndDate: endDate, DiscountAmount: "200",
		PolicyNo: "TEST-POLICY-LIMIT-" + env.suffix,
	}, env.adminID); err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("超过政策折扣上限应被拒绝，实际 %v", err)
	}
}

// TestYingkeActivationRequiresConsultant 校验 P12：无咨询师岗位默认拒绝，显式放行/补咨询师后可开通。
func TestYingkeActivationRequiresConsultant(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("咨询师校验")
	institution := env.createInstitution("医生卖赢客门诊", "口腔", []string{"口腔科"}, channelName, salesName)
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")

	_, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"yingke"}, EndDate: endDate,
	}, env.adminID)
	if err == nil || !strings.Contains(err.Error(), "咨询师") {
		t.Fatalf("无咨询师岗位开通赢客应被拒绝，实际 %v", err)
	}

	// 补一个咨询师（历史列 employees.role 同样生效）。
	if _, err := env.pool.Exec(ctx, `
INSERT INTO employees (tenant_id, name, phone, password_hash, role, is_active, created_at)
VALUES ($1, '测试咨询师', $2, 'x', 'consultant', 1, NOW())`, institution.ID, env.nextPhone("17")); err != nil {
		t.Fatalf("插入咨询师失败: %v", err)
	}
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"yingke"}, EndDate: endDate,
	}, env.adminID); err != nil {
		t.Fatalf("有咨询师后开通赢客应成功: %v", err)
	}

	// 另一位机构：显式放行也能开通。
	another := env.createInstitution("显式放行门诊", "眼科", []string{"眼科"}, channelName, salesName)
	if _, err := env.svc.ActivateFormal(ctx, another.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"yingke"}, EndDate: endDate, AllowNoConsultant: true,
	}, env.adminID); err != nil {
		t.Fatalf("显式放行后开通赢客应成功: %v", err)
	}
}

// TestPerUnitIncrementSelectsUnit 校验 P04：获客三件套按单位独立加量/赠量，不再一次发三个单位。
func TestPerUnitIncrementSelectsUnit(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("获客加量")
	institution := env.createInstitution("获客加量门诊", "口腔", []string{"口腔科"}, channelName, salesName)
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes: []string{"huoke"}, EndDate: endDate,
	}, env.adminID); err != nil {
		t.Fatalf("开通获客失败: %v", err)
	}

	// 多单位产品不选单位 → 400。
	if _, err := env.svc.AddIncrement(ctx, institution.ID, billing.IncrementRequest{Code: "huoke", Packs: 1}, env.adminID); err == nil ||
		!strings.Contains(err.Error(), "多个增量单位") {
		t.Fatalf("多单位产品加量必须选单位，实际 %v", err)
	}

	// 只加 2 包篇文章：record +200，shot/video_script 不变；包价 300×2=600。
	afterAdd, err := env.svc.AddIncrement(ctx, institution.ID, billing.IncrementRequest{
		Code: "huoke", Unit: "record", Packs: 2,
	}, env.adminID)
	if err != nil {
		t.Fatalf("按单位加量失败: %v", err)
	}
	if got := afterAdd.Products["huoke"]["record"].Granted; got != "700.00" {
		t.Fatalf("record 应为 500+200=700，实际 %s", got)
	}
	if got := afterAdd.Products["huoke"]["shot"].Granted; got != "5000.00" {
		t.Fatalf("只加篇不应动图片，实际 shot=%s", got)
	}
	if money(string(afterAdd.Receivables[len(afterAdd.Receivables)-1].Amount)) != "600.00" {
		t.Fatalf("加 2 包篇文章应收应为 600，实际 %s", afterAdd.Receivables[len(afterAdd.Receivables)-1].Amount)
	}

	// 只赠 1 包视频脚本（走赠量审批流）：video_script +500，等价金额 1,500 记 gift_amount。
	approverID := env.seedSecondAdmin("审批人-获客")
	giftRequest, err := env.svc.CreateGiftRequest(ctx, billing.GiftRequestCreate{
		TenantID: institution.ID, ProductCode: "huoke", Unit: "video_script", Packs: 1, Reason: "脚本补偿",
	}, env.adminID)
	if err != nil {
		t.Fatalf("提交按单位赠量单据失败: %v", err)
	}
	if _, err := env.svc.ApproveGiftRequest(ctx, giftRequest.ID, billing.GiftRequestDecision{}, approverID); err != nil {
		t.Fatalf("审批赠量单据失败: %v", err)
	}
	afterGift, _, err := env.svc.GrantGiftRequest(ctx, giftRequest.ID, approverID)
	if err != nil {
		t.Fatalf("按单位赠量失败: %v", err)
	}
	if got := afterGift.Products["huoke"]["video_script"].Granted; got != "1000.00" {
		t.Fatalf("video_script 应为 500+500=1000，实际 %s", got)
	}
	if got := afterGift.Products["huoke"]["shot"].Granted; got != "5000.00" {
		t.Fatalf("只赠脚本不应动图片，实际 %s", got)
	}
	var giftAmount, listAmount string
	if err := env.pool.QueryRow(ctx, `
SELECT gift_amount::text, list_amount::text FROM billing_orders
WHERE tenant_id = $1 AND order_type = 'gift' ORDER BY id DESC LIMIT 1`, institution.ID).
		Scan(&giftAmount, &listAmount); err != nil {
		t.Fatalf("读取赠送订单金额失败: %v", err)
	}
	if money(giftAmount) != "1500.00" || money(listAmount) != "0.00" {
		t.Fatalf("赠量等价金额应为 1,500 且不产生应收，实际 gift=%s list=%s", giftAmount, listAmount)
	}
}

// TestTrialQuotaMatchesStandardSubscription 校验 P08：试用额度 = 标准订阅 × 天数/365（四舍五入）。
func TestTrialQuotaMatchesStandardSubscription(t *testing.T) {
	env := newBillingTestEnv(t)
	channelName, salesName := env.seedChannelWithSales("试用同比例")
	institution := env.createInstitution("试用同比例门诊", "口腔", []string{"口腔科"}, channelName, salesName)

	trial, err := env.svc.ActivateTrial(env.ctx, institution.ID, billing.TrialActivationRequest{
		ProductCodes: []string{"huoke"}, Days: 30,
	}, env.adminID)
	if err != nil {
		t.Fatalf("试用开通失败: %v", err)
	}
	// 标准订阅：shot 5000 / record 500 / video_script 500；30 天：
	// 5000×30/365 = 410.96 → 411；500×30/365 = 41.09 → 41。
	want := map[string]string{"shot": "411.00", "record": "41.00", "video_script": "41.00"}
	for unit, value := range want {
		if got := string(trial.Products["huoke"][unit].Granted); got != value {
			t.Fatalf("试用 %s 应为 %s，实际 %s", unit, value, got)
		}
	}
}

// TestCorrectionRejectsUnitOutsidePriceList 校验：人工调额度只认产品当前价目的单位。
// 赢客价目只有 person，hour 已不在价目里；客户总监（kehu）的价目仍有 hour，照常可调。
func TestCorrectionRejectsUnitOutsidePriceList(t *testing.T) {
	env := newBillingTestEnv(t)
	channelName, salesName := env.seedChannelWithSales("旧单位只读")
	institution := env.createInstitution("旧单位只读门诊", "口腔", []string{"口腔科"}, channelName, salesName)
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(env.ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes:      []string{"yingke", "kehu"},
		EndDate:           endDate,
		AllowNoConsultant: true,
		Payment:           billing.ActivationPayment{Mode: "unpaid"},
	}, env.adminID); err != nil {
		t.Fatalf("开通失败: %v", err)
	}

	// 赢客 2027 价目只有 person：hour 不在价目里，调额度必须拒绝。
	if _, err := env.svc.CorrectEntitlement(env.ctx, institution.ID, billing.EntitlementCorrectionRequest{
		ProductCode: "yingke", Unit: "hour", Amount: "1", Reason: "补录旧小时",
	}, env.adminID); err == nil {
		t.Fatal("给价目外的单位 hour 加额度应被拒绝")
	} else if !strings.Contains(err.Error(), "当前价目里没有单位") {
		t.Fatalf("错误提示应说明该单位不在当前价目里，实际 %v", err)
	}

	// 新单位 person 正常。
	if _, err := env.svc.CorrectEntitlement(env.ctx, institution.ID, billing.EntitlementCorrectionRequest{
		ProductCode: "yingke", Unit: "person", Amount: "1", Reason: "补录人次",
	}, env.adminID); err != nil {
		t.Fatalf("给 person 加额度应成功: %v", err)
	}

	// 客户总监另案：它的价目里仍含 hour，加 hour 必须放行（不能一刀切拦掉另案产品）。
	if _, err := env.svc.CorrectEntitlement(env.ctx, institution.ID, billing.EntitlementCorrectionRequest{
		ProductCode: "kehu", Unit: "hour", Amount: "1", Reason: "客户总监补录",
	}, env.adminID); err != nil {
		t.Fatalf("客户总监的 hour 仍在使用，加额度应成功: %v", err)
	}
}
