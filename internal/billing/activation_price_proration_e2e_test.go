package billing_test

// 正式开通「价格与额度一起按有效期天数折算」的集成测试（真实 PostgreSQL）。
//
// 创始人拍板口径：
//   · 天数 = 结束日期 - 今天（今天算第 1 天、结束日不计），与额度折算共用同一个 days；
//   · 每个产品门市价 = round(年价 × 天数 / 365, 2 位小数)；
//   · 每单位额度   = round(标准量 × 天数 / 365)（最少 1）；
//   · 订单门市价合计 = 各产品折算后门市价之和；折扣在折算后门市价上按销售政策打；
//   · 天数 = 365 时价格恰为整年价。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestFormalActivationPriceProration -count=1 -v

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// activationOrder 是测试从库中读回的开通订单关键金额与明细。
type activationOrder struct {
	ListAmount     string
	TotalAmount    string
	PayableAmount  string
	DiscountAmount string
	PaidAmount     string
	Items          []billing.OrderItem
}

// latestActivationOrder 读取机构最新一张订单（开通订单）。
func latestActivationOrder(t *testing.T, env *billingTestEnv, tenantID int64) activationOrder {
	t.Helper()
	var (
		order     activationOrder
		itemsText string
	)
	if err := env.pool.QueryRow(env.ctx, `
SELECT list_amount::text, total_amount::text, payable_amount::text,
       discount_amount::text, paid_amount::text, items::text
FROM billing_orders
WHERE tenant_id = $1
ORDER BY id DESC
LIMIT 1`, tenantID).Scan(&order.ListAmount, &order.TotalAmount, &order.PayableAmount,
		&order.DiscountAmount, &order.PaidAmount, &itemsText); err != nil {
		t.Fatalf("读取开通订单失败: %v", err)
	}
	if err := json.Unmarshal([]byte(itemsText), &order.Items); err != nil {
		t.Fatalf("解析订单 items 失败: %v (items=%s)", err, itemsText)
	}
	return order
}

// itemPriceOf 返回订单里某产品行的价格文本。
func itemPriceOf(t *testing.T, order activationOrder, productCode string) string {
	t.Helper()
	for _, item := range order.Items {
		if item.ProductCode == productCode {
			return string(item.Price)
		}
	}
	t.Fatalf("订单 items 缺少产品 %s: %+v", productCode, order.Items)
	return ""
}

// assertItemTotalMatches 断言 items[].price 之和 == 订单门市价合计（分位精确）。
func assertItemTotalMatches(t *testing.T, order activationOrder) {
	t.Helper()
	var itemCents int64
	for _, item := range order.Items {
		cents, err := moneyToCents(string(item.Price))
		if err != nil {
			t.Fatalf("item.price %q 解析失败: %v", item.Price, err)
		}
		itemCents += cents
	}
	listCents, err := moneyToCents(order.ListAmount)
	if err != nil {
		t.Fatalf("list_amount %q 解析失败: %v", order.ListAmount, err)
	}
	if itemCents != listCents {
		t.Fatalf("items 之和 %d 分 != 门市价合计 %d 分（items=%+v list=%s）",
			itemCents, listCents, order.Items, order.ListAmount)
	}
}

// moneyToCents 把 "1234.56" 解析成 123456（只用于测试断言）。
func moneyToCents(value string) (int64, error) {
	text := strings.TrimSpace(value)
	wholePart, fractionPart, _ := strings.Cut(text, ".")
	if wholePart == "" || len(fractionPart) > 2 {
		return 0, fmt.Errorf("invalid amount %q", value)
	}
	for len(fractionPart) < 2 {
		fractionPart += "0"
	}
	whole, err := strconv.ParseInt(wholePart, 10, 64)
	if err != nil {
		return 0, err
	}
	fraction, err := strconv.ParseInt(fractionPart, 10, 64)
	if err != nil {
		return 0, err
	}
	return whole*100 + fraction, nil
}

func TestFormalActivationPriceProration(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("价格按天折算")
	today := time.Now()
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }

	t.Run("365 天逐产品门市价等于整年价", func(t *testing.T) {
		pricing, err := env.svc.GetPricing(ctx)
		if err != nil {
			t.Fatalf("读取价目失败: %v", err)
		}
		endDate := dateOnly(today.AddDate(0, 0, 365))
		for _, product := range pricing.Products {
			product := product
			institution := env.createInstitution(
				fmt.Sprintf("价格365-%s-%s", product.Code, env.suffix),
				"口腔", []string{"口腔科"}, channelName, salesName,
			)
			if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
				ProductCodes:      []string{product.Code},
				EndDate:           endDate,
				AllowNoConsultant: true,
				Payment:           billing.ActivationPayment{Mode: "unpaid"},
			}, env.adminID); err != nil {
				t.Fatalf("%s 365 天开通失败: %v", product.Code, err)
			}
			order := latestActivationOrder(t, env, institution.ID)
			want := money(string(product.Price))
			if got := money(order.ListAmount); got != want {
				t.Fatalf("%s 365 天门市价应为年价 %s，实际 %s", product.Code, want, got)
			}
			if got := money(order.TotalAmount); got != want {
				t.Fatalf("%s 365 天订单 total_amount 应为 %s，实际 %s", product.Code, want, got)
			}
			if got := money(itemPriceOf(t, order, product.Code)); got != want {
				t.Fatalf("%s 365 天 item.price 应为年价 %s，实际 %s", product.Code, want, got)
			}
			assertItemTotalMatches(t, order)
		}
	})

	t.Run("108 天听写：16,800×108/365=4,970.96，额度 6,000×108/365=1,775", func(t *testing.T) {
		institution := env.createInstitution("价格108-听写-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		endDate := dateOnly(today.AddDate(0, 0, 108))
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           endDate,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("108 天开通失败: %v", err)
		}
		// 算法：16,800 × 108 = 1,814,400；1,814,400 / 365 = 4,970.9589…，
		// 四舍五入到分 → 4,970.96（不是 4,971.62）。
		// 额度：6,000 × 108 / 365 = 1,775.3424…，四舍五入取整 → 1,775。
		order := latestActivationOrder(t, env, institution.ID)
		if got := money(order.ListAmount); got != "4970.96" {
			t.Fatalf("听写 108 天门市价应为 4970.96，实际 %s", got)
		}
		if got := money(order.TotalAmount); got != "4970.96" {
			t.Fatalf("听写 108 天 total_amount 应为 4970.96，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "tingxie")); got != "4970.96" {
			t.Fatalf("听写 108 天 item.price 应为 4970.96，实际 %s", got)
		}
		if got := money(order.PayableAmount); got != "4970.96" {
			t.Fatalf("听写 108 天无折扣应收应为 4970.96，实际 %s", got)
		}
		assertItemTotalMatches(t, order)
		if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "1775.00" {
			t.Fatalf("听写 108 天额度应为 1775，实际 %s", got)
		}
		// 服务期结束日即折算基准日，价格与额度使用同一个 days。
		if activated.End != endDate {
			t.Fatalf("服务期结束日应为 %s，实际 %s", endDate, activated.End)
		}
	})

	t.Run("多产品 items 之和==门市价合计，折扣作用在折算价上", func(t *testing.T) {
		institution := env.createInstitution("价格108-多产品-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		endDate := dateOnly(today.AddDate(0, 0, 108))
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie", "yingke"},
			EndDate:           endDate,
			AllowNoConsultant: true,
			PolicyNo:          "POLICY-2027-LAUNCH",
			DiscountAmount:    "1000",
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("108 天多产品开通失败: %v", err)
		}
		// 听写 16,800 → 4,970.96；赢客 6,000 → 1,775.34；
		// 门市价合计 6,746.30 − 折扣 1,000 = 应收 5,746.30。
		order := latestActivationOrder(t, env, institution.ID)
		if got := money(order.ListAmount); got != "6746.30" {
			t.Fatalf("多产品 108 天门市价合计应为 6746.30，实际 %s", got)
		}
		if got := money(order.DiscountAmount); got != "1000.00" {
			t.Fatalf("折扣应为 1000.00，实际 %s", got)
		}
		if got := money(order.PayableAmount); got != "5746.30" {
			t.Fatalf("应收应为 5746.30，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "tingxie")); got != "4970.96" {
			t.Fatalf("听写折算价应为 4970.96，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "yingke")); got != "1775.34" {
			t.Fatalf("赢客折算价应为 1775.34，实际 %s", got)
		}
		assertItemTotalMatches(t, order)
		if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "1775.00" {
			t.Fatalf("听写额度应为 1775，实际 %s", got)
		}
		// 赢客额度：2,000 × 108 / 365 = 591.78… → 592。
		if got := money(string(activated.Products["yingke"]["person"].Granted)); got != "592.00" {
			t.Fatalf("赢客额度应为 592，实际 %s", got)
		}
	})

	t.Run("试用转正式 +365 天收全年价，手动改短同样折算", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			days     int
			wantList string
			paid     string
		}{
			{name: "默认+365天", days: 365, wantList: "16800.00", paid: "16800"},
			{name: "手动改108天", days: 108, wantList: "4970.96", paid: "4970.96"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				institution := env.createInstitution(
					fmt.Sprintf("试用转正式-%d-%s", tc.days, env.suffix),
					"口腔", []string{"口腔科"}, channelName, salesName,
				)
				if _, err := env.svc.ActivateTrial(ctx, institution.ID, billing.TrialActivationRequest{
					ProductCodes: []string{"tingxie"}, Days: 14,
				}, env.adminID); err != nil {
					t.Fatalf("试用开通失败: %v", err)
				}
				endDate := dateOnly(today.AddDate(0, 0, tc.days))
				activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
					ProductCodes: []string{"tingxie"},
					EndDate:      endDate,
					FromTrial:    true,
					Payment: billing.ActivationPayment{
						Mode: "paid", Amount: billing.Decimal(tc.paid), Date: dateOnly(today), Method: "对公转账",
					},
				}, env.adminID)
				if err != nil {
					t.Fatalf("试用转正式失败: %v", err)
				}
				order := latestActivationOrder(t, env, institution.ID)
				if got := money(order.ListAmount); got != tc.wantList {
					t.Fatalf("门市价应为 %s，实际 %s", tc.wantList, got)
				}
				if got := money(order.PaidAmount); got != tc.wantList {
					t.Fatalf("实收应为 %s，实际 %s", tc.wantList, got)
				}
				assertItemTotalMatches(t, order)
				wantQuota := "6000.00"
				if tc.days == 108 {
					wantQuota = "1775.00"
				}
				if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != wantQuota {
					t.Fatalf("额度应为 %s，实际 %s", wantQuota, got)
				}
			})
		}
	})
}

// TestFormalActivationNoticeUsesProratedAmount 验证通知函「服务费用」读的是订单折算后的
// 应收/实收金额，而不是年价。108 天听写收 4,970.96，通知函必须写 ¥ 4,970.96（已收讫）。
func TestFormalActivationNoticeUsesProratedAmount(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("通知函折算金额")
	institution := env.createInstitution("通知函折算金额眼科-"+env.suffix, "眼科", []string{"眼科"}, channelName, salesName)
	today := time.Now()
	endDate := today.AddDate(0, 0, 108).Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes:      []string{"tingxie"},
		EndDate:           endDate,
		AllowNoConsultant: true,
		Payment: billing.ActivationPayment{
			Mode: "paid", Amount: "4970.96", Date: today.Format("2006-01-02"), Method: "对公转账",
		},
	}, env.adminID); err != nil {
		t.Fatalf("108 天开通失败: %v", err)
	}
	documents := billing.NewDocumentService(env.svc, billing.NewStore(env.pool))
	document, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"})
	if err != nil {
		t.Fatalf("生成正式开通函失败: %v", err)
	}
	preview, err := documents.Preview(ctx, document.ID, env.adminID)
	if err != nil {
		t.Fatalf("预览正式开通函失败: %v", err)
	}
	assertLetterInfo(t, preview, "服务费用", "¥ 4,970.96（已收讫）")
}
