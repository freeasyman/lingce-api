package billing_test

// 正式开通「指定结束日期 + 额度按剩余天数折算」的集成测试（真实 PostgreSQL）。
//
// 规则（创始人拍板）：
//   · 剩余天数 = 结束日期 - 今天（今天算第 1 天、结束日不计）；
//   · 每单位额度 = round(标准基础量 × 天数 / 365)，最少 1；
//   · 结束日期必须 ≥ 今天 + 7 天、≤ 今天 + 36 个月，否则 400；
//   · 服务期 expired_on = 结束日期，额度行同事务挂到该合同行（period_id 非空）。
//
// 运行方式（与仓库其它 PG 集成测试一致，未设置 DSN 时 Skip）：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestFormalActivationEndDateQuota -count=1 -v

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// TestFormalActivationEndDateQuota 覆盖 365 天整年、142 天折算与边界校验。
func TestFormalActivationEndDateQuota(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	pricing, err := env.svc.GetPricing(ctx)
	if err != nil {
		t.Fatalf("读取价目失败: %v", err)
	}
	if len(pricing.Products) < 6 {
		t.Fatalf("价目应有 6 个产品，实际 %d", len(pricing.Products))
	}
	channelName, salesName := env.seedChannelWithSales("结束日期折算")
	// 服务端 today() 是日期零点，这里同样按日历日算，避免跨零点抖动。
	today := time.Now()
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }

	t.Run("endDate=今天+365 逐产品逐单位发整年标准量", func(t *testing.T) {
		endDate := dateOnly(today.AddDate(0, 0, 365))
		for _, product := range pricing.Products {
			product := product
			institution := env.createInstitution(
				fmt.Sprintf("结束日期365-%s-%s", product.Code, env.suffix),
				"口腔", []string{"口腔科"}, channelName, salesName,
			)
			activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
				ProductCodes:      []string{product.Code},
				EndDate:           endDate,
				AllowNoConsultant: true,
				Payment:           billing.ActivationPayment{Mode: "unpaid"},
			}, env.adminID)
			if err != nil {
				t.Fatalf("%s 开通失败: %v", product.Code, err)
			}
			if activated.End != endDate {
				t.Fatalf("%s 服务期到期日应为 %s，实际 %s", product.Code, endDate, activated.End)
			}
			for unit, want := range product.Units {
				granted := activated.Products[product.Code][unit].Granted
				if money(string(granted)) != money(string(want)) {
					t.Fatalf("%s/%s 一年应发标准量 %s，实际 %s", product.Code, unit, want, granted)
				}
			}
		}
	})

	t.Run("endDate=今天+142 听写按公式折算并挂合同行", func(t *testing.T) {
		const days = 142
		endDate := dateOnly(today.AddDate(0, 0, days))
		institution := env.createInstitution("结束日期142-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           endDate,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("142 天开通失败: %v", err)
		}

		base := 0.0
		for _, product := range pricing.Products {
			if product.Code == "tingxie" {
				parsed, err := strconv.ParseFloat(string(product.Units["person"]), 64)
				if err != nil {
					t.Fatalf("解析听写标准量失败: %v", err)
				}
				base = parsed
			}
		}
		if base == 0 {
			t.Fatalf("价目里没有听写 person 标准量")
		}
		want := int64(math.Round(base * float64(days) / 365))
		if want < 1 {
			want = 1
		}
		got := activated.Products["tingxie"]["person"].Granted
		if money(string(got)) != fmt.Sprintf("%d.00", want) {
			t.Fatalf("142 天听写额度应为 round(%.0f × %d / 365) = %d，实际 %s",
				base, days, want, got)
		}
		// 任务书给的示例：听写 6,000 → 2,334（≈2,335），这里再钉一次绝对值。
		if base == 6000 && want != 2334 {
			t.Fatalf("6,000 × 142 / 365 应四舍五入为 2,334，实际公式得 %d", want)
		}

		// 事务内：合同行 expired_on = endDate，额度行 period_id 非空且挂在合同行上。
		periodID := assertSingleActivePeriod(t, ctx, env.pool, institution.ID)
		var expiredOn string
		if err := env.pool.QueryRow(ctx, `
SELECT to_char(expired_on,'YYYY-MM-DD') FROM subscription_periods WHERE id = $1`, periodID).Scan(&expiredOn); err != nil {
			t.Fatalf("读取合同行到期日失败: %v", err)
		}
		if expiredOn != endDate {
			t.Fatalf("合同行 expired_on 应为 %s，实际 %s", endDate, expiredOn)
		}
		assertEntitlementsUsePeriod(t, ctx, env.pool, institution.ID, periodID)
		assertNoNullPeriodEntitlements(t, ctx, env.pool, institution.ID)
		assertProductActive(t, ctx, env.pool, institution.ID, "tingxie")
	})

	t.Run("endDate=今天+6 → 400", func(t *testing.T) {
		institution := env.createInstitution("结束日期6天-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		module := billing.NewModule(env.pool)
		mux := http.NewServeMux()
		module.RegisterRoutes(mux, batch3JWTSecret, "")
		token := batch3Token(t, env.adminID)
		body := fmt.Sprintf(`{"productCodes":["tingxie"],"endDate":%q}`, dateOnly(today.AddDate(0, 0, 6)))
		response := batch3Request(t, mux, http.MethodPost,
			fmt.Sprintf("/api/v1/ops/billing/institutions/%d/activate-formal", institution.ID), token, body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("endDate=今天+6 应返回 400，实际 %d body=%s", response.Code, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), "7 天") {
			t.Fatalf("400 提示应说明最少 7 天，实际 %s", response.Body.String())
		}
	})

	t.Run("endDate=今天+37个月 → 400", func(t *testing.T) {
		institution := env.createInstitution("结束日期37月-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		module := billing.NewModule(env.pool)
		mux := http.NewServeMux()
		module.RegisterRoutes(mux, batch3JWTSecret, "")
		token := batch3Token(t, env.adminID)
		body := fmt.Sprintf(`{"productCodes":["tingxie"],"endDate":%q}`, dateOnly(today.AddDate(0, 37, 0)))
		response := batch3Request(t, mux, http.MethodPost,
			fmt.Sprintf("/api/v1/ops/billing/institutions/%d/activate-formal", institution.ID), token, body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("endDate=今天+37个月 应返回 400，实际 %d body=%s", response.Code, response.Body.String())
		}
		if !strings.Contains(response.Body.String(), "36 个月") {
			t.Fatalf("400 提示应说明最多 36 个月，实际 %s", response.Body.String())
		}
	})
}
