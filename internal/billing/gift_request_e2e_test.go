package billing_test

// 赠量审批流的集成测试（真实 PostgreSQL + 真实路由）：
//   · 提交 → 审批 → 发放的完整状态流转与订单/额度留痕；
//   · 申请人不能审批自己的单据；未审批不能发放；驳回后不能发放；
//   · 重复发放幂等（不会多发出额度）；
//   · 旧的「直接赠送」入口（录单 order_type=gift、/institutions/{id}/gifts）已删除。
//
// 与既有用例一致：未设置 BILLING_TEST_DATABASE_URL / TEST_DATABASE_URL 时 Skip。

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// seedSecondAdmin 建第二个运营账号（审批人必须与申请人不同）。
func (e *billingTestEnv) seedSecondAdmin(name string) int64 {
	e.t.Helper()
	var adminID int64
	if err := e.pool.QueryRow(e.ctx, `
INSERT INTO operations_admins (name, phone, username, password_hash, org_id, is_active, session_version, created_at, updated_at)
VALUES ($1, $2::varchar, $2::text, 'x', $3, 1, 1, NOW(), NOW())
RETURNING id`,
		name, e.nextPhone("15"), e.orgID).Scan(&adminID); err != nil {
		e.t.Fatalf("创建审批人账号失败: %v", err)
	}
	return adminID
}

// giftFlowInstitution 建一个开通赢客的机构（赠量对象）。
func giftFlowInstitution(t *testing.T, env *billingTestEnv, name string) *billing.Institution {
	t.Helper()
	channelName, salesName := env.seedChannelWithSales("赠量")
	institution := env.createInstitution(name, "口腔", []string{"口腔科"}, channelName, salesName)
	env.activateFormalUnpaid(institution.ID, "yingke")
	return institution
}

func TestGiftRequestFlow(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := giftFlowInstitution(t, env, "赠量流-门诊")
	approverID := env.seedSecondAdmin("审批人-张总")

	// 1. 提交：pending，数量按「包数 × 包规格」固化（赢客 1 包 = 1,000 人次）。
	request, err := env.svc.CreateGiftRequest(env.ctx, billing.GiftRequestCreate{
		TenantID: institution.ID, ProductCode: "yingke", Unit: "person", Packs: 1, Reason: "客户补偿",
	}, env.adminID)
	if err != nil {
		t.Fatalf("提交赠量单据失败: %v", err)
	}
	if request.Status != billing.GiftRequestPending || request.RequestNo == "" {
		t.Fatalf("新单据应为 pending 且有单号: %+v", request)
	}
	if string(request.Quantity) != "1000.00" || request.Packs != 1 || request.ApplicantID != env.adminID {
		t.Fatalf("单据数量/包数/申请人不对: %+v", request)
	}
	// D-7：单据金额 = Σ(包数 × 包价)，提交时固化（赢客 1 包 = 1,000 人次 = 3,200 元）。
	if money(string(request.Amount)) != "3200.00" {
		t.Fatalf("单据金额应为 1 包 × 3,200 = 3,200.00，实际 %s", request.Amount)
	}

	// 2. 申请人不能审批自己提交的单据。
	if _, err := env.svc.ApproveGiftRequest(env.ctx, request.ID, billing.GiftRequestDecision{}, env.adminID); err == nil ||
		!strings.Contains(err.Error(), "不能审批自己") {
		t.Fatalf("自审应被拒绝，实际 %v", err)
	}

	// 3. 未审批不能发放。
	if _, _, err := env.svc.GrantGiftRequest(env.ctx, request.ID, approverID); err == nil {
		t.Fatal("未审批的单据不应能发放")
	}

	// 4. 审批。
	approved, err := env.svc.ApproveGiftRequest(env.ctx, request.ID, billing.GiftRequestDecision{}, approverID)
	if err != nil {
		t.Fatalf("审批失败: %v", err)
	}
	if approved.Status != billing.GiftRequestApproved || approved.ApproverID != approverID || approved.ApprovedAt == "" {
		t.Fatalf("审批后单据状态不对: %+v", approved)
	}

	// 5. 发放：额度 +1,000（2,000 → 3,000），建赠送订单，金额 0、等价 3,200 记 gift_amount。
	receivablesBefore := countReceivables(t, env, institution.ID)
	before := giftQuotaSnapshot(t, env, institution.ID, "yingke", "person")
	afterInstitution, granted, err := env.svc.GrantGiftRequest(env.ctx, request.ID, approverID)
	if err != nil {
		t.Fatalf("发放失败: %v", err)
	}
	if granted.Status != billing.GiftRequestGranted || granted.GrantOrderID == nil || granted.GrantedAt == "" {
		t.Fatalf("发放后单据应 granted 且带订单号: %+v", granted)
	}
	if after := giftQuotaSnapshot(t, env, institution.ID, "yingke", "person"); after != "3000.00" {
		t.Fatalf("发放后额度应为 3,000（%s → %s）", before, after)
	}
	if got := countReceivables(t, env, institution.ID); got != receivablesBefore {
		t.Fatalf("赠量不应新增应收：发放前 %d 张，发放后 %d 张", receivablesBefore, got)
	}
	_ = afterInstitution
	var paid, payable, giftAmount, policy string
	if err := env.pool.QueryRow(env.ctx, `
SELECT paid_amount::text, payable_amount::text, gift_amount::text, policy_no
FROM billing_orders WHERE id = $1`, *granted.GrantOrderID).Scan(&paid, &payable, &giftAmount, &policy); err != nil {
		t.Fatalf("读取赠送订单失败: %v", err)
	}
	if money(payable) != "0.00" || money(paid) != "0.00" || money(giftAmount) != "3200.00" {
		t.Fatalf("赠送订单金额口径不对: payable=%s paid=%s gift=%s", payable, paid, giftAmount)
	}
	// D-7：发放订单的 gift_amount 与单据金额一致（同取提交时固化的包价金额）。
	if money(string(granted.Amount)) != "3200.00" {
		t.Fatalf("发放后单据金额应仍为 3,200.00，实际 %s", granted.Amount)
	}
	// 发放留痕：流水里能查到「单据号 + 申请人 + 审批人」。
	var reason string
	if err := env.pool.QueryRow(env.ctx, `
SELECT reason FROM entitlement_ledger
WHERE tenant_id = $1 AND linked_order_id = $2 ORDER BY id DESC LIMIT 1`,
		institution.ID, *granted.GrantOrderID).Scan(&reason); err != nil {
		t.Fatalf("读取发放流水失败: %v", err)
	}
	if !strings.Contains(reason, granted.RequestNo) || !strings.Contains(reason, "审批人") {
		t.Fatalf("发放流水应记录单据号与审批人，实际 %q", reason)
	}

	// 6. 幂等：再点一次发放不会重复加额度。
	if _, again, err := env.svc.GrantGiftRequest(env.ctx, request.ID, approverID); err != nil {
		t.Fatalf("重复发放应幂等返回，实际 %v", err)
	} else if again.GrantOrderID == nil || *again.GrantOrderID != *granted.GrantOrderID {
		t.Fatalf("重复发放不应新建订单: %+v", again)
	}
	if after := giftQuotaSnapshot(t, env, institution.ID, "yingke", "person"); after != "3000.00" {
		t.Fatalf("重复发放不应改额度，实际 %s", after)
	}
}

func TestGiftRequestRejectAndList(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := giftFlowInstitution(t, env, "赠量流-驳回")
	approverID := env.seedSecondAdmin("审批人-李总")

	pending, err := env.svc.CreateGiftRequest(env.ctx, billing.GiftRequestCreate{
		TenantID: institution.ID, ProductCode: "yingke", Unit: "person", Packs: 2, Reason: "活动赠送",
	}, env.adminID)
	if err != nil {
		t.Fatalf("提交赠量单据失败: %v", err)
	}
	if string(pending.Quantity) != "2000.00" {
		t.Fatalf("2 包应固化为 2,000 人次，实际 %s", pending.Quantity)
	}
	if money(string(pending.Amount)) != "6400.00" {
		t.Fatalf("2 包金额应为 2 × 3,200 = 6,400.00，实际 %s", pending.Amount)
	}
	// 驳回必须写理由。
	if _, err := env.svc.RejectGiftRequest(env.ctx, pending.ID, billing.GiftRequestDecision{}, approverID); err == nil {
		t.Fatal("驳回不写理由应被拒绝")
	}
	rejected, err := env.svc.RejectGiftRequest(env.ctx, pending.ID, billing.GiftRequestDecision{Reason: "额度已给过"}, approverID)
	if err != nil {
		t.Fatalf("驳回失败: %v", err)
	}
	if rejected.Status != billing.GiftRequestRejected || rejected.RejectReason != "额度已给过" {
		t.Fatalf("驳回后状态不对: %+v", rejected)
	}
	// 驳回后不能发放，也不能再审批。
	if _, _, err := env.svc.GrantGiftRequest(env.ctx, pending.ID, approverID); err == nil {
		t.Fatal("已驳回的单据不应能发放")
	}
	if _, err := env.svc.ApproveGiftRequest(env.ctx, pending.ID, billing.GiftRequestDecision{}, approverID); err == nil {
		t.Fatal("已驳回的单据不应能再审批")
	}

	// 列表：按状态过滤、按租户过滤。
	page, err := env.svc.ListGiftRequests(env.ctx, billing.GiftRequestQuery{
		TenantID: institution.ID, Status: billing.GiftRequestRejected,
	})
	if err != nil {
		t.Fatalf("查询单据失败: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].ID != pending.ID {
		t.Fatalf("按状态过滤结果不对: %+v", page)
	}
	if page.Items[0].TenantName == "" || page.Items[0].ProductName == "" || page.Items[0].UnitLabel == "" {
		t.Fatalf("列表应带机构名/产品名/单位文案: %+v", page.Items[0])
	}
}

// TestGiftRequestEntrypointsDeleted 校验旧的直接赠送入口已删除：
//   - 录单 order_type=gift 被拒绝并指向审批流；
//   - HTTP 路由 POST /institutions/{id}/gifts 不再存在。
func TestGiftRequestEntrypointsDeleted(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := giftFlowInstitution(t, env, "赠量流-旧入口")

	orderService := billing.NewService(billing.NewStore(env.pool))
	_, err := orderService.CreateOrder(env.ctx, billing.CreateOrderRequest{
		TenantID:  institution.ID,
		OrderType: "gift",
		Reason:    "直接赠送",
		Items: []billing.CreateOrderItem{{
			ProductCode: "yingke", Edition: "standard",
			Quotas: billing.QuantityInputs{"person": "1000"},
		}},
		ApprovedBy: &env.adminID,
	})
	if err == nil || !strings.Contains(err.Error(), "赠量审批流") {
		t.Fatalf("录单赠送入口应被删除并提示走审批流，实际 %v", err)
	}

	module := billing.NewModule(env.pool)
	mux := http.NewServeMux()
	module.RegisterRoutes(mux, batch3JWTSecret, "")
	response := batch3Request(t, mux, http.MethodPost,
		fmt.Sprintf("/api/v1/ops/billing/institutions/%d/gifts", institution.ID),
		batch3Token(t, env.adminID), `{"code":"yingke","packs":1,"reason":"旧入口"}`)
	if response.Code != http.StatusNotFound && response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("旧的直接赠送路由应已删除，实际 %d body=%s", response.Code, response.Body.String())
	}
}

// TestGiftRequestHTTPFlow 走真实路由跑一遍提交 → 审批 → 发放（前端实际调用的路径）。
func TestGiftRequestHTTPFlow(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := giftFlowInstitution(t, env, "赠量流-HTTP")
	approverID := env.seedSecondAdmin("审批人-王总")

	module := billing.NewModule(env.pool)
	mux := http.NewServeMux()
	module.RegisterRoutes(mux, batch3JWTSecret, "")
	applicantToken := batch3Token(t, env.adminID)
	approverToken := batch3Token(t, approverID)

	created := batch3Request(t, mux, http.MethodPost, "/api/v1/ops/billing/gift-requests", applicantToken,
		fmt.Sprintf(`{"tenantId":%d,"productCode":"yingke","unit":"person","packs":1,"reason":"HTTP 联调"}`, institution.ID))
	if created.Code != http.StatusCreated {
		t.Fatalf("提交单据 status = %d body=%s", created.Code, created.Body.String())
	}
	var request billing.GiftRequest
	batch3Decode(t, created, &request)
	if request.Status != billing.GiftRequestPending || request.ID <= 0 {
		t.Fatalf("响应单据不对: %+v", request)
	}
	if money(string(request.Amount)) != "3200.00" {
		t.Fatalf("HTTP 提交的单据金额应为 3,200.00，实际 %s", request.Amount)
	}

	approved := batch3Request(t, mux, http.MethodPost,
		fmt.Sprintf("/api/v1/ops/billing/gift-requests/%d/approve", request.ID), approverToken, `{}`)
	if approved.Code != http.StatusOK {
		t.Fatalf("审批 status = %d body=%s", approved.Code, approved.Body.String())
	}

	granted := batch3Request(t, mux, http.MethodPost,
		fmt.Sprintf("/api/v1/ops/billing/gift-requests/%d/grant", request.ID), approverToken, ``)
	if granted.Code != http.StatusOK {
		t.Fatalf("发放 status = %d body=%s", granted.Code, granted.Body.String())
	}
	var grantPayload struct {
		Request billing.GiftRequest `json:"request"`
	}
	batch3Decode(t, granted, &grantPayload)
	if grantPayload.Request.Status != billing.GiftRequestGranted ||
		grantPayload.Request.GrantOrderID == nil {
		t.Fatalf("发放响应应返回 granted 单据与订单号: %+v", grantPayload.Request)
	}

	listed := batch3Request(t, mux, http.MethodGet,
		fmt.Sprintf("/api/v1/ops/billing/gift-requests?tenant_id=%d", institution.ID), approverToken, "")
	if listed.Code != http.StatusOK {
		t.Fatalf("列表 status = %d body=%s", listed.Code, listed.Body.String())
	}
	var page billing.GiftRequestPage
	batch3Decode(t, listed, &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Status != billing.GiftRequestGranted {
		t.Fatalf("列表应能查到已发放单据: %+v", page)
	}
}

// countReceivables 统计机构的应收单数（不含赠送单：赠送单 payable=0 也不算应收）。
func countReceivables(t *testing.T, env *billingTestEnv, tenantID int64) int {
	t.Helper()
	var count int
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*) FROM billing_orders
WHERE tenant_id = $1 AND payable_amount > 0`, tenantID).Scan(&count); err != nil {
		t.Fatalf("读取应收单数失败: %v", err)
	}
	return count
}

// giftQuotaSnapshot 读某产品某单位的已发放额度。
func giftQuotaSnapshot(t *testing.T, env *billingTestEnv, tenantID int64, productCode, unit string) string {
	t.Helper()
	var granted string
	if err := env.pool.QueryRow(env.ctx, `
SELECT COALESCE(string_agg(granted::text, ','), '') FROM product_entitlements
WHERE tenant_id = $1 AND product_code = $2 AND unit = $3`, tenantID, productCode, unit).Scan(&granted); err != nil {
		t.Fatalf("读取额度失败: %v", err)
	}
	return granted
}
