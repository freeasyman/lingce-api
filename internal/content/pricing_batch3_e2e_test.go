package content

// 第 3 批 C06/C07/C08/C09 的真实 PostgreSQL e2e：获客先锋按产出计费
// （record / video_script / shot），洞察与 AI 诊断白送。
// 覆盖：form → 单位映射真的落到流水；重复回调幂等；额度不足由 gate 拒绝且不扣；
// 白送动作只查开通、不产生扣量。

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/billing/billingtest"
)

func TestContentPricingSwitchE2E(t *testing.T) {
	env := billingtest.New(t)
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("huoke", billing.UnitRecord, "1")
	env.SeedEntitlement("huoke", billing.UnitVideoScript, "1")
	env.SeedEntitlement("huoke", billing.UnitShot, "10")

	// 1) 文章 → record 1；同一篇重复保存只扣一次。
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "article", 1); err != nil {
		t.Fatalf("article gate should allow: %v", err)
	}
	svc.chargeArticle(ctx, env.TenantID, 101, "article", "gen1")
	svc.chargeArticle(ctx, env.TenantID, 101, "article", "gen1")
	if got := env.UsageCount("huoke", billing.UnitRecord); got != 1 {
		t.Fatalf("record usage rows = %d, want 1 (idempotent)", got)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "0.00" {
		t.Fatalf("record balance = %s, want 0.00", got)
	}

	// 2) 口播稿 / 分镜 → video_script 1。
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "script", 1); err != nil {
		t.Fatalf("script gate should allow: %v", err)
	}
	svc.chargeArticle(ctx, env.TenantID, 102, "script", "gen1")
	if got := env.UsageCount("huoke", billing.UnitVideoScript); got != 1 {
		t.Fatalf("video_script usage rows = %d, want 1", got)
	}
	if got := env.TotalUsageAmount("huoke", billing.UnitVideoScript); got != "-1.00" {
		t.Fatalf("video_script usage total = %s, want -1.00", got)
	}

	// 3) 图文笔记：保存不扣；卡片图生成成功按张扣 shot（第三轮口径）。
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "graphic", 1); err != nil {
		t.Fatalf("graphic save must not precheck shot: %v", err)
	}
	svc.chargeArticle(ctx, env.TenantID, 103, "graphic", "gen1")
	if got := env.UsageCount("huoke", billing.UnitShot); got != 0 {
		t.Fatalf("saving graphic note must not deduct, shot usage rows = %d", got)
	}
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 3); err != nil {
		t.Fatalf("graphic card image gate should allow 3: %v", err)
	}
	svc.chargeGeneratedImages(ctx, env.TenantID, "e2e-graphic-cards", []string{"a.png", "b.png", "c.png"})
	if got := env.Balance("huoke", billing.UnitShot); got != "7.00" {
		t.Fatalf("shot balance = %s, want 7.00 (3 graphic cards)", got)
	}
	if got := env.UsageCount("huoke", billing.UnitShot); got != 1 {
		t.Fatalf("graphic card usage rows = %d, want 1 (3 张一笔)", got)
	}

	// 3b) 非 graphic（文章配图）同规则：按张扣 shot N；同 key 重放不重复扣。
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 2); err != nil {
		t.Fatalf("article image gate should allow: %v", err)
	}
	svc.chargeGeneratedImages(ctx, env.TenantID, "e2e-img", []string{"a.png", "b.png"})
	svc.chargeGeneratedImages(ctx, env.TenantID, "e2e-img", []string{"a.png", "b.png"})
	if got := env.Balance("huoke", billing.UnitShot); got != "5.00" {
		t.Fatalf("shot balance = %s, want 5.00 (3 graphic cards + 2 article images)", got)
	}
	if got := env.UsageCount("huoke", billing.UnitShot); got != 2 {
		t.Fatalf("shot usage rows = %d, want 2 (graphic cards + article images)", got)
	}

	// 4) 余额 0 的 record：gate 报额度不足，不进入扣量。
	err := svc.ensureContentFormGate(ctx, env.TenantID, "article", 1)
	if !errors.Is(err, ErrContentQuotaExhausted) {
		t.Fatalf("article gate at zero balance = %v, want ErrContentQuotaExhausted", err)
	}
	before := env.UsageCount("huoke", "")
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "article", 1); err == nil {
		t.Fatal("expected gate rejection")
	}
	if after := env.UsageCount("huoke", ""); after != before {
		t.Fatalf("rejected delivery changed ledger: before=%d after=%d", before, after)
	}
	// record 余额 0 时新的文章保存（不同 id）也不会把余额扣成负数。
	svc.chargeArticle(ctx, env.TenantID, 104, "article", "gen1")
	if got := env.Balance("huoke", billing.UnitRecord); got != "0.00" {
		t.Fatalf("record balance after over-quota save = %s, want 0.00 (strict)", got)
	}
	if got := env.UsageCount("huoke", ""); got != before {
		t.Fatalf("over-quota article wrote usage: %d, want %d", got, before)
	}

	// 5) 白送动作：洞察 / AI 回答诊断只查开通 + 有效期，不产生扣量。
	for _, action := range []string{contentGateActionInsight, contentGateActionAIVisibility} {
		if err := svc.ensureFreeContentAction(ctx, env.TenantID, action); err != nil {
			t.Fatalf("%s gate should allow: %v", action, err)
		}
	}
	if after := env.UsageCount("huoke", ""); after != before {
		t.Fatalf("free actions must not deduct: before=%d after=%d", before, after)
	}

	// 6) 流水单位与幂等键逐条核对。
	ledger := env.UsageLedger("huoke")
	want := []struct {
		unit   string
		amount string
		key    string
	}{
		{billing.UnitRecord, "-1.00", "content:article:101:gen1:deliver"},
		{billing.UnitVideoScript, "-1.00", "content:article:102:gen1:deliver"},
		{billing.UnitShot, "-3.00", "content:card-image:e2e-graphic-cards"},
		{billing.UnitShot, "-2.00", "content:card-image:e2e-img"},
	}
	if len(ledger) != len(want) {
		t.Fatalf("ledger rows = %d, want %d: %+v", len(ledger), len(want), ledger)
	}
	for index, expected := range want {
		if ledger[index] != (billingtest.LedgerEntry{Unit: expected.unit, Amount: expected.amount, Key: expected.key}) {
			t.Fatalf("ledger[%d] = %+v, want %+v", index, ledger[index], expected)
		}
	}
}

// 最终口径（2026-12-14 创始人定版）的真实 PG e2e：
//   - 图类 form（小红书笔记/朋友圈/海报）保存不扣 record，唯一扣点 = 配图生成成功按张扣 shot；
//   - 公众号文（article）保存扣 record 1；
//   - 口播（script）/ 分镜（storyboard）保存各扣 video_script 1；分镜图按张扣 shot。
func TestImageFormsSaveFreeAndScriptUnitsE2E(t *testing.T) {
	env := billingtest.New(t)
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("huoke", billing.UnitRecord, "1")
	env.SeedEntitlement("huoke", billing.UnitVideoScript, "2")
	env.SeedEntitlement("huoke", billing.UnitShot, "10")

	// 1) 公众号文保存 → record 扣 1（余额 1 → 0）。
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "article", 1); err != nil {
		t.Fatalf("article gate should allow: %v", err)
	}
	svc.chargeArticle(ctx, env.TenantID, 301, "article", "gen1")
	if got := env.UsageCount("huoke", billing.UnitRecord); got != 1 {
		t.Fatalf("record usage rows = %d, want 1", got)
	}
	if got := env.Balance("huoke", billing.UnitRecord); got != "0.00" {
		t.Fatalf("record balance = %s, want 0.00", got)
	}

	// 2) 图类 form 保存 → 流水完全不变（文字白送）；小红书配图 N=3 张 → shot 扣 3。
	usageBefore := env.UsageCount("huoke", "")
	for _, form := range []string{"xhs_note", "moments", "poster"} {
		if err := svc.ensureContentFormGate(ctx, env.TenantID, form, 1); err != nil {
			t.Fatalf("%s save must not gate: %v", form, err)
		}
		svc.chargeArticle(ctx, env.TenantID, 302, form, "gen1")
	}
	if got := env.UsageCount("huoke", ""); got != usageBefore {
		t.Fatalf("image form saves changed ledger: before=%d after=%d", usageBefore, got)
	}
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 3); err != nil {
		t.Fatalf("xhs image gate should allow 3: %v", err)
	}
	svc.chargeGeneratedImages(ctx, env.TenantID, "e2e-xhs-images", []string{"a.png", "b.png", "c.png"})
	if got := env.Balance("huoke", billing.UnitShot); got != "7.00" {
		t.Fatalf("shot balance = %s, want 7.00 (3 xhs images)", got)
	}

	// 3) 口播 / 分镜保存 → video_script 各扣 1（余额 2 → 0）。
	for i, form := range []string{"script", "storyboard"} {
		if err := svc.ensureContentFormGate(ctx, env.TenantID, form, 1); err != nil {
			t.Fatalf("%s gate should allow: %v", form, err)
		}
		svc.chargeArticle(ctx, env.TenantID, int64(303+i), form, "gen1")
	}
	if got := env.UsageCount("huoke", billing.UnitVideoScript); got != 2 {
		t.Fatalf("video_script usage rows = %d, want 2", got)
	}
	if got := env.Balance("huoke", billing.UnitVideoScript); got != "0.00" {
		t.Fatalf("video_script balance = %s, want 0.00", got)
	}
	if got := env.TotalUsageAmount("huoke", billing.UnitVideoScript); got != "-2.00" {
		t.Fatalf("video_script usage total = %s, want -2.00", got)
	}

	// 4) 分镜图生成按张扣 shot（与其它图同规则）。
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 2); err != nil {
		t.Fatalf("storyboard image gate should allow 2: %v", err)
	}
	svc.chargeGeneratedImages(ctx, env.TenantID, "e2e-storyboard-images", []string{"1.png", "2.png"})
	if got := env.Balance("huoke", billing.UnitShot); got != "5.00" {
		t.Fatalf("shot balance = %s, want 5.00 (3 xhs + 2 storyboard images)", got)
	}

	// 5) 流水逐条核对：单位、金额、幂等键（保存类 content:article:<id>:<genKey>:deliver，图 content:card-image:<key>）。
	ledger := env.UsageLedger("huoke")
	want := []struct {
		unit   string
		amount string
		key    string
	}{
		{billing.UnitRecord, "-1.00", "content:article:301:gen1:deliver"},
		{billing.UnitShot, "-3.00", "content:card-image:e2e-xhs-images"},
		{billing.UnitVideoScript, "-1.00", "content:article:303:gen1:deliver"},
		{billing.UnitVideoScript, "-1.00", "content:article:304:gen1:deliver"},
		{billing.UnitShot, "-2.00", "content:card-image:e2e-storyboard-images"},
	}
	if len(ledger) != len(want) {
		t.Fatalf("ledger rows = %d, want %d: %+v", len(ledger), len(want), ledger)
	}
	for index, expected := range want {
		if ledger[index] != (billingtest.LedgerEntry{Unit: expected.unit, Amount: expected.amount, Key: expected.key}) {
			t.Fatalf("ledger[%d] = %+v, want %+v", index, ledger[index], expected)
		}
	}
}

// 第三轮口径：唯一扣点 = 卡片图「生成成功」时按张扣 shot；保存图文笔记不扣费。
// 生成 N 张扣 N 张，保存/重复保存流水不变（不双扣）。
func TestGraphicNoteChargedOnImageGenerationE2E(t *testing.T) {
	env := billingtest.New(t)
	svc := &Service{billing: env.Service}
	ctx := context.Background()

	env.SeedEntitlement("huoke", billing.UnitShot, "2")

	// 1) 保存图文笔记：不扣费。
	if err := svc.ensureContentFormGate(ctx, env.TenantID, "graphic", 1); err != nil {
		t.Fatalf("graphic save must not precheck shot: %v", err)
	}
	svc.chargeArticle(ctx, env.TenantID, 201, "graphic", "gen1")
	if got := env.UsageCount("huoke", billing.UnitShot); got != 0 {
		t.Fatalf("save must not deduct: shot usage rows = %d", got)
	}
	if got := env.Balance("huoke", billing.UnitShot); got != "2.00" {
		t.Fatalf("balance after save = %s, want 2.00", got)
	}

	// 2) 生成 2 张卡片图：按张扣 2。
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 2); err != nil {
		t.Fatalf("2-card gate should allow: %v", err)
	}
	svc.chargeGeneratedImages(ctx, env.TenantID, "graphic-cards", []string{"1.png", "2.png"})
	if got := env.Balance("huoke", billing.UnitShot); got != "0.00" {
		t.Fatalf("balance after 2 cards = %s, want 0.00", got)
	}
	if got := env.UsageCount("huoke", billing.UnitShot); got != 1 {
		t.Fatalf("card image usage rows = %d, want 1", got)
	}
	if got := env.TotalUsageAmount("huoke", billing.UnitShot); got != "-2.00" {
		t.Fatalf("card image usage total = %s, want -2.00", got)
	}

	// 3) 同一批图重复回调（同 Idempotency-Key）不重复扣。
	svc.chargeGeneratedImages(ctx, env.TenantID, "graphic-cards", []string{"1.png", "2.png"})
	if got := env.UsageCount("huoke", billing.UnitShot); got != 1 {
		t.Fatalf("repeat image callback wrote %d usage rows, want 1", got)
	}

	// 4) 保存/重复保存不改流水（不双扣）。
	svc.chargeArticle(ctx, env.TenantID, 201, "graphic", "gen1")
	svc.chargeArticle(ctx, env.TenantID, 202, "graphic", "gen1")
	if got := env.UsageCount("huoke", billing.UnitShot); got != 1 {
		t.Fatalf("save double-charged: usage rows = %d, want 1", got)
	}
	if got := env.Balance("huoke", billing.UnitShot); got != "0.00" {
		t.Fatalf("save changed balance: %s", got)
	}

	// 5) 余额 0 再生成卡片图：严格拒绝（与其它图片同规则）。
	if err := svc.ensureAsyncImageQuota(ctx, env.TenantID, 1); !errors.Is(err, ErrContentQuotaExhausted) {
		t.Fatalf("image gate at zero shot = %v, want ErrContentQuotaExhausted", err)
	}
}
