package billing_test

// 试用产品移除 / 重新加回（真实 PostgreSQL）：
//   · 移除试用产品 → 试用行 cleared + grant 流水保留，ProductActive=false；
//   · 门户 openedEver 只认 official 行/正式发放，所以移除后为「未开通」；
//   · SetTrialProducts / AddProduct 重新加回不会被「已有行」拒绝；
//   · 曾正式购买、到期 cleared 的产品仍 openedEver=true（显示「已到期」）。

import (
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

func TestTrialProductRemovalShowsNotOpenedAndCanReAdd(t *testing.T) {
	env := newBillingTestEnv(t)
	channelName, salesName := env.seedChannelWithSales("试用移除")
	institution := env.createInstitution("试用移除门诊", "口腔", []string{"口腔科"}, channelName, salesName)

	if _, err := env.svc.ActivateTrial(env.ctx, institution.ID, billing.TrialActivationRequest{
		ProductCodes:      []string{"tingxie", "suifang"},
		Days:              14,
		AllowNoConsultant: true,
	}, env.adminID); err != nil {
		t.Fatalf("开通试用失败: %v", err)
	}

	// 移除 suifang：只保留 tingxie。
	if _, err := env.svc.SetTrialProducts(env.ctx, institution.ID, billing.SetTrialProductsRequest{
		ProductCodes: []string{"tingxie"},
	}, env.adminID); err != nil {
		t.Fatalf("移除试用产品失败: %v", err)
	}

	var status, granted, balance string
	if err := env.pool.QueryRow(env.ctx, `
SELECT status, granted::text, balance::text
FROM product_entitlements
WHERE tenant_id = $1 AND product_code = 'suifang' AND quota_type = 'trial'
ORDER BY unit, edition, id LIMIT 1`, institution.ID).Scan(&status, &granted, &balance); err != nil {
		t.Fatalf("读取移除后的试用行失败: %v", err)
	}
	if status != "cleared" || granted != "0.00" || balance != "0.00" {
		t.Fatalf("移除后的试用行应 cleared 且清零，实际 status=%s granted=%s balance=%s", status, granted, balance)
	}

	// 移除流水保留（审计 + 重新加回）。
	var ledgerRows int64
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*) FROM entitlement_ledger
WHERE tenant_id = $1 AND product_code = 'suifang' AND type = 'usage'
  AND source = 'expired' AND reason LIKE '移除试用产品%'`, institution.ID).Scan(&ledgerRows); err != nil {
		t.Fatalf("读取移除流水失败: %v", err)
	}
	if ledgerRows < 1 {
		t.Fatalf("移除试用产品应写 usage/expired 流水，实际 %d 行", ledgerRows)
	}

	// 产品有效判定与门户态数据：移除后 = 未开通（非 active，也无 official 行）。
	billingSvc := billing.NewService(billing.NewStore(env.pool))
	access, err := billingSvc.ListProductAccess(env.ctx, institution.ID, "suifang", time.Now())
	if err != nil {
		t.Fatalf("ListProductAccess(suifang): %v", err)
	}
	if len(access) != 1 {
		t.Fatalf("应返回 1 个 suifang 状态，实际 %+v", access)
	}
	if access[0].Effective || access[0].OpenedEver {
		t.Fatalf("移除试用产品后应 effective=false/opened_ever=false，实际 %+v", access[0])
	}
	if access[0].Balance != billing.Decimal("0") {
		t.Fatalf("移除试用产品后余额应清零，实际 %+v", access[0])
	}

	// 重新加回：SetTrialProducts 把同一行恢复为 active，不新增重复行。
	if _, err := env.svc.SetTrialProducts(env.ctx, institution.ID, billing.SetTrialProductsRequest{
		ProductCodes: []string{"tingxie", "suifang"},
	}, env.adminID); err != nil {
		t.Fatalf("重新加回试用产品失败: %v", err)
	}
	var rows int64
	if err := env.pool.QueryRow(env.ctx, `
SELECT count(*) FROM product_entitlements
WHERE tenant_id = $1 AND product_code = 'suifang' AND quota_type = 'trial'`, institution.ID).Scan(&rows); err != nil {
		t.Fatalf("统计重新加回行失败: %v", err)
	}
	if rows < 1 {
		t.Fatal("重新加回后应有试用额度行")
	}
	access, err = billingSvc.ListProductAccess(env.ctx, institution.ID, "suifang", time.Now())
	if err != nil {
		t.Fatalf("ListProductAccess(suifang) after re-add: %v", err)
	}
	if !access[0].Effective {
		t.Fatalf("重新加回后应 ProductActive=true，实际 %+v", access[0])
	}
	if access[0].OpenedEver {
		t.Fatalf("仅试用行不应让 opened_ever=true（试用不算正式开通），实际 %+v", access[0])
	}

	// 再移除后用 AddProduct（试用机构加产品）重新加回，不能被「已有 trial 行」拒绝。
	if _, err := env.svc.SetTrialProducts(env.ctx, institution.ID, billing.SetTrialProductsRequest{
		ProductCodes: []string{"tingxie"},
	}, env.adminID); err != nil {
		t.Fatalf("再次移除试用产品失败: %v", err)
	}
	if _, err := env.svc.AddProduct(env.ctx, institution.ID, billing.AddProductRequest{Code: "suifang"}, env.adminID); err != nil {
		t.Fatalf("移除后通过 AddProduct 重新加回失败: %v", err)
	}
}

func TestFormalProductClearedShowsExpiredAndCanReAdd(t *testing.T) {
	env := newBillingTestEnv(t)
	institution := activateLifecycleInstitution(t, env, "suifang")

	// 模拟正式产品到期后 cleared（行仍在）。
	if _, err := env.pool.Exec(env.ctx, `
UPDATE product_entitlements
SET granted = 0, used = 0, rollover_bal = 0, balance = 0, status = 'cleared'
WHERE tenant_id = $1 AND product_code = 'suifang' AND quota_type = 'official'`, institution.ID); err != nil {
		t.Fatalf("模拟正式产品到期清零失败: %v", err)
	}

	billingSvc := billing.NewService(billing.NewStore(env.pool))
	access, err := billingSvc.ListProductAccess(env.ctx, institution.ID, "suifang", time.Now())
	if err != nil {
		t.Fatalf("ListProductAccess(suifang): %v", err)
	}
	if access[0].Effective || !access[0].OpenedEver {
		t.Fatalf("正式产品 cleared 后应 effective=false/opened_ever=true（已到期），实际 %+v", access[0])
	}

	// 已有 official cleared 行的产品应允许重新加产品（不再因「已有 official 行」被拒）。
	if _, err := env.svc.AddProduct(env.ctx, institution.ID, billing.AddProductRequest{Code: "suifang"}, env.adminID); err != nil {
		if strings.Contains(err.Error(), "已有此产品") {
			t.Fatalf("cleared 的 official 行不应阻止重新加产品: %v", err)
		}
		t.Fatalf("重新加正式产品失败: %v", err)
	}
	access, err = billingSvc.ListProductAccess(env.ctx, institution.ID, "suifang", time.Now())
	if err != nil {
		t.Fatalf("ListProductAccess(suifang) after re-add: %v", err)
	}
	if !access[0].Effective || !access[0].OpenedEver {
		t.Fatalf("重新加正式产品后应 effective=true/opened_ever=true，实际 %+v", access[0])
	}
}
