package complianceguard

// 合规卫士（产品编码 hegui）的计费接入。
//
// 唯一交付点：一次沟通合规检查完成并落库（run 置 completed + 发现写入
// compliance_findings）之后，扣 person 1 人次（一次检查 run）。
//
// 扣量在 completeCommunicationRun 的事务提交成功之后执行：ErrAlreadyDeducted
// 视为幂等成功，其他错误只告警、不回滚已经落库的检查结果（MVP 允许欠扣）。
// 用户主动触发的"开始检查"入口在真正调用模型之前过统一 gate（compliance.check，
// 校验开通 + 有效期 + 额度）；额度不足返回 402，计费未接入时放行。
// 列表、详情、状态轮询、报告导出、员工改字均不扣量。

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

const (
	// complianceBillingProductCode 是合规卫士的产品编码。
	complianceBillingProductCode = "hegui"
	// complianceGateAction 是 gate 映射表里的动作码（一次合规检查 = 1 人次）。
	complianceGateAction = "compliance.check"
	// complianceBillingReason 是写进额度流水的原因，便于运营对账。
	complianceBillingReason = "合规卫士-沟通合规检查"
)

// ErrComplianceQuotaExhausted 表示预检发现合规卫士额度不足，检查入口据此拒绝开始检查。
// 文案与错误码统一由 billing.GateRejection 提供（客户口径）。
var ErrComplianceQuotaExhausted = errors.New(billing.MessageInsufficientEntitlement)

// complianceQuotaExhaustedError 是闸门拒绝的具体错误，携带缺口明细；同时满足
// errors.Is(err, ErrComplianceQuotaExhausted) 与 errors.As(err, *billing.InsufficientEntitlementError)，
// 便于入口区分"额度不足"与计费自身故障。
type complianceQuotaExhaustedError struct {
	insufficient *billing.InsufficientEntitlementError
}

func (e *complianceQuotaExhaustedError) Error() string {
	if e == nil || e.insufficient == nil {
		return fmt.Errorf("%w: %w", ErrComplianceQuotaExhausted, billing.ErrInsufficientEntitlement).Error()
	}
	return fmt.Sprintf("%s（%s 额度不足：当前 %.2f，本次需要 %.2f）",
		ErrComplianceQuotaExhausted.Error(), e.insufficient.Unit, e.insufficient.Current, e.insufficient.Required)
}

func (e *complianceQuotaExhaustedError) Unwrap() []error {
	if e == nil || e.insufficient == nil {
		return []error{ErrComplianceQuotaExhausted}
	}
	return []error{ErrComplianceQuotaExhausted, e.insufficient}
}

// billingService 是本模块依赖的最小计费能力，*billing.Service 天然实现；
// 单元测试注入 fake，避免依赖真实数据库与计费事务。
type billingService interface {
	Deduct(ctx context.Context, input billing.DeductInput) (*billing.DeductResult, error)
	CheckGate(ctx context.Context, req billing.GateRequest) (billing.GateDecision, error)
}

// UseBilling 给合规卫士模块接入计费：下游统一由 Service 持有计费能力，
// Handler 只负责把预检拒绝映射成 HTTP 响应。nil 表示不接计费（旧部署/测试）。
func (m *Module) UseBilling(svc *billing.Service) {
	if m == nil || m.handler == nil || m.handler.service == nil {
		return
	}
	m.handler.service.UseBilling(svc)
}

// UseBilling 把 *billing.Service 收敛成窄接口注入 Service。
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

// communicationCheckDeductionInput 组装沟通合规检查的扣量请求：person 1 人次，
// 幂等键固定为 compliance:run:<runID>:check（切单位不改键）。
// runID 缺失时返回 ok=false，调用方跳过整笔扣量。
func communicationCheckDeductionInput(tenantID int64, runID string) (billing.DeductInput, bool) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return billing.DeductInput{}, false
	}
	return billing.DeductInput{
		TenantID:       tenantID,
		ProductCode:    complianceBillingProductCode,
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: fmt.Sprintf("compliance:run:%s:check", runID),
		Reason:         complianceBillingReason,
	}, true
}

// ensureCommunicationQuota 是"开始检查"入口的交付前 gate：动作 compliance.check，
// 一次动作 = 1 人次。
//
// 额度不足返回 ErrComplianceQuotaExhausted（入口拒绝开始检查）；未开通/暂停/到期
// 返回计费层错误，由 writeComplianceQuotaExhausted 映射成统一客户口径；计费未接入
// 时放行。入参错误（动作未登记等）是调用方 bug，直接返回错误而不是 fail-open。
func (s *Service) ensureCommunicationQuota(ctx context.Context, tenantID int64) error {
	if s == nil || s.billing == nil {
		return nil
	}
	decision, err := s.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: complianceGateAction,
	})
	if err != nil {
		slog.Error("compliance gate request is invalid", "tenant_id", tenantID, "action", complianceGateAction, "error", err)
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
			return &complianceQuotaExhaustedError{insufficient: gate.Insufficient}
		}
		return fmt.Errorf("%w: %w", ErrComplianceQuotaExhausted, billing.ErrInsufficientEntitlement)
	}
	// 未开通 / 暂停 / 到期：不能 fail-open，按统一客户口径阻断本次检查。
	return decision.Err()
}

// releaseCommunicationRunClaim 在预检拒绝时撤销刚抢占的 processing 记录，
// 避免额度补足后重试仍命中一条永远 running 的旧记录。
// 只删除 status='processing' 且尚未产生发现的 run，不影响并发完成的结果。
func (s *Service) releaseCommunicationRunClaim(ctx context.Context, runID, executionKey string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		DELETE FROM compliance_check_runs
		WHERE id::text = $1 AND execution_key = $2 AND status = 'processing'
	`, strings.TrimSpace(runID), strings.TrimSpace(executionKey))
	if err != nil {
		return fmt.Errorf("release communication run claim: %w", err)
	}
	return nil
}

// chargeCommunicationCheck 在沟通合规检查成功落库（事务已提交）后扣 person 1 人次。
//
// 扣量失败只告警，不回滚已经完成的检查结果。
func (s *Service) chargeCommunicationCheck(ctx context.Context, tenantID int64, runID string) {
	if s == nil || s.billing == nil {
		return
	}
	input, ok := communicationCheckDeductionInput(tenantID, runID)
	if !ok {
		return
	}
	deductOrWarn(ctx, s.billing, input)
}

// deductOrWarn 调用计费扣量：ErrAlreadyDeducted 视为幂等成功，其余错误只告警。
func deductOrWarn(ctx context.Context, svc billingService, input billing.DeductInput) {
	if svc == nil {
		return
	}
	if _, err := svc.Deduct(ctx, input); err != nil && !errors.Is(err, billing.ErrAlreadyDeducted) {
		slog.Warn("compliance deduction failed, business result kept",
			"tenant_id", input.TenantID,
			"product_code", input.ProductCode,
			"idempotency_key", input.IdempotencyKey,
			"error", err)
	}
}

// writeComplianceQuotaExhausted 用本模块既有的错误响应格式返回额度不足：
// 402 Payment Required + INSUFFICIENT_ENTITLEMENT，details 带产品与缺口明细。
func writeComplianceQuotaExhausted(w http.ResponseWriter, cause error) {
	details := map[string]any{"product_code": complianceBillingProductCode}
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
	slog.Warn("compliance check rejected: quota gate", "code", gate.Code, "error", cause)
	httputil.WriteError(w, gate.Status, gate.Code, gate.Message, details)
}
