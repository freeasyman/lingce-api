package emrrecord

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

// 听写病历（产品编码 tingxie）的扣量规则：
//
//   - 病历草稿生成成功：person 1（人次接诊，含病历 + 质控）
//   - 质控（提交时的完整质控）并入人次接诊，不单独计费（C03：round 已退休）
//   - 手动保存（save 级质控）、自动保存（working-draft）、复用已有质控报告、
//     医生改字/查看/下载：不扣
//
// 扣量一律发生在业务成功之后；幂等重复（ErrAlreadyDeducted / 同一幂等键已扣）
// 视为成功，其他失败只记告警日志、不回滚业务（MVP 允许欠扣），由交付前 gate
// 拦住下一次交付。
const (
	billingProductCode = "tingxie"
	// billingGateActionVisit 是 gate 映射表里的动作码：一次草稿生成 = 1 人次接诊。
	billingGateActionVisit = "emr.visit"

	billingReasonDraft = "听写病历-人次接诊"
)

// ErrEMRQuotaExhausted 表示预检发现听写病历额度不足，生成入口据此拒绝开始生成。
// 文案与错误码统一由 billing.GateRejection 提供（客户口径）。
var ErrEMRQuotaExhausted = errors.New(billing.MessageInsufficientEntitlement)

// quotaExhaustedError 是闸门拒绝的具体错误，携带缺口明细；同时满足
// errors.Is(err, ErrEMRQuotaExhausted) 与 errors.As(err, *billing.InsufficientEntitlementError)，
// 便于入口区分"额度不足"与计费自身故障。
type quotaExhaustedError struct {
	insufficient *billing.InsufficientEntitlementError
}

func (e *quotaExhaustedError) Error() string {
	if e == nil || e.insufficient == nil {
		return ErrEMRQuotaExhausted.Error()
	}
	return fmt.Sprintf("%s（%s 额度不足：当前 %.2f，本次需要 %.2f）",
		ErrEMRQuotaExhausted.Error(), e.insufficient.Unit, e.insufficient.Current, e.insufficient.Required)
}

func (e *quotaExhaustedError) Unwrap() []error {
	if e == nil || e.insufficient == nil {
		return []error{ErrEMRQuotaExhausted}
	}
	return []error{ErrEMRQuotaExhausted, e.insufficient}
}

// billingService 是本模块依赖的最小计费能力，*billing.Service 天然实现；
// 单元测试注入 fake，避免依赖真实数据库与计费事务。
type billingService interface {
	Deduct(ctx context.Context, input billing.DeductInput) (*billing.DeductResult, error)
	CheckGate(ctx context.Context, req billing.GateRequest) (billing.GateDecision, error)
	// IsDeducted 只读查询某幂等键是否已经扣过：同一份病历重复生成时跳过预检。
	IsDeducted(ctx context.Context, tenantID int64, idempotencyKey string) (bool, error)
}

// UseBilling 给完成病历（提交）接入计费扣量。
//
// emrrecord 没有独立的 Module 类型，Service 与 InternalHandler 各自装配，
// 因此这里提供同名的模块级注入入口；nil 表示不接计费（旧部署/测试）。
func (s *Service) UseBilling(svc *billing.Service) {
	if s == nil {
		return
	}
	s.billing = wrapBillingService(svc)
}

// UseBilling 给病历草稿生成入口接入额度预检与草稿扣量。
func (h *InternalHandler) UseBilling(svc *billing.Service) {
	if h == nil {
		return
	}
	h.billing = wrapBillingService(svc)
}

// wrapBillingService 把 *billing.Service 收敛成窄接口，并避免 nil 指针被包成非空接口。
func wrapBillingService(svc *billing.Service) billingService {
	if svc == nil {
		return nil
	}
	return svc
}

// draftIdempotencyKey 是病历草稿生成的固定幂等键：同一份病历无论走正式生成
// 还是实验增量，都只扣一次。
func draftIdempotencyKey(recordID string) string {
	return fmt.Sprintf("emr:record:%s:draft", strings.TrimSpace(recordID))
}

// draftDeductionInput 组装草稿生成的扣量请求：person 1 人次接诊，
// 幂等键固定为 emr:record:<recordID>:draft（同一病历重复生成不会被扣两次）。
func draftDeductionInput(tenantID int64, recordID string) billing.DeductInput {
	return billing.DeductInput{
		TenantID:       tenantID,
		ProductCode:    billingProductCode,
		Items:          []billing.DeductItem{{Unit: billing.UnitPerson, Amount: 1}},
		IdempotencyKey: draftIdempotencyKey(recordID),
		Reason:         billingReasonDraft,
	}
}

// ensureDraftQuota 是病历草稿生成的交付前 gate：动作 emr.visit（1 人次接诊），
// gate 校验「开通 + 有效期 + 额度」。
//
// 拒绝返回 ErrEMRQuotaExhausted（HTTP 层映射为 402，不开始生成）；计费层未接入
// 时放行。入参错误（动作未登记等）是调用方 bug，直接返回错误而不是 fail-open；
// 计费系统自身异常由 gate 折成 UNKNOWN（fail-open + 审计）。
func (h *InternalHandler) ensureDraftQuota(ctx context.Context, tenantID int64) error {
	if h == nil || h.billing == nil {
		return nil
	}
	decision, err := h.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: billingGateActionVisit,
	})
	if err != nil {
		slog.Error("emr draft gate request is invalid", "tenant_id", tenantID, "action", billingGateActionVisit, "error", err)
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
	// 额度不足沿用带缺口明细的类型；暂停/到期/未开通直接返回计费层错误，
	// 由 writeQuotaExhausted 映射成统一的客户口径。
	if gate.Insufficient != nil {
		return &quotaExhaustedError{insufficient: gate.Insufficient}
	}
	if decision.Reason == billing.GateReasonInsufficient {
		return ErrEMRQuotaExhausted
	}
	return decision.Err()
}

// draftAlreadyDeducted 只读查询该病历的草稿扣量幂等键是否已经落账。
//
// 查询失败时返回 false，交回原有预检流程（gate 自身对计费故障 fail-open），
// 不能因为只读查询故障直接放行或阻断病历生成。
func (h *InternalHandler) draftAlreadyDeducted(ctx context.Context, tenantID int64, recordID string) bool {
	if h == nil || h.billing == nil || strings.TrimSpace(recordID) == "" {
		return false
	}
	key := draftIdempotencyKey(recordID)
	deducted, err := h.billing.IsDeducted(ctx, tenantID, key)
	if err != nil {
		slog.Warn("emr draft idempotency lookup failed, falling back to quota precheck",
			"tenant_id", tenantID, "record_id", recordID, "idempotency_key", key, "error", err)
		return false
	}
	return deducted
}

// ensureDraftQuotaForRecord 是已知病历 id 时的草稿生成闸门：
// 同一份病历的草稿扣量（emr:record:<id>:draft）已经落账时，本次生成不会再扣量，
// 跳过预检直接放行；否则走正常 gate。
//
// 适用于"同一交付重复触发"：实验增量草稿（record 已存在）、正式草稿生成对同一接诊
// 的重复触发（生成按 encounter_id 复用同一条病历），都不会再产生新的扣量。
func (h *InternalHandler) ensureDraftQuotaForRecord(ctx context.Context, tenantID, recordingID int64, recordID string) error {
	if h == nil || h.billing == nil {
		return nil
	}
	if h.draftAlreadyDeducted(ctx, tenantID, recordID) {
		slog.Info("emr draft already deducted, skipping quota precheck",
			"tenant_id", tenantID, "recording_id", recordingID, "record_id", recordID)
		return nil
	}
	return h.ensureDraftQuota(ctx, tenantID)
}

// existingDraftRecordID 返回同一接诊已存在的病历 id：正式生成按 encounter_id
// 复用同一条病历。查不到或存储未接入时返回空串，调用方仍走正常预检。
func (h *InternalHandler) existingDraftRecordID(ctx context.Context, tenantID, encounterID int64) string {
	if h == nil || h.billing == nil || h.recordStore == nil {
		return ""
	}
	recordID, err := h.recordStore.FindIDByEncounter(ctx, tenantID, encounterID)
	if err != nil {
		slog.Warn("emr existing draft lookup failed, falling back to quota precheck",
			"tenant_id", tenantID, "encounter_id", encounterID, "error", err)
		return ""
	}
	return recordID
}

// writeQuotaExhausted 用本模块既有的错误响应格式返回额度不足：
// 402 Payment Required + INSUFFICIENT_ENTITLEMENT，details 带租户/录音与缺口明细。
func (h *InternalHandler) writeQuotaExhausted(w http.ResponseWriter, payload EmrWorkerRequest, cause error) {
	details := map[string]any{
		"tenant_id":    payload.TenantID,
		"recording_id": payload.RecordingID,
		"product_code": billingProductCode,
	}
	gate, ok := billing.GateRejection(cause)
	if !ok {
		// 理论上不会走到这里：调用方只在 ensureDraftQuota 拒绝时写响应。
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
	slog.Warn("emr draft generation rejected: quota gate",
		"tenant_id", payload.TenantID, "recording_id", payload.RecordingID,
		"code", gate.Code, "error", cause)
	httputil.WriteError(w, gate.Status, gate.Code, gate.Message, details)
}

// chargeGeneratedDraft 在病历草稿已成功落库后扣 person 1 人次接诊。
//
// 扣量失败只告警，不回滚已经成功的草稿：MVP 允许欠扣，下一次交付由 gate 拦住。
func (h *InternalHandler) chargeGeneratedDraft(ctx context.Context, payload EmrWorkerRequest, record *Record) {
	if h == nil || h.billing == nil || record == nil {
		return
	}
	deductOrWarn(ctx, h.billing, draftDeductionInput(payload.TenantID, record.ID))
}

// 提交病历的质检额度判断见 quality_degradation.go 的 qualityRoundSkip：
// 质控已并入人次接诊、不单独计费，提交链路只用白送 gate 查「开通 + 有效期」。

// deductOrWarn 调用计费扣量：ErrAlreadyDeducted 视为幂等成功，其余错误只告警。
func deductOrWarn(ctx context.Context, svc billingService, input billing.DeductInput) {
	if svc == nil {
		return
	}
	if _, err := svc.Deduct(ctx, input); err != nil && !errors.Is(err, billing.ErrAlreadyDeducted) {
		slog.Warn("emr deduction failed, business result kept",
			"tenant_id", input.TenantID,
			"product_code", input.ProductCode,
			"idempotency_key", input.IdempotencyKey,
			"error", err)
	}
}
