package billing_test

// 通知函「最近正式订单」范围与无产品业务的集成测试（真实 PostgreSQL）。
//
// 创始人确认：
//   · 只有开通/续费单（single + 开通/试用转正式/续期至…）能作为通知函的最近正式订单；
//     加产品、加量、硬件、套餐、试用、存量迁移、赠量都不算；
//   · 正式函按订单产品出函时，若订单产品为空、或这些产品本期都没有可展示额度
//     （全为未来生效/已清零），不生成函并返回 ErrLetterNoProducts；
//   · 续费自动出函遇到上述情况只跳过并记日志，续费仍然成功。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run 'TestLatestFormalOrderScope|TestFormalLetterNoProducts' -count=1 -v

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

func TestLatestFormalOrderScope(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	store := billing.NewStore(env.pool)
	channelName, salesName := env.seedChannelWithSales("通知函订单范围")
	today := time.Now().Format("2006-01-02")
	baseEndDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")

	activate := func(t *testing.T, label string, codes []string) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("通知函订单范围-%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      codes,
			EndDate:           baseEndDate,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("开通失败: %v", err)
		}
		return activated
	}

	t.Run("加产品/加量/硬件/套餐订单都不会盖过开通单", func(t *testing.T) {
		institution := activate(t, "非正式订单", []string{"tingxie"})
		activation, err := store.GetLatestFormalOrder(ctx, institution.ID)
		if err != nil {
			t.Fatalf("读取最近正式订单失败: %v", err)
		}
		if activation.OrderType != billing.OrderTypeSingle || activation.Reason != "开通" {
			t.Fatalf("应选中开通单，实际 type=%s reason=%q", activation.OrderType, activation.Reason)
		}

		// 加产品走 single 订单但 reason 是「加产品：…」，不能被当成开通/续费。
		if _, err := env.svc.AddProduct(ctx, institution.ID, billing.AddProductRequest{Code: "suifang"}, env.adminID); err != nil {
			t.Fatalf("加产品失败: %v", err)
		}
		assertLatestOrderID := func(t *testing.T, label string, want int64) {
			t.Helper()
			got, err := store.GetLatestFormalOrder(ctx, institution.ID)
			if err != nil {
				t.Fatalf("%s 后读取最近正式订单失败: %v", label, err)
			}
			if got.ID != want {
				t.Fatalf("%s 不应成为最近正式订单，实际选中 id=%d type=%s reason=%q",
					label, got.ID, got.OrderType, got.Reason)
			}
		}
		assertLatestOrderID(t, "加产品单", activation.ID)

		// 直接写订单：加量（increment）、硬件（hardware）、套餐（bundle）。硬件/套餐故意用
		// 「开通」原因，验证类型这一层也会把它们排除。
		for index, order := range []struct {
			orderType string
			reason    string
		}{
			{orderType: billing.OrderTypeIncrement, reason: "加量：听写病历 人次接诊 × 2 包"},
			{orderType: billing.OrderTypeHardware, reason: "开通"},
			{orderType: billing.OrderTypeBundle, reason: "开通"},
		} {
			if _, err := store.InsertOrder(ctx, billing.CreateOrderInput{
				OrderNo:          fmt.Sprintf("TEST-%s-%d", env.suffix, index),
				TenantID:         institution.ID,
				OrderType:        order.orderType,
				Reason:           order.reason,
				Source:           billing.OrderSourceDirect,
				PriceListVersion: "test",
			}); err != nil {
				t.Fatalf("写入 %s 订单失败: %v", order.orderType, err)
			}
			assertLatestOrderID(t, order.orderType+" 订单", activation.ID)
		}
	})

	t.Run("开通/续期/试用转正式会被选中", func(t *testing.T) {
		institution := activate(t, "入选订单", []string{"tingxie"})
		activation, err := store.GetLatestFormalOrder(ctx, institution.ID)
		if err != nil {
			t.Fatalf("读取开通单失败: %v", err)
		}
		if activation.Reason != "开通" {
			t.Fatalf("开通单原因不对: %q", activation.Reason)
		}

		newEnd := time.Now().AddDate(0, 0, 365).AddDate(0, 0, 365).Format("2006-01-02")
		if _, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode: "custom", EndDate: newEnd, ProductCodes: []string{"tingxie"},
		}, env.adminID); err != nil {
			t.Fatalf("续期失败: %v", err)
		}
		renewal, err := store.GetLatestFormalOrder(ctx, institution.ID)
		if err != nil {
			t.Fatalf("读取续期单失败: %v", err)
		}
		if renewal.OrderType != billing.OrderTypeSingle || !strings.HasPrefix(renewal.Reason, "续期至 ") {
			t.Fatalf("应选中续期单，实际 type=%s reason=%q", renewal.OrderType, renewal.Reason)
		}

		// 试用转正式：先开试用，再转正式。
		trialInstitution := env.createInstitution(
			fmt.Sprintf("通知函订单范围-试用转正式-%s", env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		if _, err := env.svc.ActivateTrial(ctx, trialInstitution.ID, billing.TrialActivationRequest{
			ProductCodes: []string{"tingxie"}, Days: 14,
		}, env.adminID); err != nil {
			t.Fatalf("试用开通失败: %v", err)
		}
		if _, err := env.svc.ActivateFormal(ctx, trialInstitution.ID, billing.FormalActivationRequest{
			ProductCodes:      []string{"tingxie"},
			EndDate:           baseEndDate,
			FromTrial:         true,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid", Date: today},
		}, env.adminID); err != nil {
			t.Fatalf("试用转正式失败: %v", err)
		}
		converted, err := store.GetLatestFormalOrder(ctx, trialInstitution.ID)
		if err != nil {
			t.Fatalf("读取转正式单失败: %v", err)
		}
		if converted.OrderType != billing.OrderTypeSingle || converted.Reason != "试用转正式" {
			t.Fatalf("应选中试用转正式单，实际 type=%s reason=%q", converted.OrderType, converted.Reason)
		}
	})

	t.Run("只有试用订单时没有正式订单", func(t *testing.T) {
		institution := env.createInstitution(
			fmt.Sprintf("通知函订单范围-仅试用-%s", env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		if _, err := env.svc.ActivateTrial(ctx, institution.ID, billing.TrialActivationRequest{
			ProductCodes: []string{"tingxie"}, Days: 14,
		}, env.adminID); err != nil {
			t.Fatalf("试用开通失败: %v", err)
		}
		if _, err := store.GetLatestFormalOrder(ctx, institution.ID); !errors.Is(err, billing.ErrOrderNotFound) {
			t.Fatalf("试用订单不应成为正式订单，err=%v", err)
		}
	})
}

func TestFormalLetterNoProducts(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	store := billing.NewStore(env.pool)
	documents := billing.NewDocumentService(env.svc, store)
	channelName, salesName := env.seedChannelWithSales("通知函空产品")
	baseEndDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")

	activate := func(t *testing.T, label string, codes []string) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("通知函空产品-%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
		activated, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
			ProductCodes:      codes,
			EndDate:           baseEndDate,
			AllowNoConsultant: true,
			Payment:           billing.ActivationPayment{Mode: "unpaid"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("开通失败: %v", err)
		}
		return activated
	}
	documentCount := func(t *testing.T, tenantID int64) int64 {
		t.Helper()
		list, err := documents.List(ctx, tenantID, env.adminID)
		if err != nil {
			t.Fatalf("列出通知函失败: %v", err)
		}
		return list.Total
	}

	t.Run("续费全换成下期生效的新产品：自动出函跳过，续费仍成功", func(t *testing.T) {
		institution := activate(t, "续费换全新", []string{"tingxie"})
		newEnd := time.Now().AddDate(0, 0, 365).AddDate(0, 0, 365).Format("2006-01-02")
		renewed, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode: "custom", EndDate: newEnd, ProductCodes: []string{"yingke"},
		}, env.adminID)
		if err != nil {
			t.Fatalf("续期不应因通知函无产品而失败: %v", err)
		}
		if renewed == nil {
			t.Fatalf("续期成功但返回了空机构")
		}

		// 确认续期订单是续期单（新勾选的赢客 effective_from 在下期，今天没有可展示额度）。
		latest, err := store.GetLatestFormalOrder(ctx, institution.ID)
		if err != nil {
			t.Fatalf("读取续期订单失败: %v", err)
		}
		if !strings.HasPrefix(latest.Reason, "续期至 ") {
			t.Fatalf("最近正式订单应为续期单，实际 %q", latest.Reason)
		}
		if got := documentCount(t, institution.ID); got != 0 {
			t.Fatalf("续费自动出函应跳过，实际落了 %d 份通知函", got)
		}

		// 手动生成同样返回可识别业务错误，且不落库空产品行的函。
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); !errors.Is(err, billing.ErrLetterNoProducts) {
			t.Fatalf("订单产品本期均无额度时应返回 ErrLetterNoProducts，实际 %v", err)
		}
		if got := documentCount(t, institution.ID); got != 0 {
			t.Fatalf("无产品时不应落库通知函，实际 %d 份", got)
		}
	})

	t.Run("已有旧函时生成仍返回 ErrLetterNoProducts，不新增记录", func(t *testing.T) {
		institution := activate(t, "已有旧函再换新", []string{"tingxie"})
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); err != nil {
			t.Fatalf("先生成开通通知函失败: %v", err)
		}
		newEnd := time.Now().AddDate(0, 0, 365).AddDate(0, 0, 365).Format("2006-01-02")
		if _, err := env.svc.RenewInstitution(ctx, institution.ID, billing.RenewRequest{
			Mode: "custom", EndDate: newEnd, ProductCodes: []string{"yingke"},
		}, env.adminID); err != nil {
			t.Fatalf("续期失败: %v", err)
		}
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); !errors.Is(err, billing.ErrLetterNoProducts) {
			t.Fatalf("已有旧函但本期无产品时 Generate 也应返回 ErrLetterNoProducts，实际 %v", err)
		}
		if got := documentCount(t, institution.ID); got != 1 {
			t.Fatalf("不应新增通知函，实际 %d 份（原 1 份）", got)
		}
	})

	t.Run("订单产品为空：生成返回 ErrLetterNoProducts 且不落库", func(t *testing.T) {
		institution := activate(t, "空产品订单", []string{"tingxie"})
		if _, err := store.InsertOrder(ctx, billing.CreateOrderInput{
			OrderNo:          fmt.Sprintf("EMPTY-%s", env.suffix),
			TenantID:         institution.ID,
			OrderType:        billing.OrderTypeSingle,
			Reason:           "开通",
			Source:           billing.OrderSourceDirect,
			PriceListVersion: "test",
		}); err != nil {
			t.Fatalf("写入空产品开通单失败: %v", err)
		}
		if _, err := documents.Generate(ctx, institution.ID, env.adminID, billing.GenerateDocumentRequest{Kind: "formal"}); !errors.Is(err, billing.ErrLetterNoProducts) {
			t.Fatalf("订单产品为空时应返回 ErrLetterNoProducts，实际 %v", err)
		}
		if got := documentCount(t, institution.ID); got != 0 {
			t.Fatalf("无产品时不应落库通知函，实际 %d 份", got)
		}
	})
}

func TestLetterNoProductsHTTP(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	store := billing.NewStore(env.pool)
	channelName, salesName := env.seedChannelWithSales("通知函空产品HTTP")
	institution := env.createInstitution(
		fmt.Sprintf("通知函空产品HTTP-%s", env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
	if _, err := env.svc.ActivateFormal(ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes:      []string{"tingxie"},
		EndDate:           time.Now().AddDate(0, 0, 365).Format("2006-01-02"),
		AllowNoConsultant: true,
		Payment:           billing.ActivationPayment{Mode: "unpaid"},
	}, env.adminID); err != nil {
		t.Fatalf("开通失败: %v", err)
	}
	// 新写一张产品为空的「开通」单，让它成为最近正式订单。
	if _, err := store.InsertOrder(ctx, billing.CreateOrderInput{
		OrderNo:          fmt.Sprintf("EMPTY-HTTP-%s", env.suffix),
		TenantID:         institution.ID,
		OrderType:        billing.OrderTypeSingle,
		Reason:           "开通",
		Source:           billing.OrderSourceDirect,
		PriceListVersion: "test",
	}); err != nil {
		t.Fatalf("写入空产品开通单失败: %v", err)
	}

	module := billing.NewModule(env.pool)
	mux := http.NewServeMux()
	module.RegisterRoutes(mux, batch3JWTSecret, "")
	token := batch3Token(t, env.adminID)
	response := batch3Request(t, mux, http.MethodPost,
		fmt.Sprintf("/api/v1/ops/billing/institutions/%d/documents", institution.ID), token, `{"kind":"formal"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("无产品生成应返回 400，实际 %d body=%s", response.Code, response.Body.String())
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	batch3Decode(t, response, &body)
	if body.Code != "LETTER_NO_PRODUCTS" {
		t.Fatalf("业务错误码应为 LETTER_NO_PRODUCTS，实际 %q", body.Code)
	}
	if body.Message != "本次开通未包含本期生效的产品，暂不生成通知函" {
		t.Fatalf("提示文案不对: %q", body.Message)
	}
}
