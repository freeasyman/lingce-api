package billing_test

// 续期「重新勾选产品」的集成测试（真实 PostgreSQL）。
//
// 创始人确认口径：
//   · 续费 = 买下一期，勾选 = 下一期要续的产品（可减、可加）；
//   · 未勾选的现有产品：额度/period_end 都不动，下期不发额度、价格不含它；
//   · 新勾选产品：下期新建 official 行（标准量 × 系数、结转 0、period_id = 续费后合同行），
//     写 grant 流水，价格含它；本期不生效；
//   · 续了的产品：下期发标准量 × 系数 + 上期 leftover（既有规则）；
//   · 不传 productCodes：沿用当前全部正式产品（向后兼容）。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestRenewProductSelection -count=1 -v

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// officialRowSnapshot 是测试读取的一条 official 额度行快照。
type officialRowSnapshot struct {
	Granted       string
	Used          string
	Rollover      string
	Balance       string
	PeriodEnd     string
	Status        string
	PeriodID      int64
	EffectiveFrom string
}

func readOfficialRow(t *testing.T, env *billingTestEnv, tenantID int64, code string) officialRowSnapshot {
	t.Helper()
	var row officialRowSnapshot
	if err := env.pool.QueryRow(env.ctx, `
SELECT granted::text, used::text, rollover_bal::text, balance::text,
       to_char(period_end, 'YYYY-MM-DD'), status, COALESCE(period_id, 0),
       COALESCE(to_char(effective_from, 'YYYY-MM-DD'), '')
FROM product_entitlements
WHERE tenant_id = $1
  AND product_code = $2
  AND unit = 'person'
  AND edition = 'standard'
  AND quota_type = 'official'`, tenantID, code).Scan(
		&row.Granted, &row.Used, &row.Rollover, &row.Balance,
		&row.PeriodEnd, &row.Status, &row.PeriodID, &row.EffectiveFrom); err != nil {
		t.Fatalf("读取 %s official 额度行失败: %v", code, err)
	}
	return row
}

func activePeriodID(t *testing.T, env *billingTestEnv, tenantID int64) int64 {
	t.Helper()
	var id int64
	if err := env.pool.QueryRow(env.ctx, `
SELECT id
FROM subscription_periods
WHERE tenant_id = $1 AND status = 'active'
ORDER BY id DESC
LIMIT 1`, tenantID).Scan(&id); err != nil {
		t.Fatalf("读取 active 服务期失败: %v", err)
	}
	return id
}

// purchaseGrantCount 返回某产品从「续期至 ...」发放的 grant 流水条数与金额和。
func renewalGrantInfo(t *testing.T, env *billingTestEnv, tenantID int64, code string) (count int, amount string) {
	t.Helper()
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*), COALESCE(sum(amount), 0)::text
FROM entitlement_ledger
WHERE tenant_id = $1
  AND product_code = $2
  AND type = 'grant'
  AND source = 'purchase'
  AND reason LIKE '续期至 %'`, tenantID, code).Scan(&count, &amount); err != nil {
		t.Fatalf("读取 %s 续期 grant 流水失败: %v", code, err)
	}
	return count, amount
}

func TestRenewProductSelection(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("续期产品勾选")
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }
	baseEndDate := dateOnly(time.Now().AddDate(0, 0, 365))
	baseEnd, _ := time.Parse("2006-01-02", baseEndDate)
	dateAfterBase := func(days int) string { return baseEnd.AddDate(0, 0, days).Format("2006-01-02") }

	activate := func(t *testing.T, label string, codes []string) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("续期勾选%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      codes,
			EndDate:           baseEndDate,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("开通 %v 失败: %v", codes, err)
		}
		return activated
	}
	renew := func(t *testing.T, institution *billing.Institution, endDate string, codes []string) *billing.Institution {
		t.Helper()
		renewed, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode:         "custom",
			EndDate:      endDate,
			ProductCodes: codes,
		}, env.adminID)
		if err != nil {
			t.Fatalf("续期 productCodes=%v 失败: %v", codes, err)
		}
		return renewed
	}
	orderCodes := func(order activationOrder) []string {
		codes := make([]string, 0, len(order.Items))
		for _, item := range order.Items {
			codes = append(codes, item.ProductCode)
		}
		return codes
	}
	assertOrderCodes := func(t *testing.T, order activationOrder, want ...string) {
		t.Helper()
		got := orderCodes(order)
		if len(got) != len(want) {
			t.Fatalf("订单 items 应为 %v，实际 %v", want, got)
		}
		for _, code := range want {
			found := false
			for _, item := range got {
				if item == code {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("订单 items 缺少 %s，实际 %v", code, got)
			}
		}
		assertItemTotalMatches(t, order)
	}

	t.Run("减产品：勾掉赢客，只续听写", func(t *testing.T) {
		institution := activate(t, "减产品", []string{"yingke", "tingxie"})
		beforeYingke := readOfficialRow(t, env, institution.ID, "yingke")
		renewed := renew(t, institution, dateAfterBase(365), []string{"tingxie"})

		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "tingxie")
		if got := money(itemPriceOf(t, order, "tingxie")); got != "16800.00" {
			t.Fatalf("听写 item.price 应为 16800.00，实际 %s", got)
		}
		if got := money(order.ListAmount); got != "16800.00" {
			t.Fatalf("门市价应只含听写 16800.00，实际 %s", got)
		}
		// 听写续了：标准 6000 + 上期 leftover 6000。
		tingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if got := money(tingxie.Granted); got != "12000.00" {
			t.Fatalf("听写续期额度应为 12000.00，实际 %s", got)
		}
		// 未勾选的赢客：额度、period_end、状态都不动。
		afterYingke := readOfficialRow(t, env, institution.ID, "yingke")
		if afterYingke != beforeYingke {
			t.Fatalf("未勾选的赢客额度行不应变化：before=%+v after=%+v", beforeYingke, afterYingke)
		}
		if _, ok := renewed.Products["yingke"]; !ok {
			t.Fatalf("未勾选产品的本期额度仍应存在（本期已付费）")
		}
		if _, ok := renewed.Products["tingxie"]; !ok {
			t.Fatalf("续了的听写应存在")
		}
	})

	t.Run("加产品：勾一个原本没有的赢客（180 天按系数折算）", func(t *testing.T) {
		institution := activate(t, "加产品", []string{"tingxie"})
		periodID := activePeriodID(t, env, institution.ID)
		renewed := renew(t, institution, dateAfterBase(180), []string{"tingxie", "yingke"})

		// 听写 8284.93 + 赢客 2958.90 = 11243.83，items 合计必须等于门市价。
		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "tingxie", "yingke")
		if got := money(itemPriceOf(t, order, "yingke")); got != "2958.90" {
			t.Fatalf("赢客 item.price 应为 2958.90，实际 %s", got)
		}
		if got := money(order.ListAmount); got != "11243.83" {
			t.Fatalf("门市价应为 11243.83，实际 %s", got)
		}
		// 听写续了：标准 2,959 + 上期 leftover 6,000 = 8,959。
		if got := money(readOfficialRow(t, env, institution.ID, "tingxie").Granted); got != "8959.00" {
			t.Fatalf("听写续期额度应为 8959.00，实际 %s", got)
		}
		// 赢客新 official 行：2000 × 180/365 = 986，结转 0，period_id 指向续费后的合同行。
		yingke := readOfficialRow(t, env, institution.ID, "yingke")
		if got := money(yingke.Granted); got != "986.00" {
			t.Fatalf("赢客下期额度应为 986.00，实际 %s", got)
		}
		if got := money(yingke.Balance); got != "986.00" {
			t.Fatalf("赢客下期余额应为 986.00，实际 %s", got)
		}
		if got := money(yingke.Rollover); got != "0.00" {
			t.Fatalf("新勾选产品结转应为 0.00，实际 %s", got)
		}
		if yingke.PeriodEnd != dateAfterBase(180) {
			t.Fatalf("赢客 period_end 应为 %s，实际 %s", dateAfterBase(180), yingke.PeriodEnd)
		}
		if yingke.Status != "active" {
			t.Fatalf("赢客下期状态应为 active，实际 %s", yingke.Status)
		}
		if yingke.PeriodID == 0 || yingke.PeriodID != periodID {
			t.Fatalf("赢客 period_id 应为续费后的合同行 %d，实际 %d", periodID, yingke.PeriodID)
		}
		if count, amount := renewalGrantInfo(t, env, institution.ID, "yingke"); count != 1 || money(amount) != "986.00" {
			t.Fatalf("赢客应有 1 条 986.00 的续期 grant 流水，实际 count=%d amount=%s", count, amount)
		}
		if _, ok := renewed.Products["yingke"]; !ok {
			t.Fatalf("赢客下期应出现在机构产品中")
		}
	})

	t.Run("全换：减掉听写、加合规", func(t *testing.T) {
		institution := activate(t, "全换", []string{"yingke", "tingxie"})
		beforeTingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		periodID := activePeriodID(t, env, institution.ID)
		renew(t, institution, dateAfterBase(365), []string{"yingke", "hegui"})

		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "yingke", "hegui")
		// 赢客 6000 + 合规 12000 = 18000。
		if got := money(order.ListAmount); got != "18000.00" {
			t.Fatalf("门市价应为 18000.00，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "hegui")); got != "12000.00" {
			t.Fatalf("合规 item.price 应为 12000.00，实际 %s", got)
		}
		// 未勾选的听写行不变。
		afterTingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if afterTingxie != beforeTingxie {
			t.Fatalf("未勾选的听写额度行不应变化：before=%+v after=%+v", beforeTingxie, afterTingxie)
		}
		// 新勾选的合规：6000、结转 0、挂续费后的合同行。
		hegui := readOfficialRow(t, env, institution.ID, "hegui")
		if got := money(hegui.Granted); got != "6000.00" {
			t.Fatalf("合规下期额度应为 6000.00，实际 %s", got)
		}
		if got := money(hegui.Rollover); got != "0.00" {
			t.Fatalf("合规结转应为 0.00，实际 %s", got)
		}
		if hegui.PeriodEnd != dateAfterBase(365) {
			t.Fatalf("合规 period_end 应为 %s，实际 %s", dateAfterBase(365), hegui.PeriodEnd)
		}
		if hegui.PeriodID != periodID {
			t.Fatalf("合规 period_id 应为 %d，实际 %d", periodID, hegui.PeriodID)
		}
		if count, amount := renewalGrantInfo(t, env, institution.ID, "hegui"); count != 1 || money(amount) != "6000.00" {
			t.Fatalf("合规应有 1 条 6000.00 的续期 grant 流水，实际 count=%d amount=%s", count, amount)
		}
	})

	t.Run("只有 trial 行的产品：视为没有 official 可用行，走新勾选逻辑", func(t *testing.T) {
		institution := env.createInstitution(
			"续期勾选试用行-"+env.suffix, "口腔", []string{"口腔科"}, channelName, salesName)
		if _, err := env.svc.ActivateTrial(ctx, institution.ID, billing.TrialActivationRequest{
			ProductCodes:      []string{"yingke"},
			Days:              14,
			AllowNoConsultant: true,
		}, env.adminID); err != nil {
			t.Fatalf("试用开通赢客失败: %v", err)
		}
		// 试用转正式只开通听写，赢客保留一条 trial 行（没有 official 行）。
		if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           baseEndDate,
			FromTrial:         true,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID); err != nil {
			t.Fatalf("转正式开通听写失败: %v", err)
		}
		renew(t, institution, dateAfterBase(365), []string{"tingxie", "yingke"})

		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "tingxie", "yingke")
		// 赢客走新勾选逻辑：下期新建 official 行 2,000、结转 0。
		yingke := readOfficialRow(t, env, institution.ID, "yingke")
		if got := money(yingke.Granted); got != "2000.00" {
			t.Fatalf("赢客下期 official 额度应为 2000.00，实际 %s", got)
		}
		if got := money(yingke.Rollover); got != "0.00" {
			t.Fatalf("赢客结转应为 0.00，实际 %s", got)
		}
		if yingke.PeriodEnd != dateAfterBase(365) {
			t.Fatalf("赢客 period_end 应为 %s，实际 %s", dateAfterBase(365), yingke.PeriodEnd)
		}
		// 原 trial 行续期时被清零。
		var trialStatus, trialBalance string
		if err := env.pool.QueryRow(env.ctx, `
SELECT status, balance::text
FROM product_entitlements
WHERE tenant_id = $1 AND product_code = 'yingke'
  AND edition = 'trial' AND quota_type = 'trial'
  AND unit = 'person'`, institution.ID).Scan(&trialStatus, &trialBalance); err != nil {
			t.Fatalf("读取赢客 trial 行失败: %v", err)
		}
		if trialStatus != "cleared" || money(trialBalance) != "0.00" {
			t.Fatalf("赢客 trial 行应被清零，实际 status=%s balance=%s", trialStatus, trialBalance)
		}
	})

	t.Run("全不选 → 400", func(t *testing.T) {
		institution := activate(t, "全不选", []string{"tingxie"})
		module := billing.NewModule(env.pool)
		mux := http.NewServeMux()
		module.RegisterRoutes(mux, batch3JWTSecret, "")
		token := batch3Token(t, env.adminID)

		for _, body := range []string{
			`{"mode":"year","productCodes":[]}`,
			`{"mode":"year","product_codes":[]}`,
		} {
			response := batch3Request(t, mux, http.MethodPost,
				fmt.Sprintf("/api/v1/ops/billing/institutions/%d/renew", institution.ID), token, body)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("全不选应返回 400，body=%s 实际 %d body=%s", body, response.Code, response.Body.String())
			}
		}
		// 不存在的产品同样 400，且不应该产生续期订单。
		response := batch3Request(t, mux, http.MethodPost,
			fmt.Sprintf("/api/v1/ops/billing/institutions/%d/renew", institution.ID), token,
			`{"mode":"year","productCodes":["not-a-product"]}`)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("不在价目表的产品应返回 400，实际 %d body=%s", response.Code, response.Body.String())
		}
	})

	t.Run("不传 productCodes：沿用当前全部正式产品（向后兼容）", func(t *testing.T) {
		institution := activate(t, "兼容", []string{"yingke", "tingxie"})
		renewed := renew(t, institution, dateAfterBase(365), nil)

		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "yingke", "tingxie")
		if got := money(order.ListAmount); got != "22800.00" {
			t.Fatalf("门市价应为 22800.00，实际 %s", got)
		}
		// 两个产品都续：标准 + 上期 leftover。
		if got := money(readOfficialRow(t, env, institution.ID, "yingke").Granted); got != "4000.00" {
			t.Fatalf("赢客续期额度应为 4000.00，实际 %s", got)
		}
		if got := money(readOfficialRow(t, env, institution.ID, "tingxie").Granted); got != "12000.00" {
			t.Fatalf("听写续期额度应为 12000.00，实际 %s", got)
		}
		for _, code := range []string{"yingke", "tingxie"} {
			if _, ok := renewed.Products[code]; !ok {
				t.Fatalf("%s 应存在", code)
			}
		}
	})

	t.Run("375 天 + annual + 勾选子集：额度=标准量、价格=年价子集之和", func(t *testing.T) {
		institution := activate(t, "375子集", []string{"yingke", "tingxie"})
		// 把听写上期额度扣完，使续期结果只留下本次标准量。
		deductPersonQuota(t, env, institution.ID, 6000)
		beforeYingke := readOfficialRow(t, env, institution.ID, "yingke")

		renewed := renew(t, institution, dateAfterBase(375), []string{"tingxie"})
		order := latestActivationOrder(t, env, institution.ID)
		assertOrderCodes(t, order, "tingxie")
		if got := money(order.ListAmount); got != "16800.00" {
			t.Fatalf("门市价应为年价子集之和 16800.00，实际 %s", got)
		}
		if got := money(itemPriceOf(t, order, "tingxie")); got != "16800.00" {
			t.Fatalf("听写 item.price 应为 16800.00，实际 %s", got)
		}
		tingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if got := money(tingxie.Granted); got != "6000.00" {
			t.Fatalf("375 天 annual 应发标准量 6000.00，实际 %s", got)
		}
		if got := strings.TrimSpace(money(tingxie.Rollover)); got != "0.00" {
			t.Fatalf("上期已扣完，结转应为 0.00，实际 %s", got)
		}
		if afterYingke := readOfficialRow(t, env, institution.ID, "yingke"); afterYingke != beforeYingke {
			t.Fatalf("未勾选的赢客额度行不应变化：before=%+v after=%+v", beforeYingke, afterYingke)
		}
		if _, ok := renewed.Products["yingke"]; !ok {
			t.Fatalf("未勾选产品的本期额度仍应存在")
		}
	})
}
