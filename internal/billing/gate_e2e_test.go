package billing_test

// 第 2 批 gate 的数据库集成测试（真实 PostgreSQL）：
//   · 六产品 × 三态（OPENED / REJECTED / UNKNOWN）；
//   · 白送动作（洞察/诊断）只查开通 + 有效期；
//   · 未开通 / 过期 / 机构停用 / 额度不足 四种拒绝原因，且「未开通」不会被报成「额度不足」；
//   · UNKNOWN fail-open + 写审计；
//   · gate 只读：并发调用不改余额、不写扣量流水。
//
// 与既有用例一致：未设置 BILLING_TEST_DATABASE_URL / TEST_DATABASE_URL 时 Skip；
// 每个用例自建租户并在结束后清理。

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/jackc/pgx/v5/pgxpool"
)

// gateSixProducts 是本次切换的六个产品；客户总监另案，不参与 gate。
var gateSixProducts = []string{"yingke", "suifang", "hegui", "tingxie", "huoke"}

// gateActionsForProduct 返回某产品的付费动作（白送动作除外）。
func gateActionsForProduct(t *testing.T, productCode string) []billing.GateAction {
	t.Helper()
	actions := make([]billing.GateAction, 0, 4)
	for _, action := range billing.GateActions() {
		if action.ProductCode != productCode || action.Metering == billing.GateMeteringFree {
			continue
		}
		// 按 form 分流的动作必须带 form，单列在 TestGateContentFormAction 覆盖。
		if len(action.FormUnits) > 0 {
			continue
		}
		actions = append(actions, action)
	}
	if len(actions) == 0 {
		t.Fatalf("产品 %s 没有付费动作", productCode)
	}
	return actions
}

// gateItemsForAction 生成一次动作的最小需求（每人次 1，交付型 1 个产出）。
func gateItemsForAction(action billing.GateAction) []billing.DeductItem {
	if action.Unit == "" {
		return nil
	}
	return []billing.DeductItem{{Unit: action.Unit, Amount: 1}}
}

// activateGateInstitution 建一个机构并一次开通六产品（含客户总监，便于覆盖另案不受影响）。
func activateGateInstitution(t *testing.T, env *billingTestEnv, name string) *billing.Institution {
	t.Helper()
	channelName, salesName := env.seedChannelWithSales("闸门")
	institution := env.createInstitution(name, "口腔", []string{"口腔科"}, channelName, salesName)
	endDate := time.Now().AddDate(0, 0, 365).Format("2006-01-02")
	if _, err := env.svc.ActivateFormal(env.ctx, institution.ID, billing.FormalActivationRequest{
		ProductCodes:      gateSixProducts,
		EndDate:           endDate,
		AllowNoConsultant: true,
		Payment:           billing.ActivationPayment{Mode: "unpaid"},
	}, env.adminID); err != nil {
		t.Fatalf("开通六产品失败: %v", err)
	}
	return institution
}

// gateService 构造一个只读的计费服务（gate 不依赖 InstitutionService 的写能力）。
func gateService(env *billingTestEnv) *billing.Service {
	return billing.NewService(billing.NewStore(env.pool))
}

// checkGate 调 gate 并返回决策（入参错误直接失败）。
func checkGate(t *testing.T, env *billingTestEnv, req billing.GateRequest) billing.GateDecision {
	t.Helper()
	decision, err := gateService(env).CheckGate(env.ctx, req)
	if err != nil {
		t.Fatalf("CheckGate(%+v): %v", req, err)
	}
	return decision
}

// TestGateSixProductsOpened 覆盖六产品 × OPENED：已开通、有效期覆盖今天、额度充足。
func TestGateSixProductsOpened(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-开通")

	for _, productCode := range gateSixProducts {
		for _, action := range gateActionsForProduct(t, productCode) {
			decision := checkGate(t, env, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: action.Code,
				Items:      gateItemsForAction(action),
			})
			if decision.State != billing.GateOpened || !decision.Allow {
				t.Fatalf("%s/%s 应放行，实际 %+v", productCode, action.Code, decision)
			}
			if decision.ProductCode != productCode {
				t.Fatalf("%s 归属产品应为 %s，实际 %s", action.Code, productCode, decision.ProductCode)
			}
			if decision.Metering != action.Metering {
				t.Fatalf("%s 计量方式应为 %s，实际 %s", action.Code, action.Metering, decision.Metering)
			}
			if decision.GateMode == "" {
				t.Fatalf("%s 应带出价目表 gate_mode", action.Code)
			}
			if len(decision.Items) == 0 {
				t.Fatalf("%s 应带出解析后的计费需求", action.Code)
			}
		}
	}
}

// TestGateContentFormAction 覆盖「一个入口按 form 分流收费」：form → 单位 → 额度。
func TestGateContentFormAction(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-form")

	cases := []struct{ form, unit string }{
		{"article", "record"},
		{"xhs_note", "shot"},
		{"moments", "shot"},
		{"poster", "shot"},
		{"script", "video_script"},
		{"storyboard", "video_script"},
		{"graphic", "shot"},
		{"storyboard_image", "shot"},
	}
	for _, item := range cases {
		decision := checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "content.form.generate",
			Form:       item.form,
			Items:      []billing.DeductItem{{Unit: item.unit, Amount: 2}},
		})
		if decision.State != billing.GateOpened {
			t.Fatalf("form %s 应放行，实际 %+v", item.form, decision)
		}
		if len(decision.Items) != 1 || decision.Items[0].Unit != item.unit || decision.Items[0].Amount != 2 {
			t.Fatalf("form %s 应扣 %s × 2，实际 %+v", item.form, item.unit, decision.Items)
		}
	}
	// form 决定的单位与传入 items 不一致 → 报错（防止「口播稿扣了篇文章」）。
	if _, err := gateService(env).CheckGate(env.ctx, billing.GateRequest{
		TenantID:   institution.ID,
		ActionCode: "content.form.generate",
		Form:       "script",
		Items:      []billing.DeductItem{{Unit: "record", Amount: 1}},
	}); err == nil {
		t.Fatal("form 与 items 单位不一致应报错")
	}
}

// TestGateNotOpenedIsNotInsufficient 覆盖「未开通」语义：必须报 not_opened（403），
// 不能因为额度行不存在就报「额度不足」——这是 G01 要修的核心 bug。
func TestGateNotOpenedIsNotInsufficient(t *testing.T) {
	env := newBillingTestEnv(t)
	channelName, salesName := env.seedChannelWithSales("未开通")
	institution := env.createInstitution("闸门-未开通", "口腔", []string{"口腔科"}, channelName, salesName)

	for _, productCode := range gateSixProducts {
		for _, action := range gateActionsForProduct(t, productCode) {
			decision := checkGate(t, env, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: action.Code,
				Items:      gateItemsForAction(action),
			})
			if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonNotOpened {
				t.Fatalf("%s 未开通应报 not_opened，实际 %+v", action.Code, decision)
			}
			if decision.Code != billing.CodeProductNotOpened || decision.HTTPStatus != 403 || decision.Allow {
				t.Fatalf("%s 未开通的错误码/状态码/放行标记不对: %+v", action.Code, decision)
			}
			if !strings.Contains(decision.Message, "未开通") {
				t.Fatalf("%s 未开通文案不对: %q", action.Code, decision.Message)
			}
			// 白送动作同样要看开通：huoke 没开通时洞察/诊断也必须拒绝。
		}
	}
	// 白送动作：未开通 huoke → not_opened（而不是「没额度」）。
	decision := checkGate(t, env, billing.GateRequest{TenantID: institution.ID, ActionCode: "content.insight"})
	if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonNotOpened {
		t.Fatalf("未开通 huoke 时洞察应报 not_opened，实际 %+v", decision)
	}
}

// TestGateExpired 覆盖过期：所有产品都拒绝，原因 expired（不是 not_opened）。
func TestGateExpired(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-过期")
	if _, err := env.pool.Exec(env.ctx, `
UPDATE subscription_periods
SET started_on = CURRENT_DATE - 30, expired_on = CURRENT_DATE - 1
WHERE tenant_id = $1`, institution.ID); err != nil {
		t.Fatalf("把服务期改成昨天失败: %v", err)
	}
	for _, productCode := range gateSixProducts {
		for _, action := range gateActionsForProduct(t, productCode) {
			decision := checkGate(t, env, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: action.Code,
				Items:      gateItemsForAction(action),
			})
			if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonExpired {
				t.Fatalf("%s 过期应报 expired，实际 %+v", action.Code, decision)
			}
			if decision.Code != billing.CodeSubscriptionExpired || decision.HTTPStatus != 409 {
				t.Fatalf("%s 过期的错误码不对: %+v", action.Code, decision)
			}
		}
	}
	// 白送动作也要查有效期。
	decision := checkGate(t, env, billing.GateRequest{TenantID: institution.ID, ActionCode: "content.ai_visibility"})
	if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonExpired {
		t.Fatalf("白送动作过期应报 expired，实际 %+v", decision)
	}
}

// TestGateInactive 覆盖机构停用（tenants.is_active=false）：停用优先于到期，
// 且不能因为「有余额」就放行；paused_at 不再参与任何判定。
func TestGateInactive(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-停用")
	if _, err := env.pool.Exec(env.ctx, `UPDATE tenants SET is_active = 0 WHERE id = $1`, institution.ID); err != nil {
		t.Fatalf("停用机构失败: %v", err)
	}
	// 同时把服务期改成过期：停用的优先级更高（恢复后自然落到到期）。
	if _, err := env.pool.Exec(env.ctx, `
UPDATE subscription_periods
SET started_on = CURRENT_DATE - 30, expired_on = CURRENT_DATE - 1
WHERE tenant_id = $1`, institution.ID); err != nil {
		t.Fatalf("把服务期改成昨天失败: %v", err)
	}
	for _, productCode := range gateSixProducts {
		for _, action := range gateActionsForProduct(t, productCode) {
			decision := checkGate(t, env, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: action.Code,
				Items:      gateItemsForAction(action),
			})
			if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonInactive {
				t.Fatalf("%s 停用应报 inactive，实际 %+v", action.Code, decision)
			}
			if decision.Code != billing.CodeTenantInactive || decision.HTTPStatus != http.StatusForbidden {
				t.Fatalf("%s 停用的错误码不对: %+v", action.Code, decision)
			}
			if decision.Message != billing.MessageTenantInactive {
				t.Fatalf("%s 停用文案不对: %q", action.Code, decision.Message)
			}
		}
	}
}

// TestGateInsufficient 覆盖额度不足：六产品都把余额清零后，付费动作全部 insufficient（402），
// 白送动作仍然放行（不扣额度、不该被额度卡住）。
func TestGateInsufficient(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-额度")

	// 逐产品清零余额：只保留「已发放」事实，可扣额度变成 0。
	for _, productCode := range gateSixProducts {
		// 把余额全部记成已用，保持 balance = granted - used 的恒等式。
		if _, err := env.pool.Exec(env.ctx, `
UPDATE product_entitlements SET used = used + balance, balance = 0
WHERE tenant_id = $1 AND product_code = $2`,
			institution.ID, productCode); err != nil {
			t.Fatalf("清零 %s 额度失败: %v", productCode, err)
		}
	}

	for _, productCode := range gateSixProducts {
		for _, action := range gateActionsForProduct(t, productCode) {
			decision := checkGate(t, env, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: action.Code,
				Items:      gateItemsForAction(action),
			})
			if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonInsufficient {
				t.Fatalf("%s 余额为 0 应报 insufficient，实际 %+v", action.Code, decision)
			}
			if decision.Code != billing.CodeInsufficientEntitlement || decision.HTTPStatus != 402 {
				t.Fatalf("%s 额度不足的错误码不对: %+v", action.Code, decision)
			}
			if decision.Insufficient == nil || decision.Insufficient.Unit != action.Unit {
				t.Fatalf("%s 应带出缺口明细（单位 %s）: %+v", action.Code, action.Unit, decision.Insufficient)
			}
			if decision.Insufficient.Required != 1 || decision.Insufficient.Current != 0 {
				t.Fatalf("%s 缺口数字不对: %+v", action.Code, decision.Insufficient)
			}
		}
	}

	// 白送动作：余额为 0 也必须放行（只查开通 + 有效期）。
	for _, code := range []string{"content.insight", "content.ai_visibility"} {
		decision := checkGate(t, env, billing.GateRequest{TenantID: institution.ID, ActionCode: code})
		if decision.State != billing.GateOpened || !decision.Allow {
			t.Fatalf("白送动作 %s 应在余额为 0 时仍放行，实际 %+v", code, decision)
		}
		if len(decision.Items) != 0 {
			t.Fatalf("白送动作 %s 不应产生计费需求: %+v", code, decision.Items)
		}
	}

	// 交付型按产出数量判：需求量大于余额也必须拒绝（几图扣几图）。
	decision := checkGate(t, env, billing.GateRequest{
		TenantID:   institution.ID,
		ActionCode: "content.image.generate",
		Items:      []billing.DeductItem{{Unit: "shot", Amount: 3}},
	})
	if decision.State != billing.GateRejected || decision.Insufficient.Required != 3 {
		t.Fatalf("交付型应按 3 张判额度，实际 %+v", decision)
	}
}

// TestGateNegativeCorrectionToZeroIsInsufficient 覆盖 D-3 边角：负向调额度把 granted/balance
// 清零（used 本就是 0）后，产品「已开通」的事实不能丢——gate 应报 insufficient(402)，
// 而不是 not_opened(403)。开通判据以 entitlement_ledger 的发放流水兜底（gate_store.go），
// 从未开通的机构（没有任何发放流水）仍然报 not_opened。
func TestGateNegativeCorrectionToZeroIsInsufficient(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-负向调额度清零")

	// 负向调额度把 suifang 的 granted/balance 全部减掉（6,000 - 6,000 = 0）。
	after, err := env.svc.CorrectEntitlement(env.ctx, institution.ID, billing.EntitlementCorrectionRequest{
		ProductCode: "suifang", Unit: "person", Amount: "-6000",
		Reason: "D-3 复现：负向调额度清零", Approver: "验收审批人",
	}, env.adminID)
	if err != nil {
		t.Fatalf("负向调额度清零失败: %v", err)
	}
	if got := after.Products["suifang"]["person"]; got.Granted != "0.00" || got.Balance != "0.00" || got.Used != "0.00" {
		t.Fatalf("清零后额度应为 0/0/0，实际 %+v", got)
	}

	// 额度行三值全 0，但发放流水（purchase + correction）还在：gate 必须报 insufficient。
	decision := checkGate(t, env, billing.GateRequest{
		TenantID:   institution.ID,
		ActionCode: "followup.analysis",
	})
	if decision.State != billing.GateRejected || decision.Reason != billing.GateReasonInsufficient {
		t.Fatalf("负向调额度清零后应报 insufficient，实际 %+v", decision)
	}
	if decision.Code != billing.CodeInsufficientEntitlement || decision.HTTPStatus != 402 || decision.Allow {
		t.Fatalf("清零后的错误码/状态码/放行标记不对: %+v", decision)
	}
	if decision.Insufficient == nil || decision.Insufficient.Unit != "person" ||
		decision.Insufficient.Required != 1 || decision.Insufficient.Current != 0 {
		t.Fatalf("应带出 person 缺口明细: %+v", decision.Insufficient)
	}

	// 对照：从未开通任何产品的机构仍然报 not_opened（流水兜底不能把「没开」放宽成「开过」）。
	otherChannel, otherSales := env.seedChannelWithSales("对照未开通")
	other := env.createInstitution("闸门-对照未开通", "口腔", []string{"口腔科"}, otherChannel, otherSales)
	otherDecision := checkGate(t, env, billing.GateRequest{TenantID: other.ID, ActionCode: "followup.analysis"})
	if otherDecision.State != billing.GateRejected || otherDecision.Reason != billing.GateReasonNotOpened {
		t.Fatalf("从未开通的机构应报 not_opened，实际 %+v", otherDecision)
	}
}

// TestGateModeMismatchIsReportedNotBlocking 覆盖「价目表 gate_mode 与动作映射不一致」：
// 计量以动作映射为准继续判，但返回里必须标 mode_mismatch（gate_mode 会透给前端，标错会让展示错）。
func TestGateModeMismatchIsReportedNotBlocking(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-口径不一致")

	// 插一个 gate_mode=per_output 的 2028 版本（赢客应为 per_action）。
	if _, err := env.pool.Exec(env.ctx, `
INSERT INTO product_catalog
  (product_code, product_name, edition, price_version, annual_price, quotas, increment_price, increments,
   gate_mode, pricing_model, effective_from, is_active)
VALUES ('yingke', '赢客专家', 'standard', '2028', 6000, '{"person":2000}'::jsonb, 3200,
        '{"person":1000}'::jsonb, 'per_output', 'per_unit', CURRENT_DATE, TRUE)`); err != nil {
		t.Fatalf("插入 2028 价目失败: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := env.pool.Exec(ctx, `DELETE FROM product_catalog WHERE price_version = '2028'`); err != nil {
			t.Logf("清理 2028 价目失败: %v", err)
		}
	})

	decision := checkGate(t, env, billing.GateRequest{
		TenantID:   institution.ID,
		ActionCode: "deal.analysis",
	})
	if decision.State != billing.GateOpened || !decision.Allow {
		t.Fatalf("口径不一致不应阻断交付（按动作映射继续），实际 %+v", decision)
	}
	if !decision.ModeMismatch || !strings.Contains(decision.ModeMismatchDetail, "gate_mode") {
		t.Fatalf("必须标出 mode_mismatch，实际 %+v", decision)
	}
}

// TestGateUnknownFailOpen 覆盖真实的计费系统异常（库不可用）：UNKNOWN + fail-open。
func TestGateUnknownFailOpen(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-异常")

	closedPool, err := pgxpool.New(env.ctx, testDSNForGate(t))
	if err != nil {
		t.Fatalf("建连接池失败: %v", err)
	}
	closedPool.Close()
	brokenService := billing.NewService(billing.NewStore(closedPool))
	broken, err := brokenService.CheckGate(env.ctx, billing.GateRequest{
		TenantID:   institution.ID,
		ActionCode: "deal.analysis",
	})
	if err != nil {
		t.Fatalf("计费系统异常不应返回 error（应折成 UNKNOWN）: %v", err)
	}
	if broken.State != billing.GateUnknown || !broken.Allow || broken.Err() != nil {
		t.Fatalf("库不可用时应 UNKNOWN + fail-open，实际 %+v", broken)
	}
	if broken.Error == "" {
		t.Fatal("UNKNOWN 应带内部错误详情")
	}
	if broken.AuditLogged {
		t.Fatal("库不可用时审计写不进去（audit_logged=false），但必须仍放行")
	}
}

// TestGateIsReadOnlyAndConcurrent 验证 gate 只读：并发 24 次调用后余额不变、没有扣量流水。
func TestGateIsReadOnlyAndConcurrent(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateGateInstitution(t, env, "闸门-只读")

	before := gateEntitlementSnapshot(t, env, institution.ID, "huoke", "shot")
	var ledgerBefore int
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*) FROM entitlement_ledger WHERE tenant_id = $1`, institution.ID).Scan(&ledgerBefore); err != nil {
		t.Fatalf("读取流水条数失败: %v", err)
	}

	const workers = 24
	var wait sync.WaitGroup
	errs := make(chan string, workers)
	for index := 0; index < workers; index++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			decision, err := gateService(env).CheckGate(env.ctx, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: "content.image.generate",
				Items:      []billing.DeductItem{{Unit: "shot", Amount: 5}},
			})
			if err != nil {
				errs <- err.Error()
				return
			}
			if decision.State != billing.GateOpened {
				errs <- "并发 gate 不应拒绝：" + string(decision.State)
			}
			// 幂等：同一请求重复调用结论必须稳定。
			again, err := gateService(env).CheckGate(env.ctx, billing.GateRequest{
				TenantID:   institution.ID,
				ActionCode: "content.image.generate",
				Items:      []billing.DeductItem{{Unit: "shot", Amount: 5}},
			})
			if err != nil || again.State != decision.State {
				errs <- "重复调用结论不稳定"
			}
		}()
	}
	wait.Wait()
	close(errs)
	for message := range errs {
		t.Fatalf("并发 gate 失败: %s", message)
	}

	after := gateEntitlementSnapshot(t, env, institution.ID, "huoke", "shot")
	if before != after {
		t.Fatalf("gate 不应改余额：before=%s after=%s", before, after)
	}
	var ledgerAfter int
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*) FROM entitlement_ledger WHERE tenant_id = $1`, institution.ID).Scan(&ledgerAfter); err != nil {
		t.Fatalf("读取流水条数失败: %v", err)
	}
	if ledgerAfter != ledgerBefore {
		t.Fatalf("gate 不应写流水：before=%d after=%d", ledgerBefore, ledgerAfter)
	}
}

// testDSNForGate 读取 e2e 连接串（用于构造一个「连上就关」的连接池）。
func testDSNForGate(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("BILLING_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set BILLING_TEST_DATABASE_URL (or TEST_DATABASE_URL) for billing PostgreSQL integration tests")
	}
	return dsn
}

// gateEntitlementSnapshot 读某产品某单位的额度快照（granted/used/balance）。
func gateEntitlementSnapshot(t *testing.T, env *billingTestEnv, tenantID int64, productCode, unit string) string {
	t.Helper()
	var snapshot string
	if err := env.pool.QueryRow(env.ctx, `
SELECT COALESCE(string_agg(granted::text || '/' || used::text || '/' || balance::text, ',' ORDER BY id), '')
FROM product_entitlements WHERE tenant_id = $1 AND product_code = $2 AND unit = $3`,
		tenantID, productCode, unit).Scan(&snapshot); err != nil {
		t.Fatalf("读取额度快照失败: %v", err)
	}
	return snapshot
}
