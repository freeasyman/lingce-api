package emrrecord

// 听写病历的「AI 增强降级」契约。
//
// 核心操作（保存病历 / 提交病历）永远可用；质检是 AI 增强，产品未开通、机构停用
// 或到期时跳过质检，但必须把结果显性告知医生并落库：
//   - 接口返回 quality.status / quality.message，前端据此提示；
//   - emr_records.quality_status / quality_status_reason / quality_status_at 留痕，
//     病历详情与列表能事后看出「这份病历没质检、为什么没质检」。
//
// 对照 B 类（生成病历草稿、赢客成交分析等本身即 AI 产出的操作）：没有 AI 就没有
// 产出，无法降级，仍由 billing 预检直接 402 阻断，不在本文件范围内。

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// 落库到 emr_records.quality_status 的状态值。
const (
	// QualityStatusChecked 表示最近一次提交/归档级质检已经真实执行并落库。
	QualityStatusChecked = "checked"
	// QualityStatusSkippedNoQuota 是历史值：质控已并入人次接诊、改为白送（C03），
	// 不再产生该状态；保留常量与前端文案只为读旧数据，不要在新代码里写入。
	QualityStatusSkippedNoQuota = "skipped_no_quota"
	// QualityStatusSkippedNotOpened 表示产品未开通（白送也要查开通），本次跳过质检但保存成功。
	QualityStatusSkippedNotOpened = "skipped_not_opened"
	// QualityStatusSkippedInactive 表示机构已被停用，本次提交跳过质检但保存成功。
	// 历史数据里的 skipped_subscription_paused 仍由前端按旧文案兼容读取。
	QualityStatusSkippedInactive = "skipped_tenant_inactive"
	// QualityStatusSkippedExpired 表示机构服务已到期，本次提交跳过质检但保存成功。
	QualityStatusSkippedExpired = "skipped_subscription_expired"
)

// 面向医生的降级文案：必须说明「本次保存没有质检」与恢复方式，不能只写日志。
const (
	// QualitySkipNoQuotaMessage 是历史文案（旧数据展示用），新代码不再写入。
	QualitySkipNoQuotaMessage   = "质检额度已用完，本次保存未执行质检；续费后可恢复，请联系您的专属顾问"
	QualitySkipNotOpenedMessage = "该产品未开通，本次保存未执行质检；开通后可恢复质检，请联系您的专属顾问"
	QualitySkipInactiveMessage  = "机构已停用，本次保存未执行质检；恢复后可恢复质检，请联系灵策运营或您的专属顾问"
	QualitySkipExpiredMessage   = "服务已到期，本次保存未执行质检；续费后可恢复质检，请联系您的专属顾问"
)

// QualityDegradation 是一次质检降级的返回体，序列化到接口响应的 quality 字段：
//
//	{"ok": true, "quality": {"status": "skipped_no_quota", "message": "..."}}
type QualityDegradation struct {
	Status  string    `json:"status"`
	Message string    `json:"message"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}

// MarshalJSON 保持 WriteOutcome 既有字段契约（Record/Snapshot 等 PascalCase），
// 并把质检报告或降级状态统一输出到 quality 字段，前端只需读一种结构。
func (o *WriteOutcome) MarshalJSON() ([]byte, error) {
	if o == nil {
		return []byte("null"), nil
	}
	type outcomeAlias WriteOutcome
	payload := struct {
		*outcomeAlias
		Quality any `json:"quality,omitempty"`
	}{outcomeAlias: (*outcomeAlias)(o)}
	if o.QualityReport != nil {
		payload.Quality = o.QualityReport
	} else if o.QualityStatus != nil {
		payload.Quality = o.QualityStatus
	}
	return json.Marshal(payload)
}

// qualityGateAction 是 gate 映射表里的质控动作：白送（items=[]），
// 只查「开通 + 有效期」，不查也不扣额度（C03：round 已退休）。
const qualityGateAction = "emr.quality"

// qualityRoundSkip 判断本次提交能否真实执行一轮完成级质控。
//
// 返回 nil 表示照常执行质检（不再扣费）；返回非 nil 表示本次跳过质检（未开通 /
// 机构停用 / 到期），调用方必须继续保存病历。计费未接入、UNKNOWN（fail-open）
// 或计费自身故障时照常质检，不能因为计费不可用把医生的核心操作拖垮。
func (s *Service) qualityRoundSkip(ctx context.Context, tenantID int64) *QualityDegradation {
	if s == nil || s.billing == nil {
		return nil
	}
	decision, err := s.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: qualityGateAction,
	})
	if err != nil {
		// 入参错误是调用方 bug：不能让医生的保存操作失败，照常质检并留错误日志。
		slog.Error("emr quality gate request is invalid, running quality anyway",
			"tenant_id", tenantID, "action", qualityGateAction, "error", err)
		return nil
	}
	if decision.Allow {
		return nil
	}
	degradation := &QualityDegradation{At: time.Now()}
	switch decision.Reason {
	case billing.GateReasonNotOpened:
		degradation.Status = QualityStatusSkippedNotOpened
		degradation.Message = QualitySkipNotOpenedMessage
		degradation.Reason = billing.MessageProductNotOpened
	case billing.GateReasonInactive:
		degradation.Status = QualityStatusSkippedInactive
		degradation.Message = QualitySkipInactiveMessage
		degradation.Reason = billing.MessageTenantInactive
	case billing.GateReasonExpired:
		degradation.Status = QualityStatusSkippedExpired
		degradation.Message = QualitySkipExpiredMessage
		degradation.Reason = billing.MessageSubscriptionExpired
	default:
		// 白送动作不会因额度不足被拒；未知拒绝口径按计费故障处理，照常质检。
		return nil
	}
	slog.Warn("emr quality skipped, record save continues",
		"tenant_id", tenantID, "status", degradation.Status, "reason", degradation.Reason)
	return degradation
}
