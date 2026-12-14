package content

// generate-all 交付扣费的 PostgreSQL e2e：文稿落库成功后按 form 扣 1。
// 幂等键按「每次生成」计（2026-12-14 口径，content:article:<id>:<genKey>:deliver）：
// 同一 genKey 重放（回调/重试）不重复扣，新 genKey（重新生成）必须再扣一次；
// 图类 form 落库不扣 record。
// 覆盖缺陷：generate-all 只调 updateContentItemV2、全链路没有 chargeArticle，
// 生成文章后 record 余额不动。

import (
	"context"
	"fmt"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestGenerateAllDeliverChargeE2E(t *testing.T) {
	env := billingtest.New(t)
	env.SeedEntitlement("huoke", billing.UnitRecord, "600")
	env.SeedEntitlement("huoke", billing.UnitVideoScript, "10")
	env.SeedEntitlement("huoke", billing.UnitShot, "100")

	store := NewStore(env.Pool)
	svc := &Service{store: store, billing: env.Service}
	ctx := env.Ctx
	// content_items 没有 tenant 外键，billingtest 的租户清理不会带走它们。
	t.Cleanup(func() {
		_, _ = env.Pool.Exec(context.Background(), `DELETE FROM content_items WHERE tenant_id = $1`, env.TenantID)
	})

	newDraft := func(title string) map[string]any {
		return map[string]any{"title": title, "publish_package": map[string]any{"tags": []string{}}}
	}

	// 1) 文章：generate-all 的落库出口成功后 record 600 → 599。
	articleID, _, err := store.getOrCreateContentItemByTopic(ctx, env.TenantID, 0, "", "article")
	if err != nil {
		t.Fatalf("create article content: %v", err)
	}
	if err := svc.persistGeneratedDraft(ctx, env.TenantID, articleID, "article", newDraft("e2e 文章"), []string{}, "gen-article"); err != nil {
		t.Fatalf("persist generated article: %v", err)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "599.00" {
		t.Fatalf("record balance after generate-all article = %s, want 599.00", got)
	}
	if got := env.UsageCount("huoke", billing.UnitRecord); got != 1 {
		t.Fatalf("record usage rows = %d, want 1", got)
	}
	wantKey := fmt.Sprintf("content:article:%d:gen-article:deliver", articleID)
	entries := env.UsageLedger("huoke")
	if len(entries) != 1 || entries[0].Unit != billing.UnitRecord ||
		entries[0].Amount != "-1.00" || entries[0].Key != wantKey {
		t.Fatalf("article usage ledger = %+v, want one record -1.00 keyed %q", entries, wantKey)
	}

	// 2) 同一 genKey 重放（回调/重试）：幂等键相同，不重复扣。
	if err := svc.persistGeneratedDraft(ctx, env.TenantID, articleID, "article", newDraft("e2e 文章（重放）"), nil, "gen-article"); err != nil {
		t.Fatalf("persist replayed article: %v", err)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "599.00" {
		t.Fatalf("record balance after replaying same genKey = %s, want 599.00 (idempotent)", got)
	}
	if got := env.UsageCount("huoke", billing.UnitRecord); got != 1 {
		t.Fatalf("record usage rows after replaying same genKey = %d, want 1 (idempotent)", got)
	}

	// 2b) 新一次生成（新 genKey）：按「每次生成」计费，同一篇重生成必须再扣。
	if err := svc.persistGeneratedDraft(ctx, env.TenantID, articleID, "article", newDraft("e2e 文章（重生成）"), nil, "gen-regen"); err != nil {
		t.Fatalf("persist regenerated article: %v", err)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "598.00" {
		t.Fatalf("record balance after regenerating same content = %s, want 598.00 (per-generation billing)", got)
	}
	if got := env.UsageCount("huoke", billing.UnitRecord); got != 2 {
		t.Fatalf("record usage rows after regenerating same content = %d, want 2", got)
	}
	regenKey := fmt.Sprintf("content:article:%d:gen-regen:deliver", articleID)
	if entries := env.UsageLedger("huoke"); len(entries) != 2 || entries[1].Key != regenKey {
		t.Fatalf("regeneration ledger = %+v, want newest key %q", entries, regenKey)
	}

	// 3) 图类 form：文字白送，落库不扣 record，也不扣 shot（shot 在图片生成成功时才扣）。
	graphicID, _, err := store.getOrCreateContentItemByTopic(ctx, env.TenantID, 0, "", "graphic")
	if err != nil {
		t.Fatalf("create graphic content: %v", err)
	}
	if err := svc.persistGeneratedDraft(ctx, env.TenantID, graphicID, "graphic", newDraft("e2e 图文笔记"), nil, "gen-legacy"); err != nil {
		t.Fatalf("persist generated graphic: %v", err)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "598.00" {
		t.Fatalf("record balance after graphic generate-all = %s, want 598.00 (images-only form)", got)
	}
	if got := env.UsageCount("huoke", billing.UnitShot); got != 0 {
		t.Fatalf("shot usage rows after graphic persist = %d, want 0 (charged only on image success)", got)
	}

	// 4) 视频脚本：按 form 映射扣 video_script 1，不动 record。
	scriptID, _, err := store.getOrCreateContentItemByTopic(ctx, env.TenantID, 0, "", "script")
	if err != nil {
		t.Fatalf("create script content: %v", err)
	}
	if err := svc.persistGeneratedDraft(ctx, env.TenantID, scriptID, "script", newDraft("e2e 口播稿"), nil, "gen-legacy"); err != nil {
		t.Fatalf("persist generated script: %v", err)
	}
	if got := env.Balance("huoke", billing.UnitVideoScript); got != "9.00" {
		t.Fatalf("video_script balance after script generate-all = %s, want 9.00", got)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "598.00" {
		t.Fatalf("record balance after script generate-all = %s, want 598.00", got)
	}
}
