package billing

// Gate 的纯单测（不连库）：判定顺序、decision.Err 映射、UNKNOWN 的 fail-open + 审计。
//
// 数据库口径的用例在 gate_e2e_test.go；这里用 fakeRepository 覆盖
// 「计费系统异常」这条路径（真实库里很难稳定复现一个可写审计的异常）。

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// gateFakeRepo 在 fakeRepository 的基础上预置价目与产品状态。
func newGateFakeRepo(metering string) *fakeRepository {
	return &fakeRepository{
		catalogItems: []CatalogItem{{
			ProductCode:  "yingke",
			ProductName:  "赢客专家",
			Edition:      EditionStandard,
			PriceVersion: "2027",
			AnnualPrice:  "6000",
			Quotas:       Quantities(`{"person":2000}`),
			GateMode:     metering,
			PricingModel: CatalogPricingPerUnit,
			IsActive:     true,
		}},
		gateProductState: GateProductState{OpenedEver: true},
		entitlementItems: []Entitlement{{
			ProductCode: "yingke", Unit: UnitPerson, Edition: EditionStandard,
			QuotaType: QuotaTypeOfficial, Granted: "2000", Used: "0", Balance: "2000", Status: "active",
		}},
	}
}

// TestCheckGateUnknownFailOpen 覆盖：产品状态查询报错 → UNKNOWN + Allow + 审计带错误详情。
func TestCheckGateUnknownFailOpen(t *testing.T) {
	repo := newGateFakeRepo(GateModePerAction)
	repo.gateProductStateErr = errors.New("db down")
	service := NewService(repo)

	decision, err := service.CheckGate(context.Background(), GateRequest{
		TenantID:   7,
		ActionCode: "deal.analysis",
		TraceID:    "trace-1",
		EmployeeID: 99,
	})
	if err != nil {
		t.Fatalf("计费异常应折成 UNKNOWN 而不是 error: %v", err)
	}
	if decision.State != GateUnknown || !decision.Allow || decision.Err() != nil {
		t.Fatalf("应 UNKNOWN + fail-open: %+v", decision)
	}
	if !strings.Contains(decision.Error, "db down") {
		t.Fatalf("UNKNOWN 应带错误详情，实际 %q", decision.Error)
	}
	if !decision.AuditLogged {
		t.Fatal("UNKNOWN 的审计应落库")
	}
	if len(repo.gateAudits) != 1 {
		t.Fatalf("应写 1 条审计，实际 %d", len(repo.gateAudits))
	}
	audit := repo.gateAudits[0]
	if audit.TenantID != 7 || audit.ActionCode != "deal.analysis" || audit.ProductCode != "yingke" {
		t.Fatalf("审计入参不对: %+v", audit)
	}
	if !strings.Contains(audit.Error, "db down") || audit.TraceID != "trace-1" || audit.EmployeeID != 99 {
		t.Fatalf("审计应带错误详情与请求上下文: %+v", audit)
	}

	// 审计写失败也必须放行（fail-open 的语义是不卡客户，不是不记录）。
	repo.gateProductStateErr = errors.New("db down")
	repo.gateAuditErr = errors.New("audit table missing")
	failed, err := service.CheckGate(context.Background(), GateRequest{TenantID: 7, ActionCode: "deal.analysis"})
	if err != nil || failed.State != GateUnknown || !failed.Allow {
		t.Fatalf("审计写失败仍要 fail-open: %+v, %v", failed, err)
	}
	if failed.AuditLogged {
		t.Fatal("审计写失败时 audit_logged 应为 false")
	}
}

// TestCheckGateUnknownOnQuotaReadError 覆盖额度查询失败也是 UNKNOWN（不是 insufficient）。
func TestCheckGateUnknownOnQuotaReadError(t *testing.T) {
	repo := newGateFakeRepo(GateModePerAction)
	repo.entitlementErr = errors.New("entitlement query timeout")
	service := NewService(repo)

	decision, err := service.CheckGate(context.Background(), GateRequest{TenantID: 7, ActionCode: "deal.analysis"})
	if err != nil {
		t.Fatalf("CheckGate: %v", err)
	}
	if decision.State != GateUnknown || !decision.Allow {
		t.Fatalf("额度查询失败应 UNKNOWN + 放行，不能报「额度不足」: %+v", decision)
	}
	if decision.Reason == GateReasonInsufficient {
		t.Fatal("查询失败不能被当成额度不足")
	}
}

// TestCheckGateDecisionErrMapping 覆盖 REJECTED → decision.Err() → GateRejection 的闭环。
func TestCheckGateDecisionErrMapping(t *testing.T) {
	base := GateDecision{Allow: false}
	cases := []struct {
		reason GateRejectReason
		want   error
	}{
		{GateReasonNotOpened, ErrProductNotOpened},
		{GateReasonExpired, ErrSubscriptionExpired},
		{GateReasonPaused, ErrSubscriptionPaused},
		{GateReasonInsufficient, ErrInsufficientEntitlement},
	}
	for _, tc := range cases {
		decision := base
		decision.State = GateRejected
		decision.Reason = tc.reason
		err := decision.Err()
		if !errors.Is(err, tc.want) {
			t.Fatalf("reason %s → %v，期望 %v", tc.reason, err, tc.want)
		}
		gate, ok := GateRejection(err)
		if !ok || gate.Code == "" || gate.Status == 0 || gate.Message == "" {
			t.Fatalf("reason %s 的 GateRejection 不完整: %+v", tc.reason, gate)
		}
	}
	// 放行与 UNKNOWN 都不返回错误。
	if err := (GateDecision{State: GateOpened, Allow: true}).Err(); err != nil {
		t.Fatalf("OPENED 不应返回错误: %v", err)
	}
	if err := (GateDecision{State: GateUnknown, Allow: true}).Err(); err != nil {
		t.Fatalf("UNKNOWN 不应返回错误: %v", err)
	}
}

// TestCheckGateRejectsUnregisteredAction 覆盖入参错误：未登记动作必须报错（不是 UNKNOWN）。
func TestCheckGateRejectsUnregisteredAction(t *testing.T) {
	service := NewService(newGateFakeRepo(GateModePerAction))
	if _, err := service.CheckGate(context.Background(), GateRequest{TenantID: 7, ActionCode: "content.unknown"}); err == nil {
		t.Fatal("未登记动作应返回 error")
	}
	if _, err := service.CheckGate(context.Background(), GateRequest{TenantID: 7, ActionCode: "deal.analysis", ProductCode: "huoke"}); err == nil {
		t.Fatal("动作与 product_code 不一致应返回 error")
	}
	// 白送动作传 items 也是调用方 bug。
	if _, err := service.CheckGate(context.Background(), GateRequest{
		TenantID: 7, ActionCode: "content.insight", Items: []DeductItem{{Unit: UnitShot, Amount: 1}},
	}); err == nil {
		t.Fatal("白送动作传 items 应返回 error")
	}
}

// TestCheckGateOpened 走一次完整放行路径（fakeRepository，不连库）。
func TestCheckGateOpened(t *testing.T) {
	service := NewService(newGateFakeRepo(GateModePerAction))
	decision, err := service.CheckGate(context.Background(), GateRequest{TenantID: 7, ActionCode: "deal.analysis"})
	if err != nil {
		t.Fatalf("CheckGate: %v", err)
	}
	if decision.State != GateOpened || !decision.Allow || decision.Err() != nil {
		t.Fatalf("应放行: %+v", decision)
	}
	if decision.ProductName != "赢客专家" || decision.GateMode != GateModePerAction {
		t.Fatalf("应带出产品名与 gate_mode: %+v", decision)
	}
	if len(decision.Items) != 1 || decision.Items[0].Unit != UnitPerson || decision.Items[0].Amount != 1 {
		t.Fatalf("人次型默认需求应为 1 人次: %+v", decision.Items)
	}
}

// TestCheckGateRejectsMissingTenant 校验 tenant_id 必填（白送动作也不能跳过租户校验）。
func TestCheckGateRejectsMissingTenant(t *testing.T) {
	service := NewService(newGateFakeRepo(GateModePerAction))
	for _, action := range []string{"deal.analysis", "content.insight"} {
		if _, err := service.CheckGate(context.Background(), GateRequest{TenantID: 0, ActionCode: action}); err == nil {
			t.Fatalf("动作 %s 缺 tenant_id 应返回 error", action)
		}
	}
}
