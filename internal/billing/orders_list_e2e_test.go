package billing_test

// GET /api/v1/ops/orders 列表分页的数据库集成测试（D-4 修复）：
// ListOrders 的 SQL 是「LIMIT $N OFFSET $N+1」，实参顺序曾写反（LIMIT 拿 offset、
// OFFSET 拿 pageSize），第 1 页恒为 LIMIT 0、列表永远返回空 items（total 正确）。
// 这里用真实 PostgreSQL 钉死分页行为：每页条数、跨页不重叠、total 稳定、排序正确。

import (
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

func TestListOrdersPaginationE2E(t *testing.T) {
	env := newBillingTestEnv(t)
	channelName, salesName := env.seedChannelWithSales("订单分页")
	institution := env.createInstitution("订单分页门诊", "口腔", []string{"口腔科"}, channelName, salesName)

	// 三张订单，同一机构：1 张正式开通单（suifang）+ 2 张增量单（suifang person 各 1 包）。
	env.activateFormalUnpaid(institution.ID, "suifang")
	for i := 0; i < 2; i++ {
		if _, err := env.svc.AddIncrement(env.ctx, institution.ID, billing.IncrementRequest{
			Code: "suifang", Unit: "person", Packs: 1,
		}, env.adminID); err != nil {
			t.Fatalf("第 %d 次加量失败: %v", i+1, err)
		}
	}

	service := billing.NewService(billing.NewStore(env.pool))

	page1, err := service.ListOrders(env.ctx, billing.OrderQuery{
		TenantID: institution.ID, Page: 1, PageSize: 2,
	})
	if err != nil {
		t.Fatalf("第 1 页查询失败: %v", err)
	}
	if page1.Total != 3 {
		t.Fatalf("total 应为 3，实际 %d", page1.Total)
	}
	if len(page1.Items) != 2 {
		t.Fatalf("第 1 页（size=2）应返回 2 条，实际 %d（修复前恒为 0）", len(page1.Items))
	}

	page2, err := service.ListOrders(env.ctx, billing.OrderQuery{
		TenantID: institution.ID, Page: 2, PageSize: 2,
	})
	if err != nil {
		t.Fatalf("第 2 页查询失败: %v", err)
	}
	if page2.Total != 3 || len(page2.Items) != 1 {
		t.Fatalf("第 2 页应 total=3 且 1 条，实际 total=%d items=%d", page2.Total, len(page2.Items))
	}

	// 两页不重叠、合起来恰好是全部 3 张订单，且按 created_at DESC, id DESC 排序。
	seen := map[int64]bool{}
	for _, order := range page1.Items {
		seen[order.ID] = true
	}
	for _, order := range page2.Items {
		if seen[order.ID] {
			t.Fatalf("分页重叠：订单 %d 同时出现在两页", order.ID)
		}
		seen[order.ID] = true
	}
	if len(seen) != 3 {
		t.Fatalf("两页合计应覆盖 3 张订单，实际 %d", len(seen))
	}
	if page1.Items[0].ID < page1.Items[1].ID {
		t.Fatalf("第 1 页应按 id DESC 排序，实际 %d < %d", page1.Items[0].ID, page1.Items[1].ID)
	}

	// 默认分页：不传 page/size 时第 1 页、每页 50 条，全部返回。
	all, err := service.ListOrders(env.ctx, billing.OrderQuery{TenantID: institution.ID})
	if err != nil {
		t.Fatalf("默认分页查询失败: %v", err)
	}
	if all.Total != 3 || len(all.Items) != 3 || all.Page != billing.DefaultOrderPage ||
		all.PageSize != billing.DefaultOrderPageSize {
		t.Fatalf("默认分页不对: total=%d items=%d page=%d size=%d",
			all.Total, len(all.Items), all.Page, all.PageSize)
	}
}
