package billing

import "testing"

func TestIsActivationOrRenewalOrder(t *testing.T) {
	cases := []struct {
		name  string
		order Order
		want  bool
	}{
		{name: "开通", order: Order{OrderType: OrderTypeSingle, Reason: "开通"}, want: true},
		{name: "试用转正式", order: Order{OrderType: OrderTypeSingle, Reason: "试用转正式"}, want: true},
		{name: "续期至", order: Order{OrderType: OrderTypeSingle, Reason: "续期至 2027-12-31"}, want: true},
		{name: "原因两侧空白", order: Order{OrderType: OrderTypeSingle, Reason: "  开通  "}, want: true},
		{name: "加产品", order: Order{OrderType: OrderTypeSingle, Reason: "加产品：随访顾问（30 天折算）"}, want: false},
		{name: "试用开通", order: Order{OrderType: OrderTypeSingle, Reason: "试用开通 14 天"}, want: false},
		{name: "试用加产品", order: Order{OrderType: OrderTypeSingle, Reason: "试用加产品：随访顾问（剩余 7 天折算，免费）"}, want: false},
		{name: "延长试用", order: Order{OrderType: OrderTypeSingle, Reason: "延长试用 7 天"}, want: false},
		{name: "加量", order: Order{OrderType: OrderTypeSingle, Reason: "加量：听写病历 人次接诊 × 2 包"}, want: false},
		{name: "存量迁移", order: Order{OrderType: OrderTypeSingle, Reason: "存量迁移（剩余 30 天）"}, want: false},
		{name: "赠量", order: Order{OrderType: OrderTypeSingle, Reason: "赠送：新人礼包"}, want: false},
		{name: "只有前缀相近不算", order: Order{OrderType: OrderTypeSingle, Reason: "续期待确认 2027-12-31"}, want: false},
		{name: "套餐类型即使原因开通", order: Order{OrderType: OrderTypeBundle, Reason: "开通"}, want: false},
		{name: "硬件类型", order: Order{OrderType: OrderTypeHardware, Reason: "开通"}, want: false},
		{name: "加量类型即使原因续期", order: Order{OrderType: OrderTypeIncrement, Reason: "续期至 2027-12-31"}, want: false},
		{name: "试用类型", order: Order{OrderType: OrderTypeTrial, Reason: "开通"}, want: false},
		{name: "赠量类型", order: Order{OrderType: OrderTypeGift, Reason: "开通"}, want: false},
		{name: "空原因", order: Order{OrderType: OrderTypeSingle, Reason: ""}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsActivationOrRenewalOrder(tc.order); got != tc.want {
				t.Fatalf("IsActivationOrRenewalOrder(%+v) = %v, want %v", tc.order, got, tc.want)
			}
		})
	}
}
