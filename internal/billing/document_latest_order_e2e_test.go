package billing_test

// 通知函按「最近一次正式订单」取数的集成测试（真实 PostgreSQL）。
//
// 口径（创始人确认）：
//   · 通知函 = 最近一张开通/续费订单：产品取该单 items，额度取这些产品当前生效的额度；
//   · 金额取该单应收/实收，未收满仍显示「以双方合同约定为准」；
//   · 服务期限取当前合同期（续费后 = 新到期日）；
//   · 续费成功后自动生成一份新函（编号递增），试用函逻辑与首次开通行为不变。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestRenewalNoticeLetterUsesLatestOrder -count=1 -v

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	billingpdf "github.com/freeasyman/lingce-api/internal/billing/pdf"
)

// assertLetterOmitsProduct 断言通知函产品表里不出现某产品。
func assertLetterOmitsProduct(t *testing.T, letter *billingpdf.Letter, productName string) {
	t.Helper()
	for _, row := range letter.Products {
		if row.Name == productName {
			t.Fatalf("产品表不应包含 %q，实际 %+v", productName, letter.Products)
		}
	}
}

// documentSequence 取通知函编号最后一段流水号。
func documentSequence(t *testing.T, docNo string) int {
	t.Helper()
	index := strings.LastIndex(docNo, "-")
	if index < 0 || index == len(docNo)-1 {
		t.Fatalf("通知函编号格式不对: %q", docNo)
	}
	value, err := strconv.Atoi(docNo[index+1:])
	if err != nil {
		t.Fatalf("解析通知函编号 %q 失败: %v", docNo, err)
	}
	return value
}

func TestRenewalNoticeLetterUsesLatestOrder(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	documents := billing.NewDocumentService(env.svc, billing.NewStore(env.pool))
	channelName, salesName := env.seedChannelWithSales("续费通知函")
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }
	baseEndDate := dateOnly(time.Now().AddDate(0, 0, 365))
	baseEnd, _ := time.Parse("2006-01-02", baseEndDate)
	dateAfterBase := func(days int) string { return baseEnd.AddDate(0, 0, days).Format("2006-01-02") }
	today := dateOnly(time.Now())

	activate := func(t *testing.T, label string, codes []string, payment billing.ActivationPayment) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("续费通知函%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      codes,
			EndDate:           baseEndDate,
			AllowNoConsultant: true,
			Payment:           payment,
		}, env.adminID)
		if err != nil {
			t.Fatalf("开通 %v 失败: %v", codes, err)
		}
		return activated
	}
	paidActivation := func(t *testing.T, label string, codes []string, amount string) *billing.Institution {
		t.Helper()
		return activate(t, label, codes, billing.ActivationPayment{
			Mode: "paid", Amount: billing.Decimal(amount), Date: today, Method: "对公转账",
		})
	}
	renew := func(t *testing.T, institution *billing.Institution, endDate string, codes []string) *billing.Institution {
		t.Helper()
		renewed, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode:         "custom",
			EndDate:      endDate,
			ProductCodes: codes,
		}, env.adminID)
		if err != nil {
			t.Fatalf("续期 %v 失败: %v", codes, err)
		}
		return renewed
	}
	listDocuments := func(t *testing.T, tenantID int64) *billing.DocumentListResult {
		t.Helper()
		list, err := documents.List(ctx, tenantID, env.adminID)
		if err != nil {
			t.Fatalf("列出通知函失败: %v", err)
		}
		return list
	}
	latestPreview := func(t *testing.T, tenantID int64) (*billingpdf.Letter, billing.DocumentItem) {
		t.Helper()
		list := listDocuments(t, tenantID)
		if len(list.Items) == 0 {
			t.Fatalf("机构 %d 没有任何通知函", tenantID)
		}
		item := list.Items[0]
		preview, err := documents.Preview(ctx, item.ID, env.adminID)
		if err != nil {
			t.Fatalf("预览通知函 %s 失败: %v", item.DocNo, err)
		}
		return preview, item
	}
	chineseDate := func(value string) string {
		parsed, err := time.Parse("2006-01-02", value)
		if err != nil {
			t.Fatalf("解析日期 %q 失败: %v", value, err)
		}
		return fmt.Sprintf("%d 年 %d 月 %d 日", parsed.Year(), int(parsed.Month()), parsed.Day())
	}

	t.Run("续费只勾子集：只含勾选产品、金额=本单、期限=新到期日、自动新函编号递增", func(t *testing.T) {
		institution := paidActivation(t, "子集", []string{"yingke", "tingxie"}, "22800")
		initial, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"})
		if err != nil {
			t.Fatalf("生成开通通知函失败: %v", err)
		}
		if initial.DocType != billing.DocTypeServiceConfirm {
			t.Fatalf("首次正式函类型不对: %+v", initial)
		}

		newEnd := dateAfterBase(365)
		renew(t, institution, newEnd, []string{"tingxie"})

		// 续费成功后自动出一份新函：数量 +1，编号递增。
		list := listDocuments(t, institution.ID)
		if list.Total != 2 || len(list.Items) != 2 {
			t.Fatalf("续费后应有 2 份通知函（开通 + 续费），实际 %+v", list)
		}
		if list.Items[0].ID <= initial.ID {
			t.Fatalf("最新一份应是续费自动生成的新函: initial=%+v list=%+v", initial, list.Items)
		}
		if list.Items[0].DocNo == initial.DocNo {
			t.Fatalf("续费自动生成的新函编号不应与开通函相同: %s", initial.DocNo)
		}
		if documentSequence(t, list.Items[0].DocNo) <= documentSequence(t, initial.DocNo) {
			t.Fatalf("续费函编号应递增：开通 %s → 续费 %s", initial.DocNo, list.Items[0].DocNo)
		}

		preview, latest := latestPreview(t, institution.ID)
		if latest.ID != list.Items[0].ID {
			t.Fatalf("最新通知函应为续费函: %+v", latest)
		}
		if preview.Title != "服务开通确认函" {
			t.Fatalf("续费通知函应为正式函，实际标题 %q", preview.Title)
		}
		assertLetterProduct(t, preview, "听写病历", "12,000 人次接诊")
		assertLetterOmitsProduct(t, preview, "赢客专家")
		assertLetterInfo(t, preview, "服务期限", chineseDate(newEnd))
		// 续费订单尚未收款：仍按现有规则显示「以双方合同约定为准」。
		assertLetterInfo(t, preview, "服务费用", "以双方合同约定为准")

		// 部分收款未收满：仍不写金额。
		if _, err := env.svc.ReceiveInstitutionPayment(ctx, institution.ID, billing.ReceivePaymentRequest{
			Amount: "1000", Date: today, Method: "对公转账", Memo: "部分回款",
		}, env.adminID); err != nil {
			t.Fatalf("部分收款失败: %v", err)
		}
		if _, err := documents.RegenerateForTenant(ctx, institution.ID, env.adminID); err != nil {
			t.Fatalf("重新生成通知函失败: %v", err)
		}
		partialPreview, _ := latestPreview(t, institution.ID)
		assertLetterInfo(t, partialPreview, "服务费用", "以双方合同约定为准")

		// 收满本单（仅续费单 16,800，不含历史开通单 22,800）：金额只写本单。
		if _, err := env.svc.ReceiveInstitutionPayment(ctx, institution.ID, billing.ReceivePaymentRequest{
			Amount: "15800", Date: today, Method: "对公转账", Memo: "续费尾款",
		}, env.adminID); err != nil {
			t.Fatalf("续费尾款收款失败: %v", err)
		}
		if _, err := documents.RegenerateForTenant(ctx, institution.ID, env.adminID); err != nil {
			t.Fatalf("重新生成通知函失败: %v", err)
		}
		paidPreview, _ := latestPreview(t, institution.ID)
		assertLetterInfo(t, paidPreview, "服务费用", "¥ 16,800（已收讫）")
		assertLetterProduct(t, paidPreview, "听写病历", "12,000 人次接诊")
		assertLetterOmitsProduct(t, paidPreview, "赢客专家")
	})

	t.Run("续费加新产品（effective_from 未来）：本期函不写该产品", func(t *testing.T) {
		institution := paidActivation(t, "加新产品", []string{"tingxie"}, "16800")
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); err != nil {
			t.Fatalf("生成开通通知函失败: %v", err)
		}
		renew(t, institution, dateAfterBase(180), []string{"tingxie", "yingke"})

		yingke := readOfficialRow(t, env, institution.ID, "yingke")
		if yingke.EffectiveFrom == "" || yingke.EffectiveFrom <= today {
			t.Fatalf("新勾选赢客应 effective_from 在未来（下期生效），实际 %q（今天 %s）", yingke.EffectiveFrom, today)
		}

		preview, _ := latestPreview(t, institution.ID)
		// 结论：未来才生效的新产品本期没有可用额度，不进这份通知函；续费成功当期仍只反映已生效产品。
		assertLetterProduct(t, preview, "听写病历", "")
		assertLetterOmitsProduct(t, preview, "赢客专家")
	})

	t.Run("续费全换（已过期，新勾选立即生效）：只反映新勾选", func(t *testing.T) {
		institution := paidActivation(t, "全换", []string{"yingke", "tingxie"}, "22800")
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); err != nil {
			t.Fatalf("生成开通通知函失败: %v", err)
		}
		// 让当前服务期过期：续费起点回到今天，新勾选产品 effective_from=今天，本期即生效。
		if _, err := env.pool.Exec(ctx, `
UPDATE subscription_periods
SET started_on = CURRENT_DATE - 2, expired_on = CURRENT_DATE - 1
WHERE tenant_id = $1 AND status = 'active'`, institution.ID); err != nil {
			t.Fatalf("把当前服务期置为已过期失败: %v", err)
		}
		renew(t, institution, dateAfterBase(365), []string{"hegui"})

		hegui := readOfficialRow(t, env, institution.ID, "hegui")
		if hegui.EffectiveFrom == "" || hegui.EffectiveFrom > today {
			t.Fatalf("过期续费时新勾选合规应今天生效，实际 %q（今天 %s）", hegui.EffectiveFrom, today)
		}

		preview, _ := latestPreview(t, institution.ID)
		assertLetterProduct(t, preview, "合规卫士", "6,000 人次合规检查")
		assertLetterOmitsProduct(t, preview, "赢客专家")
		assertLetterOmitsProduct(t, preview, "听写病历")
	})

	t.Run("首次正式开通：仍按开通单出函（不回归）", func(t *testing.T) {
		institution := paidActivation(t, "首次开通", []string{"tingxie"}, "16800")
		document, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"})
		if err != nil {
			t.Fatalf("生成开通通知函失败: %v", err)
		}
		if !strings.HasPrefix(document.DocNo, fmt.Sprintf("LC-SV-%d-", time.Now().Year())) {
			t.Fatalf("正式函编号前缀不对: %s", document.DocNo)
		}
		preview, _ := latestPreview(t, institution.ID)
		assertLetterProduct(t, preview, "听写病历", "6,000 人次接诊")
		assertLetterInfo(t, preview, "服务费用", "¥ 16,800（已收讫）")
		assertLetterInfo(t, preview, "服务期限", chineseDate(baseEndDate))
	})

	t.Run("找不到正式订单：退回机构全量口径", func(t *testing.T) {
		institution := activate(t, "无正式单", []string{"tingxie"}, billing.ActivationPayment{Mode: "unpaid"})
		// 加一个开通单之外的产品，并把这批订单都改成 gift（模拟没有正式订单的存量机构）。
		if _, err := env.svc.AddProduct(ctx, institution.ID, billing.AddProductRequest{Code: "suifang"}, env.adminID); err != nil {
			t.Fatalf("加产品失败: %v", err)
		}
		if _, err := env.pool.Exec(ctx, `
UPDATE billing_orders SET order_type = 'gift' WHERE tenant_id = $1`, institution.ID); err != nil {
			t.Fatalf("把订单改成 gift 失败: %v", err)
		}
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); err != nil {
			t.Fatalf("无正式订单时生成通知函失败: %v", err)
		}
		preview, _ := latestPreview(t, institution.ID)
		// 退回旧的全量口径：机构当前全部产品都展示，金额退回机构累计应收（这里为空 → 合同约定）。
		assertLetterProduct(t, preview, "听写病历", "")
		assertLetterProduct(t, preview, "随访顾问", "")
		assertLetterInfo(t, preview, "服务费用", "以双方合同约定为准")
	})
}
