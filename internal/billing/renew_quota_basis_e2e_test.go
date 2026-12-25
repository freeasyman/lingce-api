package billing_test

// 续期「天数超过一年时二选一」的集成测试（真实 PostgreSQL）。
//
// 口径与正式开通一致：
//   · addedDays = 新到期日 - 续费起点（续费起点 = 当前到期日与今天取较晚者）；
//   · addedDays > 365 → 默认 annual（标准年量、年价），prorated 才按 addedDays/365；
//   · addedDays ≤ 365 → 一律按天折算（365 天与标准年等价）；
//   · 续期额度 = 折算后的标准量 + 原样结转的 leftover；leftover 不随天数折算；
//   · 非法 quotaBasis → 400。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestRenewQuotaBasis -count=1 -v

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// deductPersonQuota 通过真实扣量把上期额度清零或消耗一部分，用于构造续期 leftover 场景。
func deductPersonQuota(t *testing.T, env *billingTestEnv, tenantID int64, amount float64) {
	t.Helper()
	svc := billing.NewService(billing.NewStore(env.pool))
	if _, err := svc.Deduct(env.ctx, billing.DeductInput{
		TenantID:       tenantID,
		ProductCode:    "tingxie",
		Items:          []billing.DeductItem{{Unit: "person", Amount: amount}},
		IdempotencyKey: fmt.Sprintf("test:renew-quota-basis:%d-%g", tenantID, amount),
		Reason:         "测试构造续期上期余额",
	}); err != nil {
		t.Fatalf("构造续期上期余额失败: %v", err)
	}
}

func TestRenewQuotaBasis(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("续期额度口径")
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }
	baseEnd := time.Now().AddDate(0, 0, 365)

	// activateTingxie 开通听写 365 天，再把上期额度全部扣完，只有标准量留在续期结果里。
	activateTingxie := func(t *testing.T, label string, drain bool) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("续期%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           dateOnly(baseEnd),
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID); err != nil {
			t.Fatalf("听写开通失败: %v", err)
		}
		if drain {
			deductPersonQuota(t, env, institution.ID, 6000)
		}
		return institution
	}

	renew := func(t *testing.T, institution *billing.Institution, addedDays int, basis string) *billing.Institution {
		t.Helper()
		renewed, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode:       "custom",
			EndDate:    dateOnly(baseEnd.AddDate(0, 0, addedDays)),
			QuotaBasis: basis,
		}, env.adminID)
		if err != nil {
			t.Fatalf("续期 %d 天 basis=%q 失败: %v", addedDays, basis, err)
		}
		return renewed
	}

	assertRenewed := func(t *testing.T, renewed *billing.Institution, wantQuota, wantPrice string) {
		t.Helper()
		if got := money(string(renewed.Products["tingxie"]["person"].Granted)); got != wantQuota {
			t.Fatalf("听写续期额度应为 %s，实际 %s", wantQuota, got)
		}
		order := latestActivationOrder(t, env, renewed.ID)
		if got := money(order.ListAmount); got != wantPrice {
			t.Fatalf("续期门市价应为 %s，实际 %s", wantPrice, got)
		}
		if got := money(order.TotalAmount); got != wantPrice {
			t.Fatalf("续期 total_amount 应为 %s，实际 %s", wantPrice, got)
		}
		if got := money(order.PayableAmount); got != wantPrice {
			t.Fatalf("续期应收应为 %s，实际 %s", wantPrice, got)
		}
		if got := money(itemPriceOf(t, order, "tingxie")); got != wantPrice {
			t.Fatalf("续期 item.price 应为 %s，实际 %s", wantPrice, got)
		}
		assertItemTotalMatches(t, order)
	}

	t.Run("375天 默认/annual 发标准年量、收年价（听写 6,000 / 16,800）", func(t *testing.T) {
		for _, basis := range []string{"", billing.QuotaBasisAnnual} {
			basis := basis
			label := basis
			if label == "" {
				label = "default"
			}
			t.Run(label, func(t *testing.T) {
				institution := activateTingxie(t, fmt.Sprintf("375-%s", label), true)
				renewed := renew(t, institution, 375, basis)
				assertRenewed(t, renewed, "6000.00", "16800.00")
			})
		}
	})

	t.Run("375天 prorated 听写 6,164 人次、门市价 17,260.27", func(t *testing.T) {
		institution := activateTingxie(t, "375-prorated", true)
		renewed := renew(t, institution, 375, billing.QuotaBasisProrated)
		assertRenewed(t, renewed, "6164.00", "17260.27")
	})

	t.Run("365天 两种 basis 结果一致且等于标准年", func(t *testing.T) {
		for _, basis := range []string{"", billing.QuotaBasisAnnual, billing.QuotaBasisProrated} {
			basis := basis
			label := basis
			if label == "" {
				label = "default"
			}
			t.Run(label, func(t *testing.T) {
				institution := activateTingxie(t, fmt.Sprintf("365-%s", label), true)
				renewed := renew(t, institution, 365, basis)
				assertRenewed(t, renewed, "6000.00", "16800.00")
			})
		}
	})

	t.Run("180天 两种 basis 都按天折算（听写 2,959 / 8,284.93）", func(t *testing.T) {
		for _, basis := range []string{billing.QuotaBasisAnnual, billing.QuotaBasisProrated} {
			basis := basis
			t.Run(basis, func(t *testing.T) {
				institution := activateTingxie(t, fmt.Sprintf("180-%s", basis), true)
				renewed := renew(t, institution, 180, basis)
				assertRenewed(t, renewed, "2959.00", "8284.93")
			})
		}
	})

	t.Run("leftover 原样滚动：annual 标准量原样，prorated 标准量按系数折", func(t *testing.T) {
		t.Run("375天 annual：标准 6,000 + 结转 6,000 = 12,000", func(t *testing.T) {
			institution := activateTingxie(t, "leftover-annual", false)
			renewed := renew(t, institution, 375, billing.QuotaBasisAnnual)
			assertRenewed(t, renewed, "12000.00", "16800.00")
		})
		t.Run("180天 prorated：标准 2,959 + 结转 5,000 = 7,959", func(t *testing.T) {
			institution := activateTingxie(t, "leftover-prorated", false)
			deductPersonQuota(t, env, institution.ID, 1000)
			renewed := renew(t, institution, 180, billing.QuotaBasisProrated)
			assertRenewed(t, renewed, "7959.00", "8284.93")
		})
	})

	t.Run("非法 quotaBasis → 400", func(t *testing.T) {
		institution := env.createInstitution("续期非法口径-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		module := billing.NewModule(env.pool)
		mux := http.NewServeMux()
		module.RegisterRoutes(mux, batch3JWTSecret, "")
		token := batch3Token(t, env.adminID)
		body := fmt.Sprintf(`{"mode":"custom","endDate":%q,"quotaBasis":"bogus"}`,
			dateOnly(baseEnd.AddDate(0, 0, 375)))
		response := batch3Request(t, mux, http.MethodPost,
			fmt.Sprintf("/api/v1/ops/billing/institutions/%d/renew", institution.ID), token, body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("非法 quotaBasis 应返回 400，实际 %d body=%s", response.Code, response.Body.String())
		}
	})
}
