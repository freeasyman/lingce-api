package dealexpert

// 赢客专家（产品编码 yingke）的计费接入。
//
// 唯一交付点：一次接待记录分析成功落库（consultation_analyses.status='analyzed'）
// 之后，扣 person 1 人次（一次成交分析）。
//
// 该产品由 worker 异步触发、没有用户点击入口，因此在调用模型之前做一次只读
// gate（动作 deal.analysis）：gate 校验「开通 + 有效期 + 额度」，拒绝时不调模型、
// 不扣量，把分析记录置为 failed 并写明原因；计费未接入时放行。
//
// 扣量一律发生在业务成功落库之后：ErrAlreadyDeducted 视为幂等成功，其他错误
// 只告警、不回滚已经落库的分析结果（MVP 允许欠扣）。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

const (
	// dealExpertBillingProductCode 是赢客专家的产品编码。
	dealExpertBillingProductCode = "yingke"
	// dealExpertGateAction 是 gate 映射表里的动作码（一次成交分析 = 1 人次）。
	dealExpertGateAction = "deal.analysis"
	// dealExpertBillingReason 是写进额度流水的原因，便于运营对账。
	dealExpertBillingReason = "赢客专家-成交分析"
)

// ErrDealExpertQuotaExhausted 表示预检发现赢客专家额度不足，异步分析据此终止本次 run。
// 文案与错误码统一由 billing.GateRejection 提供（客户口径）。
var ErrDealExpertQuotaExhausted = errors.New(billing.MessageInsufficientEntitlement)

// dealExpertQuotaExhaustedError 是软闸门拒绝的具体错误，携带缺口明细；同时满足
// errors.Is(err, ErrDealExpertQuotaExhausted) 与 errors.As(err, *billing.InsufficientEntitlementError)，
// 便于调用方区分"额度不足"与计费自身故障。
type dealExpertQuotaExhaustedError struct {
	insufficient *billing.InsufficientEntitlementError
}

func (e *dealExpertQuotaExhaustedError) Error() string {
	if e == nil || e.insufficient == nil {
		return fmt.Errorf("%w: %w", ErrDealExpertQuotaExhausted, billing.ErrInsufficientEntitlement).Error()
	}
	return fmt.Sprintf("%s（%s 额度不足：当前 %.2f，本次需要 %.2f）",
		ErrDealExpertQuotaExhausted.Error(), e.insufficient.Unit, e.insufficient.Current, e.insufficient.Required)
}

func (e *dealExpertQuotaExhaustedError) Unwrap() []error {
	if e == nil || e.insufficient == nil {
		return []error{ErrDealExpertQuotaExhausted}
	}
	return []error{ErrDealExpertQuotaExhausted, e.insufficient}
}

// billingService 是本模块依赖的最小计费能力，*billing.Service 天然实现；
// 单元测试注入 fake，避免依赖真实数据库与计费事务。
type billingService interface {
	Deduct(ctx context.Context, input billing.DeductInput) (*billing.DeductResult, error)
	CheckGate(ctx context.Context, req billing.GateRequest) (billing.GateDecision, error)
}

// UseBilling 给赢客专家的接待记录分析生成器接入计费。赢客专家没有独立 Module，
// ConsultationAnalysisGenerator 同时持有"调模型前预检"与"落库后扣量"两个点，
// 因此由它直接持有计费能力。nil 表示不接计费（旧部署/测试）。
func (g *ConsultationAnalysisGenerator) UseBilling(svc *billing.Service) {
	if g == nil {
		return
	}
	g.billing = wrapBillingService(svc)
}

// wrapBillingService 避免 nil 指针被包成非空接口（typed-nil 陷阱）。
func wrapBillingService(svc *billing.Service) billingService {
	if svc == nil {
		return nil
	}
	return svc
}

// analysisDeductionInput 组装成交分析的扣量请求：person 1 人次，
// 幂等键固定为 deal:recording:<recordingID>:analysis（切单位不改键）。
// recordingID 缺失时返回 ok=false，调用方跳过整笔扣量。
func analysisDeductionInput(tenantID, recordingID int64) (billing.DeductInput, bool) {
	if recordingID <= 0 {
		return billing.DeductInput{}, false
	}
	return billing.DeductInput{
		TenantID:       tenantID,
		ProductCode:    dealExpertBillingProductCode,
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: fmt.Sprintf("deal:recording:%d:analysis", recordingID),
		Reason:         dealExpertBillingReason,
	}, true
}

// ensureAnalysisQuota 是异步分析调模型前的只读 gate：动作 deal.analysis，
// 一次动作 = 1 人次。
//
// 额度不足返回 ErrDealExpertQuotaExhausted（调用方不调模型、不扣量，并把分析记录
// 置为 failed）；未开通/暂停/到期返回计费层错误；计费未接入时放行。入参错误
// （动作未登记等）是调用方 bug，直接返回错误而不是 fail-open。
func (g *ConsultationAnalysisGenerator) ensureAnalysisQuota(ctx context.Context, tenantID int64) error {
	if g == nil || g.billing == nil {
		return nil
	}
	decision, err := g.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: dealExpertGateAction,
	})
	if err != nil {
		slog.Error("deal expert gate request is invalid", "tenant_id", tenantID, "action", dealExpertGateAction, "error", err)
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
			return &dealExpertQuotaExhaustedError{insufficient: gate.Insufficient}
		}
		return fmt.Errorf("%w: %w", ErrDealExpertQuotaExhausted, billing.ErrInsufficientEntitlement)
	}
	// 未开通 / 暂停 / 到期：不能 fail-open，按统一客户口径阻断本次分析。
	return decision.Err()
}

// callLLMWithQuotaGate 在调用模型之前先过 gate：拒绝时直接返回错误，
// call 不会被调用，因此不会产生模型成本，也不会进入扣量路径。
// 抽象出 call 既是生产上的最小改动，也让单测能直接验证"闸门拒绝时不调模型"。
func (g *ConsultationAnalysisGenerator) callLLMWithQuotaGate(
	ctx context.Context,
	tenantID, recordingID int64,
	call func() (*llmgateway.TextInferenceResponse, error),
) (*llmgateway.TextInferenceResponse, error) {
	if err := g.ensureAnalysisQuota(ctx, tenantID); err != nil {
		slog.Warn("deal expert analysis rejected: quota gate",
			"tenant_id", tenantID, "recording_id", recordingID, "error", err)
		return nil, err
	}
	if call == nil {
		return nil, fmt.Errorf("llm call is not configured")
	}
	return call()
}

// chargeAnalysis 在成交分析成功落库（status='analyzed'）后扣 person 1 人次。
//
// 扣量失败只告警，不回滚已经落库的分析结果。
func (g *ConsultationAnalysisGenerator) chargeAnalysis(ctx context.Context, tenantID, recordingID int64) {
	if g == nil || g.billing == nil {
		return
	}
	input, ok := analysisDeductionInput(tenantID, recordingID)
	if !ok {
		return
	}
	deductOrWarn(ctx, g.billing, input)
}

// deductOrWarn 调用计费扣量：ErrAlreadyDeducted 视为幂等成功，其余错误只告警。
func deductOrWarn(ctx context.Context, svc billingService, input billing.DeductInput) {
	if svc == nil {
		return
	}
	if _, err := svc.Deduct(ctx, input); err != nil && !errors.Is(err, billing.ErrAlreadyDeducted) {
		slog.Warn("deal expert deduction failed, business result kept",
			"tenant_id", input.TenantID,
			"product_code", input.ProductCode,
			"idempotency_key", input.IdempotencyKey,
			"error", err)
	}
}
