package billing_test

// 额度行级有效期的集成测试（真实 PostgreSQL）。
//
// 覆盖创始人批准的 A 方案：
//   · 续费新勾选产品：effective_from = 续费起点（下期起点），生效日前 gate/扣量拒绝；
//   · 续费未勾选产品：额度行 period_end 保持旧值，旧期结束后 gate 拒绝、到期任务按行清零；
//   · 历史行 effective_from = NULL 行为不变（立即生效）；
//   · 整户合同被续费延长时，未勾选行仍按自己的 period_end 被清；
//   · contract.ProductActive 同时考虑行级生效日与行级到期日。
//
// 运行方式：
//
//	BILLING_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_billing_test?sslmode=disable' \
//	  go test ./internal/billing/ -run TestRowLevelEffectivePeriod -count=1 -v

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/contract"
)

func TestRowLevelEffectivePeriod(t *testing.T) {
	env := newBillingTestEnv(t)
	ctx := env.ctx
	channelName, salesName := env.seedChannelWithSales("行级有效期")
	dateOnly := func(value time.Time) string { return value.Format("2006-01-02") }
	today := time.Now()
	baseEndDate := dateOnly(today.AddDate(0, 0, 365))
	baseEnd, err := time.Parse("2006-01-02", baseEndDate)
	if err != nil {
		t.Fatalf("解析基准到期日失败: %v", err)
	}
	renewEndDate := baseEnd.AddDate(0, 0, 365).Format("2006-01-02")
	svc := billing.NewService(billing.NewStore(env.pool))

	activate := func(t *testing.T, label string, codes []string) *billing.Institution {
		t.Helper()
		institution := env.createInstitution(
			fmt.Sprintf("行级有效期%s-%s", label, env.suffix), "口腔", []string{"口腔科"}, channelName, salesName)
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

	t.Run("续费勾选：未勾选行到期后按行失效与清零", func(t *testing.T) {
		institution := activate(t, "未勾选到期", []string{"yingke", "tingxie"})

		// 历史行 effective_from 为 NULL，行为不变：当前立即生效。
		initialTingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if initialTingxie.EffectiveFrom != "" {
			t.Fatalf("历史行 effective_from 应为空（立即生效），实际 %q", initialTingxie.EffectiveFrom)
		}
		if decision := checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "emr.visit",
			Items:      []billing.DeductItem{{Unit: "person", Amount: 1}},
		}); decision.State != billing.GateOpened || !decision.Allow {
			t.Fatalf("历史行当前应放行，实际 %+v", decision)
		}

		// 只续赢客，不勾听写：听写行 period_end 保持旧值，赢客行续到下一期。
		renew(t, institution, renewEndDate, []string{"yingke"})
		afterRenewTingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if afterRenewTingxie.PeriodEnd != baseEndDate {
			t.Fatalf("未勾选的听写 period_end 应保持 %s，实际 %s", baseEndDate, afterRenewTingxie.PeriodEnd)
		}
		if afterRenewTingxie.EffectiveFrom != "" {
			t.Fatalf("续费已有行应保持立即生效，实际 effective_from=%q", afterRenewTingxie.EffectiveFrom)
		}
		afterRenewYingke := readOfficialRow(t, env, institution.ID, "yingke")
		if afterRenewYingke.PeriodEnd != renewEndDate {
			t.Fatalf("续了的赢客 period_end 应为 %s，实际 %s", renewEndDate, afterRenewYingke.PeriodEnd)
		}
		if afterRenewYingke.EffectiveFrom != "" {
			t.Fatalf("续了的赢客应保持立即生效，实际 effective_from=%q", afterRenewYingke.EffectiveFrom)
		}
		// 旧期还没结束：听写仍可用。
		if decision := checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "emr.visit",
			Items:      []billing.DeductItem{{Unit: "person", Amount: 1}},
		}); decision.State != billing.GateOpened {
			t.Fatalf("旧期未结束听写应仍放行，实际 %+v", decision)
		}

		// 模拟时间流逝到旧期之后：合同已被续费延长（active 且到期日在未来），
		// 但未勾选的听写额度行 period_end 已过。
		if _, err := env.pool.Exec(ctx, `
UPDATE product_entitlements
SET period_end = CURRENT_DATE - 1, updated_at = NOW()
WHERE tenant_id = $1 AND product_code = 'tingxie'`, institution.ID); err != nil {
			t.Fatalf("模拟听写行到期失败: %v", err)
		}
		decision := checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "emr.visit",
			Items:      []billing.DeductItem{{Unit: "person", Amount: 1}},
		})
		if decision.State != billing.GateRejected || decision.Allow {
			t.Fatalf("听写行过期后 gate 应拒绝，实际 %+v", decision)
		}
		if decision.Reason != billing.GateReasonInsufficient {
			t.Fatalf("行级过期后 gate 应报额度不足（无可用行），实际 reason=%s", decision.Reason)
		}
		if active, err := contract.ProductActive(ctx, env.pool, institution.ID, "tingxie", time.Now()); err != nil {
			t.Fatalf("ProductActive(tingxie): %v", err)
		} else if active {
			t.Fatal("听写行 period_end 已过，contract.ProductActive 应为 false")
		}
		if active, err := contract.ProductActive(ctx, env.pool, institution.ID, "yingke", time.Now()); err != nil {
			t.Fatalf("ProductActive(yingke): %v", err)
		} else if !active {
			t.Fatal("续了的赢客仍有效，contract.ProductActive 应为 true")
		}

		// 到期任务：整户合同已延长，但未勾选行仍应按自己的 period_end 被清。
		if _, err := svc.ExpireDueSubscriptions(ctx); err != nil {
			t.Fatalf("到期处理失败: %v", err)
		}
		clearedTingxie := readOfficialRow(t, env, institution.ID, "tingxie")
		if clearedTingxie.Status != "cleared" || money(clearedTingxie.Balance) != "0.00" {
			t.Fatalf("未勾选的听写行应被清零，实际 status=%s balance=%s", clearedTingxie.Status, clearedTingxie.Balance)
		}
		survivedYingke := readOfficialRow(t, env, institution.ID, "yingke")
		if survivedYingke.Status != "active" || money(survivedYingke.Balance) == "0.00" {
			t.Fatalf("续了的赢客行不应被清零，实际 %+v", survivedYingke)
		}
		var activeContracts int
		if err := env.pool.QueryRow(ctx, `
SELECT count(*) FROM subscription_periods
WHERE tenant_id = $1 AND status = 'active' AND expired_on >= CURRENT_DATE`, institution.ID).Scan(&activeContracts); err != nil {
			t.Fatalf("读取合同行状态失败: %v", err)
		}
		if activeContracts != 1 {
			t.Fatalf("整户合同应保持 active（已被续费延长），实际 active 合同行数 %d", activeContracts)
		}
	})

	t.Run("新勾选产品：effective_from=renewFrom，生效日前拒绝、之后放行", func(t *testing.T) {
		institution := activate(t, "新勾选生效日", []string{"tingxie"})
		renewed := renew(t, institution, renewEndDate, []string{"tingxie", "hegui"})

		hegui := readOfficialRow(t, env, institution.ID, "hegui")
		if hegui.EffectiveFrom != baseEndDate {
			t.Fatalf("新勾选合规 effective_from 应为续费起点 %s，实际 %q", baseEndDate, hegui.EffectiveFrom)
		}
		if hegui.PeriodEnd != renewEndDate {
			t.Fatalf("新勾选合规 period_end 应为 %s，实际 %s", renewEndDate, hegui.PeriodEnd)
		}
		if hegui.Status != "active" {
			t.Fatalf("新勾选合规行状态应为 active，实际 %s", hegui.Status)
		}
		// 机构详情把下期才生效的额度标记为待生效（前端据此显示「待生效」）。
		if got := renewed.Products["hegui"]["person"]; got.EffectiveFrom != baseEndDate {
			t.Fatalf("机构额度应带出待生效日 %s，实际 %q", baseEndDate, got.EffectiveFrom)
		}

		// 生效日前：产品有行、有额度，但当前不可用。
		decision := checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "compliance.check",
			Items:      []billing.DeductItem{{Unit: "person", Amount: 1}},
		})
		if decision.State != billing.GateRejected || decision.Allow {
			t.Fatalf("新勾选合规生效日前 gate 应拒绝，实际 %+v", decision)
		}
		if active, err := contract.ProductActive(ctx, env.pool, institution.ID, "hegui", time.Now()); err != nil {
			t.Fatalf("ProductActive(hegui): %v", err)
		} else if active {
			t.Fatal("新勾选合规尚未生效，contract.ProductActive 应为 false")
		}
		if err := svc.CheckQuota(ctx, institution.ID, "hegui", []billing.DeductItem{{Unit: "person", Amount: 1}}); !errors.Is(err, billing.ErrInsufficientEntitlement) {
			t.Fatalf("生效日前 CheckQuota 应报额度不足，实际: %v", err)
		}
		if _, err := svc.Deduct(ctx, billing.DeductInput{
			TenantID:       institution.ID,
			ProductCode:    "hegui",
			Items:          []billing.DeductItem{{Unit: "person", Amount: 1}},
			IdempotencyKey: fmt.Sprintf("rowlevel:hegui:%d:before", time.Now().UnixNano()),
			Reason:         "生效日前扣量应失败",
		}); !errors.Is(err, billing.ErrInsufficientEntitlement) {
			t.Fatalf("生效日前 Deduct 应报额度不足，实际: %v", err)
		}

		// 模拟到达下期起点：effective_from 已到，行级到期日仍覆盖今天。
		if _, err := env.pool.Exec(ctx, `
UPDATE product_entitlements
SET effective_from = CURRENT_DATE - 1, updated_at = NOW()
WHERE tenant_id = $1 AND product_code = 'hegui'`, institution.ID); err != nil {
			t.Fatalf("模拟合规行生效失败: %v", err)
		}
		decision = checkGate(t, env, billing.GateRequest{
			TenantID:   institution.ID,
			ActionCode: "compliance.check",
			Items:      []billing.DeductItem{{Unit: "person", Amount: 1}},
		})
		if decision.State != billing.GateOpened || !decision.Allow {
			t.Fatalf("合规生效后 gate 应放行，实际 %+v", decision)
		}
		if active, err := contract.ProductActive(ctx, env.pool, institution.ID, "hegui", time.Now()); err != nil {
			t.Fatalf("ProductActive(hegui after): %v", err)
		} else if !active {
			t.Fatal("合规生效后 contract.ProductActive 应为 true")
		}
		if err := svc.CheckQuota(ctx, institution.ID, "hegui", []billing.DeductItem{{Unit: "person", Amount: 1}}); err != nil {
			t.Fatalf("合规生效后 CheckQuota 应通过，实际: %v", err)
		}
		if _, err := svc.Deduct(ctx, billing.DeductInput{
			TenantID:       institution.ID,
			ProductCode:    "hegui",
			Items:          []billing.DeductItem{{Unit: "person", Amount: 1}},
			IdempotencyKey: fmt.Sprintf("rowlevel:hegui:%d:after", time.Now().UnixNano()),
			Reason:         "生效后扣量",
		}); err != nil {
			t.Fatalf("合规生效后 Deduct 应通过，实际: %v", err)
		}
	})
}
