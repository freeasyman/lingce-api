package billing_test

// 正式开通「结束日期超过一年时二选一」的集成测试（真实 PostgreSQL）。
//
// 创始人拍板口径：
//   · days < 365 → 照旧按天折算（额度与门市价都 × days/365）；
//   · days = 365 → 标准年（两种 basis 结果一致）；
//   · days > 365 → quotaBasis=annual（默认）发标准年量、收年价，只延长有效期；
//     quotaBasis=prorated 才按实际天数同比例增加额度与门市价；
//   · 非法 quotaBasis → 400。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestFormalActivationQuotaBasis -count=1 -v

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// TestFormalActivationQuotaBasis 覆盖 375 / 365 / 108 三种天数与 annual/prorated 两种口径。
func TestFormalActivationQuotaBasis(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	pricing, err := env.svc.GetPricing(ctx)
	if err != nil {
		t.Fatalf("读取价目失败: %v", err)
	}
	channelName, salesName := env.seedChannelWithSales("一年以上额度口径")
	today := time.Now()
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }

	t.Run("375天 annual 逐产品发标准年量与年价（听写 6,000 / 16,800）", func(t *testing.T) {
		endDate := dateOnly(today.AddDate(0, 0, 375))
		for _, product := range pricing.Products {
			product := product
			institution := env.createInstitution(
				fmt.Sprintf("年度375-%s-%s", product.Code, env.suffix),
				"口腔", []string{"口腔科"}, channelName, salesName,
			)
			activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
				ProductCodes:      []string{product.Code},
				EndDate:           endDate,
				QuotaBasis:        billing.QuotaBasisAnnual,
				AllowNoConsultant: true,
				Payment:           billing.ActivationPayment{Mode: "unpaid"},
			}, env.adminID)
			if err != nil {
				t.Fatalf("%s 375 天 annual 开通失败: %v", product.Code, err)
			}
			// 逐产品、逐单位：额度必须恰好等于标准年量（不会被 375 天放大）。
			for unit, want := range product.Units {
				granted := activated.Products[product.Code][unit].Granted
				if money(string(granted)) != money(string(want)) {
					t.Fatalf("%s/%s 375 天 annual 应发标准年量 %s，实际 %s",
						product.Code, unit, want, granted)
				}
			}
			order := latestActivationOrder(t, env, institution.ID)
			wantPrice := money(string(product.Price))
			if got := money(order.ListAmount); got != wantPrice {
				t.Fatalf("%s 375 天 annual 门市价应为年价 %s，实际 %s", product.Code, wantPrice, got)
			}
			if got := money(order.TotalAmount); got != wantPrice {
				t.Fatalf("%s 375 天 annual total_amount 应为 %s，实际 %s", product.Code, wantPrice, got)
			}
			if got := money(itemPriceOf(t, order, product.Code)); got != wantPrice {
				t.Fatalf("%s 375 天 annual item.price 应为年价 %s，实际 %s", product.Code, wantPrice, got)
			}
			assertItemTotalMatches(t, order)
			if product.Code == "tingxie" {
				if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "6000.00" {
					t.Fatalf("听写 375 天 annual 额度应为 6000，实际 %s", got)
				}
				if got := money(order.ListAmount); got != "16800.00" {
					t.Fatalf("听写 375 天 annual 门市价应为 16800，实际 %s", got)
				}
			}
		}
	})

	t.Run("375天 prorated 听写 6,164 人次、门市价 17,260.27", func(t *testing.T) {
		institution := env.createInstitution("年度375-折算-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		endDate := dateOnly(today.AddDate(0, 0, 375))
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           endDate,
			QuotaBasis:        billing.QuotaBasisProrated,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("听写 375 天 prorated 开通失败: %v", err)
		}
		// 额度：6,000 × 375 / 365 = 6,164.38… → 6,164。
		// 门市价：16,800 × 375 / 365 = 17,260.2739… → 17,260.27。
		if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "6164.00" {
			t.Fatalf("听写 375 天 prorated 额度应为 6164，实际 %s", got)
		}
		order := latestActivationOrder(t, env, institution.ID)
		if got := money(order.ListAmount); got != "17260.27" {
			t.Fatalf("听写 375 天 prorated 门市价应为 17260.27，实际 %s", got)
		}
		if got := money(order.TotalAmount); got != "17260.27" {
			t.Fatalf("听写 375 天 prorated total_amount 应为 17260.27，实际 %s", got)
		}
		if got := money(order.PayableAmount); got != "17260.27" {
			t.Fatalf("听写 375 天 prorated 应收应为 17260.27，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "tingxie")); got != "17260.27" {
			t.Fatalf("听写 375 天 prorated item.price 应为 17260.27，实际 %s", got)
		}
		assertItemTotalMatches(t, order)
	})

	t.Run("365天 两种 basis 结果一致且等于标准年", func(t *testing.T) {
		endDate := dateOnly(today.AddDate(0, 0, 365))
		for _, basis := range []string{"", billing.QuotaBasisAnnual, billing.QuotaBasisProrated} {
			basis := basis
			label := basis
			if label == "" {
				label = "default"
			}
			t.Run(label, func(t *testing.T) {
				institution := env.createInstitution(
					fmt.Sprintf("年度365-%s-%s", label, env.suffix),
					"口腔", []string{"口腔科"}, channelName, salesName,
				)
				activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
					ProductCodes:      []string{"tingxie"},
					EndDate:           endDate,
					QuotaBasis:        basis,
					AllowNoConsultant: true,
					Payment:           billing.ActivationPayment{Mode: "unpaid"},
				}, env.adminID)
				if err != nil {
					t.Fatalf("365 天 basis=%q 开通失败: %v", basis, err)
				}
				if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "6000.00" {
					t.Fatalf("365 天 basis=%q 额度应等于标准年 6000，实际 %s", basis, got)
				}
				order := latestActivationOrder(t, env, institution.ID)
				if got := money(order.ListAmount); got != "16800.00" {
					t.Fatalf("365 天 basis=%q 门市价应等于年价 16800，实际 %s", basis, got)
				}
				if got := money(itemPriceOf(t, order, "tingxie")); got != "16800.00" {
					t.Fatalf("365 天 basis=%q item.price 应为 16800，实际 %s", basis, got)
				}
				assertItemTotalMatches(t, order)
			})
		}
	})

	t.Run("108天 两种 basis 都按天折算（忽略 quotaBasis）", func(t *testing.T) {
		endDate := dateOnly(today.AddDate(0, 0, 108))
		for _, basis := range []string{billing.QuotaBasisAnnual, billing.QuotaBasisProrated} {
			basis := basis
			t.Run(basis, func(t *testing.T) {
				institution := env.createInstitution(
					fmt.Sprintf("年度108-%s-%s", basis, env.suffix),
					"口腔", []string{"口腔科"}, channelName, salesName,
				)
				activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
					ProductCodes:      []string{"tingxie"},
					EndDate:           endDate,
					QuotaBasis:        basis,
					AllowNoConsultant: true,
					Payment:           billing.ActivationPayment{Mode: "unpaid"},
				}, env.adminID)
				if err != nil {
					t.Fatalf("108 天 basis=%q 开通失败: %v", basis, err)
				}
				if got := money(string(activated.Products["tingxie"]["person"].Granted)); got != "1775.00" {
					t.Fatalf("108 天 basis=%q 额度应为 1775，实际 %s", basis, got)
				}
				order := latestActivationOrder(t, env, institution.ID)
				if got := money(order.ListAmount); got != "4970.96" {
					t.Fatalf("108 天 basis=%q 门市价应为 4970.96，实际 %s", basis, got)
				}
				if got := money(itemPriceOf(t, order, "tingxie")); got != "4970.96" {
					t.Fatalf("108 天 basis=%q item.price 应为 4970.96，实际 %s", basis, got)
				}
				assertItemTotalMatches(t, order)
			})
		}
	})

	t.Run("非法 quotaBasis → 400", func(t *testing.T) {
		institution := env.createInstitution("非法口径-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		module := billing.NewModule(env.pool)
		mux := http.NewServeMux()
		module.RegisterRoutes(mux, batch3JWTSecret, "")
		token := batch3Token(t, env.adminID)
		body := fmt.Sprintf(`{"productCodes":["tingxie"],"endDate":%q,"quotaBasis":"bogus"}`,
			dateOnly(today.AddDate(0, 0, 375)))
		response := batch3Request(t, mux, http.MethodPost,
			fmt.Sprintf("/api/v1/ops/billing/institutions/%d/activate-formal", institution.ID), token, body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("非法 quotaBasis 应返回 400，实际 %d body=%s", response.Code, response.Body.String())
		}
	})
}

// TestFormalActivationAnnualNotice 验证 375 天 annual 的通知函写的是最终写入的标准年量
// 与订单应收年价：听写 6,000 人次、服务费用 ¥16,800（已收讫），不出现按天折算金额。
func TestFormalActivationAnnualNotice(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("年度通知函金额")
	institution := env.createInstitution("年度通知函-"+env.suffix, "眼科", []string{"眼科"}, channelName, salesName)
	today := time.Now()
	endDate := today.AddDate(0, 0, 375).Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes:      []string{"tingxie"},
		EndDate:           endDate,
		QuotaBasis:        billing.QuotaBasisAnnual,
		AllowNoConsultant: true,
		Payment: billing.ActivationPayment{
			Mode: "paid", Amount: "16800", Date: today.Format("2006-01-02"), Method: "对公转账",
		},
	}, env.adminID); err != nil {
		t.Fatalf("375 天 annual 开通失败: %v", err)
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
	assertLetterInfo(t, preview, "服务费用", "¥ 16,800（已收讫）")
	assertLetterProduct(t, preview, "听写病历", "6,000 人次接诊")
}
