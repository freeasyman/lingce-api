package content

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/auth"
)

// 多图异步预检口径：按本次实际要生成的图位数（非空 prompts）检查 shot，
// 不再固定 1 张。空白 prompt 不产出图片，也不计入预检。
func TestAsyncImagePromptCount(t *testing.T) {
	cases := []struct {
		name    string
		prompts []string
		want    int
	}{
		{name: "five prompts", prompts: []string{"a", "b", "c", "d", "e"}, want: 5},
		{name: "blank prompts ignored", prompts: []string{"a", " ", "", "b"}, want: 2},
		{name: "all blank", prompts: []string{"", "  "}, want: 0},
		{name: "none", prompts: nil, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := asyncImagePromptCount(tc.prompts); got != tc.want {
				t.Fatalf("asyncImagePromptCount(%#v) = %d, want %d", tc.prompts, got, tc.want)
			}
		})
	}
}

// N 张：预检必须要求 shot N。
func TestEnsureAsyncImageQuotaRequiresImageCount(t *testing.T) {
	fake := newFakeContentBilling()
	service := newContentTestService(fake)

	if err := service.ensureAsyncImageQuota(context.Background(), 7, 5); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fake.gates) != 1 {
		t.Fatalf("quota checks = %d, want 1", len(fake.gates))
	}
	check := fake.gates[0]
	if check.TenantID != 7 || check.ActionCode != "content.image.generate" {
		t.Fatalf("unexpected gate target: %#v", check)
	}
	if len(check.Items) != 1 || check.Items[0].Unit != contentBillingUnitShot || check.Items[0].Amount != 5 {
		t.Fatalf("quota items = %#v, want shot:5", check.Items)
	}
	if fake.deductCount() != 0 {
		t.Fatalf("precheck must not deduct, got %d", fake.deductCount())
	}

	// 没有图要生成时不做无意义的 0 额预检。
	if err := service.ensureAsyncImageQuota(context.Background(), 7, 0); err != nil {
		t.Fatalf("zero images must not precheck: %v", err)
	}
	if len(fake.gates) != 1 {
		t.Fatalf("zero images added a quota check: %#v", fake.gates)
	}
}

// 余额 N-1 张时整单拒绝：返回 402 INSUFFICIENT_ENTITLEMENT，不开始生成、不扣量。
func TestEnsureAsyncImageQuotaRejectsWhenBalanceBelowImageCount(t *testing.T) {
	fake := newFakeContentBilling()
	fake.gateDecision = billing.GateDecision{
		State:  billing.GateRejected,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: contentBillingUnitShot, Current: 4, Required: 5, Shortfall: 1,
		},
	}
	service := newContentTestService(fake)

	err := service.ensureAsyncImageQuota(context.Background(), 7, 5)
	if !errors.Is(err, ErrContentQuotaExhausted) {
		t.Fatalf("expected ErrContentQuotaExhausted, got %v", err)
	}
	var insufficient *billing.InsufficientEntitlementError
	if !errors.As(err, &insufficient) || insufficient.Unit != contentBillingUnitShot ||
		insufficient.Current != 4 || insufficient.Required != 5 {
		t.Fatalf("quota error should carry current/required details, got %#v", err)
	}
	if fake.deductCount() != 0 {
		t.Fatalf("rejected request must not deduct, got %d", fake.deductCount())
	}
}

// 生图唯一出口扣量：每次生成成功（新调用）都扣 1 张 shot，
// 与图位/内容状态无关；请求头键用于系统重试去重，未传时每次唯一键。
func TestGenerateCardImageWithMetaChargesPerGeneration(t *testing.T) {
	fake := newFakeContentBilling()
	service := newContentTestService(fake)

	// 直接测唯一出口的扣量（生成本身走桩）
	for i := 0; i < 3; i++ {
		service.chargeGeneratedImages(context.Background(), 7, "", []string{"https://cdn.example.com/x.png"})
	}
	if got := fake.deductCount(); got != 3 {
		t.Fatalf("deduct attempts = %d, want 3", got)
	}

	// 同一请求头键重放（系统重试）不重复扣。
	key := imageGenerationIdempotencyKey("retry-1")
	service.chargeGeneratedImages(context.Background(), 7, "retry-1", []string{"https://cdn.example.com/y.png"})
	service.chargeGeneratedImages(context.Background(), 7, "retry-1", []string{"https://cdn.example.com/y.png"})
	if got := fake.chargedCount(key); got != 1 {
		t.Fatalf("header-key deduction = %d, want 1", got)
	}

	// 空交付不扣。
	before := fake.deductCount()
	service.chargeGeneratedImages(context.Background(), 7, "", nil)
	if fake.deductCount() != before {
		t.Fatalf("empty delivery must not deduct")
	}
}

func testStoryboardBody() string {
	return `{"chapters":[{"shots":[
		{"cast":"医生","visual":"问诊","action":"询问","dialogue":"哪里不舒服"},
		{"cast":"无人物","visual":"诊室全景"},
		{"cast":"患者","visual":"回答","action":"指腹部","dialogue":"肚子疼"},
		{"cast":"医生","visual":"记录","action":"书写","dialogue":"多久了"}
	]}]}`
}

// 分镜"缺失图位"口径：无人物镜头不占图位；已有图的图位跳过；指定镜号只生成 1 张。
func TestStoryboardPendingImageSlots(t *testing.T) {
	jobs, err := storyboardImageJobs(testStoryboardBody())
	if err != nil {
		t.Fatalf("parse storyboard jobs: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("image jobs = %d, want 3 (无人物不占位)", len(jobs))
	}
	if jobs[0].ImageIndex != 0 || jobs[0].ShotNo != 1 ||
		jobs[1].ImageIndex != 1 || jobs[1].ShotNo != 3 ||
		jobs[2].ImageIndex != 2 || jobs[2].ShotNo != 4 {
		t.Fatalf("unexpected job mapping: %#v", jobs)
	}

	// 图位 0 已有图，本次只生成 1、2 两张。
	images := []string{"https://img/0.png", ""}
	slots := storyboardPendingImageSlots(jobs, images, -1)
	if len(slots) != 2 || slots[0] != 1 || slots[1] != 2 {
		t.Fatalf("pending slots = %#v, want [1 2]", slots)
	}

	// 指定重生成图位 2：只要求 1 张。
	if slots := storyboardPendingImageSlots(jobs, images, 2); len(slots) != 1 || slots[0] != 2 {
		t.Fatalf("regenerate slots = %#v, want [2]", slots)
	}
	// 指定一个不存在的镜头：没有图要生成。
	if slots := storyboardPendingImageSlots(jobs, images, 9); len(slots) != 0 {
		t.Fatalf("unknown shot_index slots = %#v, want empty", slots)
	}
	// 全部已有图：没有缺失图位。
	if slots := storyboardPendingImageSlots(jobs, []string{"a", "b", "c"}, -1); len(slots) != 0 {
		t.Fatalf("complete images slots = %#v, want empty", slots)
	}
	// 稀疏数组短于图位数：缺的都要生成。
	if slots := storyboardPendingImageSlots(jobs, nil, -1); len(slots) != 3 {
		t.Fatalf("empty images slots = %#v, want 3", slots)
	}
}

// 分镜预检按缺失图位数 N 要求额度，余额 N-1 时整单拒绝。
func TestStoryboardAsyncQuotaUsesMissingSlotCount(t *testing.T) {
	jobs, err := storyboardImageJobs(testStoryboardBody())
	if err != nil {
		t.Fatal(err)
	}
	slots := storyboardPendingImageSlots(jobs, []string{"https://img/0.png"}, -1)
	if len(slots) != 2 {
		t.Fatalf("pending slots = %d, want 2", len(slots))
	}

	fake := newFakeContentBilling()
	fake.gateDecision = billing.GateDecision{
		State:  billing.GateRejected,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: contentBillingUnitShot, Current: 1, Required: 2, Shortfall: 1,
		},
	}
	service := newContentTestService(fake)
	err = service.ensureAsyncImageQuota(context.Background(), 7, len(slots))
	if !errors.Is(err, ErrContentQuotaExhausted) {
		t.Fatalf("expected ErrContentQuotaExhausted, got %v", err)
	}
	if len(fake.gates) != 1 || fake.gates[0].Items[0].Amount != 2 {
		t.Fatalf("quota checks = %#v, want shot:2", fake.gates)
	}
}

// 端到端（handler 层）：5 张的异步生图请求，余额只有 4 张时返回 402，
// 响应为统一客户口径，且不会启动后台生成。
func TestGenerateImagesAsyncReturns402WhenBalanceShort(t *testing.T) {
	fake := newFakeContentBilling()
	fake.gateDecision = billing.GateDecision{
		State:  billing.GateRejected,
		Reason: billing.GateReasonInsufficient,
		Insufficient: &billing.GateInsufficient{
			Unit: contentBillingUnitShot, Current: 4, Required: 5, Shortfall: 1,
		},
	}
	service := newContentTestService(fake)
	handler := NewHandler(service)
	mux := http.NewServeMux()
	handler.registerDraftRoutes(mux, router.RouteDeps{JWTSecret: "content-test-secret"})

	tenantID := int64(7)
	token, _, err := auth.GenerateToken("content-test-secret", 1, auth.UserTypeAdmin, &tenantID, 0, 1)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	body := `{"content_id":13,"prompts":["p1","p2","p3","p4","p5"]}`
	request := httptest.NewRequest(http.MethodPost, "/api/v1/content-items/actions/generate-images-async", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()

	mux.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want 402; body=%s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Code != billing.CodeInsufficientEntitlement {
		t.Fatalf("code = %q, want %q", payload.Code, billing.CodeInsufficientEntitlement)
	}
	if len(fake.gates) != 1 || fake.gates[0].Items[0].Amount != 5 {
		t.Fatalf("precheck must require 5 shots, got %#v", fake.gates)
	}
	if fake.deductCount() != 0 {
		t.Fatalf("rejected request must not deduct, got %d", fake.deductCount())
	}
}
