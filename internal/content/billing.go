package content

// 获客先锋（产品编码 huoke）的计费接入。
//
// 2027 口径（最终版 2026-12-14 创始人定版）：获客只按「产出」计费，三个单位：
//   - 文稿交付成功：按 form 分流 —— article → record（篇文章，保存即扣 1 篇）；
//     script/storyboard → video_script（条视频脚本，保存即扣 1 条）。
//     form → 单位的唯一映射在 billing.ContentFormBillingUnit（billing/gate_action.go）。
//   - 图类 form（xhs_note / moments / poster / graphic）文字白送（文案和图一体）：
//     保存/草稿不扣费，唯一扣点 = 图片生成成功按张扣 shot（含配图/海报图/卡片图/分镜图）。
//   - 需求洞察 / AI 回答诊断：白送（D11/C08/C09），查开通 + 有效期，不扣额度；
//     但必须确认获客产品当前仍在已购范围内（合同有效 + 有效额度行），
//     避免续费去掉 huoke 后历史开通仍触发 AI。模型成本由网关照常记账。
//
// 扣量一律发生在业务成功落库之后：ErrAlreadyDeducted 视为幂等成功，其他错误只告警、
// 不回滚业务（MVP 允许欠扣）。用户主动触发的生成入口在开始生成前过统一 gate；
// 计费未接入时放行。选题生成、预览、草稿保存、查看/下载、列表查询均不扣量。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/contract"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/google/uuid"
)

const (
	// contentBillingProductCode 是获客先锋的产品编码。
	contentBillingProductCode = "huoke"

	// gate 动作码（billing/gate_action.go 的登记项）。
	contentGateActionForm         = "content.form.generate"
	contentGateActionImage        = "content.image.generate"
	contentGateActionInsight      = "content.insight"
	contentGateActionAIVisibility = "content.ai_visibility"

	// 2027 只保留三个可写单位（round/prompt/hour 已退出获客计费）；
	// 文稿单位由 billing.ContentFormBillingUnit 解析，这里只保留生图出口用的 shot。
	contentBillingUnitShot = billing.UnitShot

	contentBillingReasonArticle = "获客先锋-文稿交付"
	contentBillingReasonImage   = "获客先锋-图片交付"
)

// ErrContentQuotaExhausted 表示预检发现获客先锋额度不足，生成入口据此拒绝开始生成。
// 文案与错误码统一由 billing.GateRejection 提供（客户口径）。
var ErrContentQuotaExhausted = errors.New(billing.MessageInsufficientEntitlement)

// contentQuotaExhaustedError 是闸门拒绝的具体错误，携带缺口明细；同时满足
// errors.Is(err, ErrContentQuotaExhausted) 与 errors.As(err, *billing.InsufficientEntitlementError)，
// 便于入口区分"额度不足"与计费自身故障。
type contentQuotaExhaustedError struct {
	insufficient *billing.InsufficientEntitlementError
}

func (e *contentQuotaExhaustedError) Error() string {
	if e == nil || e.insufficient == nil {
		return ErrContentQuotaExhausted.Error()
	}
	return fmt.Sprintf("%s（%s 额度不足：当前 %.2f，本次需要 %.2f）",
		ErrContentQuotaExhausted.Error(), e.insufficient.Unit, e.insufficient.Current, e.insufficient.Required)
}

func (e *contentQuotaExhaustedError) Unwrap() []error {
	if e == nil || e.insufficient == nil {
		return []error{ErrContentQuotaExhausted}
	}
	return []error{ErrContentQuotaExhausted, e.insufficient}
}

// billingService 是本模块依赖的最小计费能力，*billing.Service 天然实现；
// 单元测试注入 fake，避免依赖真实数据库与计费事务。
type billingService interface {
	Deduct(ctx context.Context, input billing.DeductInput) (*billing.DeductResult, error)
	CheckGate(ctx context.Context, req billing.GateRequest) (billing.GateDecision, error)
}

// UseBilling 给获客先锋接入计费：服务层持有计费能力，Handler 只负责把预检拒绝
// 映射成 HTTP 响应。nil 表示不接计费（旧部署/测试）。
func (s *Service) UseBilling(svc *billing.Service) {
	if s == nil {
		return
	}
	s.billing = wrapBillingService(svc)
}

// wrapBillingService 避免 nil 指针被包成非空接口（typed-nil 陷阱）。
func wrapBillingService(svc *billing.Service) billingService {
	if svc == nil {
		return nil
	}
	return svc
}

// contentGateError 把 gate 决策翻译成产品侧错误：额度不足带缺口明细，
// 未开通/暂停/到期直接返回计费层 sentinel（HTTP 层用 GateRejection 统一映射）。
func contentGateError(decision billing.GateDecision, err error) error {
	if err != nil {
		// 入参错误（动作未登记/form 不支持）是调用方 bug，不能 fail-open。
		slog.Error("content gate request is invalid", "action", decision.ActionCode, "error", err)
		return err
	}
	if decision.Allow {
		return nil
	}
	// 防御：REJECTED 必须带可识别的 reason；没有就按计费故障 fail-closed，
	// 不能因为返回 nil 被产品端当成放行。
	if decision.Err() == nil {
		slog.Error("billing gate rejected without a reason", "state", decision.State)
		return fmt.Errorf("billing gate rejected without a reason: state=%s", decision.State)
	}
	gate, ok := billing.GateRejection(decision.Err())
	if !ok {
		return decision.Err()
	}
	if decision.Reason == billing.GateReasonInsufficient {
		if gate.Insufficient != nil {
			return &contentQuotaExhaustedError{insufficient: gate.Insufficient}
		}
		return fmt.Errorf("%w: %w", ErrContentQuotaExhausted, billing.ErrInsufficientEntitlement)
	}
	return decision.Err()
}

// ensureContentFormGate 是「按 form 生成文稿」的交付前 gate：单位由 form 决定，
// 数量是本入口本次要交付的文稿数（通常 1）。
//
// 额度不足返回 ErrContentQuotaExhausted；未开通/暂停/到期按统一客户口径阻断；
// 计费未接入时放行。form 未登记时返回错误（防止「生成口播稿扣了篇文章」）。
// 图类 form（xhs_note/moments/poster/graphic）保存不收费，跳过 gate：文字白送，
// 唯一扣点是图片生成成功按张扣 shot（余额在生图时才校验）。
func (s *Service) ensureContentFormGate(ctx context.Context, tenantID int64, form string, amount float64) error {
	if s == nil || s.billing == nil {
		return nil
	}
	form = normalizeFormCode(form)
	if contentImageForm(form) {
		return nil
	}
	unit, ok := billing.ContentFormBillingUnit(form)
	if !ok {
		return fmt.Errorf("内容形式 %q 未登记计费单位：请在 billing/gate_action.go 的 form 映射里登记", form)
	}
	decision, err := s.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: contentGateActionForm,
		Form:       form,
		Items:      []billing.DeductItem{{Unit: unit, Amount: amount}},
	})
	if mapped := contentGateError(decision, err); mapped != nil {
		slog.Warn("content form gate rejected",
			"tenant_id", tenantID, "form", form, "unit", unit, "amount", amount, "error", mapped)
		return mapped
	}
	return nil
}

// contentImageDeliveryForms 是「只按图扣」的图类 form（最终口径 2026-12-14）：
// 小红书笔记 / 朋友圈 / 海报 / 图文笔记。它们的文字白送（文案和图一体），
// 保存/草稿不扣 record，唯一扣点 = 图片生成成功时按张扣 shot。
var contentImageDeliveryForms = map[string]bool{
	"graphic":  true,
	"xhs_note": true,
	"moments":  true,
	"poster":   true,
}

// contentImageForm 判断一次交付是否属于「只按图扣」的图类 form（保存/草稿本身不收费）。
func contentImageForm(form string) bool {
	trimmed := strings.TrimSpace(form)
	return trimmed != "" && contentImageDeliveryForms[normalizeFormCode(trimmed)]
}

// ensureAsyncImageQuota 是"一次请求生成 N 张图"的异步生图入口的交付前 gate：
// 按本次实际要生成的图位数检查 shot 额度，不再固定按 1 张放行。
// N<=0 表示没有图要生成，不做预检。
//
// 与扣量口径保持一致：预检按 N 张拦截，后台生成成功后仍按"每个成功图位扣 1 张"
// 逐张扣量，生成失败/空交付的图位不扣。图文笔记的卡片图也走这里（生成成功即扣），
// 与文章配图/海报/分镜图完全同规则。余额不足整单拒绝（402），避免只生成一半。
func (s *Service) ensureAsyncImageQuota(ctx context.Context, tenantID int64, imageCount int) error {
	if s == nil || s.billing == nil || imageCount <= 0 {
		return nil
	}
	decision, err := s.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: contentGateActionImage,
		Items:      []billing.DeductItem{{Unit: contentBillingUnitShot, Amount: float64(imageCount)}},
	})
	if mapped := contentGateError(decision, err); mapped != nil {
		slog.Warn("content image gate rejected",
			"tenant_id", tenantID, "image_count", imageCount, "error", mapped)
		return mapped
	}
	return nil
}

// ensureContentProductActive 校验获客产品当前是否真的已购买：
//
//	gate 的「白送动作」只区分「曾开通 + 合同有效」，续费时去掉 huoke 后，
//	历史额度行仍让 OpenedEver=true，洞察/AI 诊断就会继续跑并烧模型成本。
//	这里按 contract.ProductActive 再确认一次：当前覆盖合同必须开通 huoke，
//	且存在仍在有效期内的额度行（不看余额，白送动作不消耗额度）。
//
// 查询自身报错时 fail-open 并告警，避免计费故障拖垮内容生成；
// 未开通/已到期是确定性结论，不能 fail-open。
func (s *Service) ensureContentProductActive(ctx context.Context, tenantID int64) error {
	if s == nil {
		return nil
	}
	check := s.productActive
	if check == nil {
		if s.store == nil || s.store.pool == nil {
			return nil
		}
		check = func(ctx context.Context, tenantID int64, productCode string) (bool, error) {
			return contract.ProductActive(ctx, s.store.pool, tenantID, productCode, time.Now())
		}
	}
	ok, err := check(ctx, tenantID, contentBillingProductCode)
	if err != nil {
		slog.Warn("content product active check failed, allowing free action",
			"tenant_id", tenantID, "product_code", contentBillingProductCode, "error", err)
		return nil
	}
	if !ok {
		return fmt.Errorf("%w: 获客先锋（%s）当前未开通或已到期", billing.ErrProductNotOpened, contentBillingProductCode)
	}
	return nil
}

// ensureFreeContentAction 是白送动作（洞察 / AI 回答诊断）的交付前 gate：
// items=[]，只查开通 + 有效期，不查也不扣额度（D11/C08/C09）；但必须确认
// 获客产品当前仍在已购范围内（否则历史开通会让未购产品的洞察继续跑）。
func (s *Service) ensureFreeContentAction(ctx context.Context, tenantID int64, actionCode string) error {
	if s == nil || s.billing == nil {
		return nil
	}
	decision, err := s.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: actionCode,
	})
	if mapped := contentGateError(decision, err); mapped != nil {
		slog.Warn("content free action gate rejected", "tenant_id", tenantID, "action", actionCode, "error", mapped)
		return mapped
	}
	if err := s.ensureContentProductActive(ctx, tenantID); err != nil {
		slog.Warn("content free action rejected: product not active", "tenant_id", tenantID, "action", actionCode, "error", err)
		return err
	}
	return nil
}

// articleDeductionInput 组装文稿交付的扣量请求：单位由 form 决定（record 或
// video_script），数量 1；幂等键按「每次生成」计：
// content:article:<articleID>:<genKey>:deliver —— 同一 genKey 重放不重复扣，
// 重新生成必须再扣（2026-12-14 口径）；单位切换只改 Unit，键的语义部分不变。
// 图类 form（xhs_note/moments/poster/graphic）保存不扣费，返回 ok=false。
func articleDeductionInput(tenantID, articleID int64, form, genKey string) (billing.DeductInput, bool) {
	if articleID <= 0 {
		return billing.DeductInput{}, false
	}
	form = normalizeFormCode(form)
	if contentImageForm(form) {
		return billing.DeductInput{}, false
	}
	unit, ok := billing.ContentFormBillingUnit(form)
	if !ok {
		return billing.DeductInput{}, false
	}
	return billing.DeductInput{
		TenantID:    tenantID,
		ProductCode: contentBillingProductCode,
		Items:       []billing.DeductItem{{Unit: unit, Amount: 1}},
		// 幂等键按"这次生成"而不是"这条内容"：同一篇重新生成必须再扣一次
		IdempotencyKey: fmt.Sprintf("content:article:%d:%s:deliver", articleID, genKey),
		Reason:         contentBillingReasonArticle,
	}, true
}

// chargeArticle 在文稿保存成功（content_items 落库）后按 form 对应的单位扣 1：
// article → record 1；script/storyboard → video_script 1；
// 图类 form（xhs_note/moments/poster/graphic）保存不扣费（唯一扣点 = 生图按张扣 shot）。
func (s *Service) chargeArticle(ctx context.Context, tenantID, articleID int64, form, genKey string) {
	if s == nil || s.billing == nil {
		return
	}
	if contentImageForm(normalizeFormCode(form)) {
		return
	}
	input, ok := articleDeductionInput(tenantID, articleID, form, genKey)
	if !ok {
		slog.Error("content article deduction skipped: unknown form",
			"tenant_id", tenantID, "article_id", articleID, "form", normalizeFormCode(form))
		return
	}
	deductOrWarn(ctx, s.billing, input)
}

// normalizeCardImageCount 把同步生图接口的 n 收敛到 1~4，未传时默认 3 张。
// 预检与实际调用必须用同一口径，避免按 0 预检却真实生成 3 张。
func normalizeCardImageCount(n int) int {
	if n <= 0 {
		return 3
	}
	if n > 4 {
		return 4
	}
	return n
}

// chargeGeneratedImages 在生图唯一出口（GenerateCardImageWithMeta）成功产出图片后扣 shot。
// 语义：只要生成了图（上游模型已经产生了成本），就向客户计费，与内容状态/图位/URL 无关；
// 图文笔记的卡片图也在这里按张扣，没有「扣在保存上」的例外。
// 幂等键：调用方传入的请求头键（同步接口的 Idempotency-Key，用于系统重试去重），
// 未传或非法时退化为每次调用一个唯一键（宁可每次生成都计费，不能漏扣）。
func (s *Service) chargeGeneratedImages(ctx context.Context, tenantID int64, key string, urls []string) {
	if s == nil || s.billing == nil || len(urls) == 0 {
		return
	}
	input := billing.DeductInput{
		TenantID:       tenantID,
		ProductCode:    contentBillingProductCode,
		Items:          []billing.DeductItem{{Unit: contentBillingUnitShot, Amount: float64(len(urls))}},
		IdempotencyKey: imageGenerationIdempotencyKey(key),
		Reason:         contentBillingReasonImage,
	}
	deductOrWarn(ctx, s.billing, input)
}

// imageGenerationIdempotencyKey 把请求头规范化成 <module>:<object>:<action> 格式；
// 缺失/非法/超长时退回唯一键。与同步接口历史上 cardImageIdempotencyKey 语义一致。
func imageGenerationIdempotencyKey(header string) string {
	header = strings.TrimSpace(header)
	if header != "" {
		candidate := "content:card-image:" + header
		if len(candidate) <= 128 && !strings.ContainsAny(candidate, " \t\r\n") && !strings.Contains(candidate, "::") && !strings.HasSuffix(candidate, ":") {
			return candidate
		}
	}
	return "content:image:" + uuid.NewString()
}

// deductOrWarn 调用计费扣量：ErrAlreadyDeducted 视为幂等成功，其余错误只告警。
func deductOrWarn(ctx context.Context, svc billingService, input billing.DeductInput) {
	if svc == nil {
		return
	}
	if _, err := svc.Deduct(ctx, input); err != nil && !errors.Is(err, billing.ErrAlreadyDeducted) {
		slog.Warn("content deduction failed, business result kept",
			"tenant_id", input.TenantID,
			"product_code", input.ProductCode,
			"idempotency_key", input.IdempotencyKey,
			"error", err)
	}
}

// writeContentQuotaExhausted 返回额度不足：402 Payment Required +
// INSUFFICIENT_ENTITLEMENT，details 带产品与缺口明细。
func writeContentQuotaExhausted(w http.ResponseWriter, cause error) {
	details := map[string]any{"product_code": contentBillingProductCode}
	gate, ok := billing.GateRejection(cause)
	if !ok {
		gate = &billing.CustomerGate{
			Status:  http.StatusPaymentRequired,
			Code:    billing.CodeInsufficientEntitlement,
			Message: billing.MessageInsufficientEntitlement,
		}
	}
	if gate.Insufficient != nil {
		details["unit"] = gate.Insufficient.Unit
		details["current"] = gate.Insufficient.Current
		details["required"] = gate.Insufficient.Required
		details["shortfall"] = gate.Insufficient.Shortfall
	}
	slog.Warn("content generation rejected: quota gate", "code", gate.Code, "error", cause)
	httputil.WriteError(w, gate.Status, gate.Code, gate.Message, details)
}
