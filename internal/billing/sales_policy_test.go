package billing

import (
	"testing"
	"time"
)

// TestSalesPolicyWindow 校验政策有效期（停用/未生效/已过期）。
func TestSalesPolicyWindow(t *testing.T) {
	today := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	policy := SalesPolicy{
		PolicyNo: "P1", PolicyType: SalesPolicyTypeMixed,
		ValidFrom: "2026-12-01", ValidTo: "2027-12-31", IsActive: true,
	}
	if err := policy.ValidateWindow(today); err != nil {
		t.Fatalf("有效期内不应报错: %v", err)
	}

	notStarted := policy
	notStarted.ValidFrom = "2027-01-01"
	if err := notStarted.ValidateWindow(today); err == nil {
		t.Fatalf("未生效政策应报错")
	}

	expired := policy
	expired.ValidTo = "2026-11-30"
	if err := expired.ValidateWindow(today); err == nil {
		t.Fatalf("已过期政策应报错")
	}

	inactive := policy
	inactive.IsActive = false
	if err := inactive.ValidateWindow(today); err == nil {
		t.Fatalf("停用政策应报错")
	}

	openEnded := policy
	openEnded.ValidTo = ""
	if err := openEnded.ValidateWindow(today); err != nil {
		t.Fatalf("无截止日政策应长期有效: %v", err)
	}
}

// TestSalesPolicyDiscountLimits 校验折扣额上限（金额模式 / 百分比模式 / 类型限制）。
func TestSalesPolicyDiscountLimits(t *testing.T) {
	amountPolicy := SalesPolicy{
		PolicyNo: "P-AMOUNT", PolicyType: SalesPolicyTypeMixed,
		DiscountMode: DiscountModeAmount, DiscountValue: "1000",
	}
	if err := amountPolicy.ValidateDiscount(600000, 50000); err != nil {
		t.Fatalf("500 元折扣在 1000 元上限内: %v", err)
	}
	if err := amountPolicy.ValidateDiscount(600000, 100001); err == nil {
		t.Fatalf("超过金额上限应报错")
	}

	noLimit := amountPolicy
	noLimit.DiscountValue = "0"
	if err := noLimit.ValidateDiscount(600000, 999999); err != nil {
		t.Fatalf("上限为 0 表示按审批单，不设上限: %v", err)
	}

	percentPolicy := SalesPolicy{
		PolicyNo: "P-PERCENT", PolicyType: SalesPolicyTypeDiscount,
		DiscountMode: DiscountModePercent, DiscountValue: "10",
	}
	if err := percentPolicy.ValidateDiscount(600000, 60000); err != nil {
		t.Fatalf("10%% 上限 = 600 元，600 元折扣应通过: %v", err)
	}
	if err := percentPolicy.ValidateDiscount(600000, 60001); err == nil {
		t.Fatalf("超过百分比上限应报错")
	}

	giftOnly := SalesPolicy{
		PolicyNo: "P-GIFT", PolicyType: SalesPolicyTypeGift,
		DiscountMode: DiscountModeAmount, DiscountValue: "1000",
	}
	if err := giftOnly.ValidateDiscount(600000, 50000); err == nil {
		t.Fatalf("只赠量的政策不能用于折扣")
	}
	if !giftOnly.CoversGift() || giftOnly.CoversDiscount() {
		t.Fatalf("gift 政策的适用范围不对: %+v", giftOnly)
	}

	if err := amountPolicy.ValidateDiscount(600000, 0); err != nil {
		t.Fatalf("0 折扣不校验上限: %v", err)
	}
}
