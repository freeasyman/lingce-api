package billing

// 客户侧交付闸门的统一拒绝口径。
//
// 六产品的所有交付入口都可能在调模型/落库之前先过 CheckQuota（或内部扣量接口），
// 计费层会把「机构已停用 / 服务到期 / 产品未开通 / 额度不足」返回给产品端。
// 机构停用已不是「暂停服务」，统一使用 TENANT_INACTIVE +「机构已停用，请联系灵策运营
// 或您的专属顾问」；产品行不再有 paused 语义。
//
// 这里把拒绝收敛成唯一的 (HTTP 状态码, 错误码, 客户文案)：
//   - 机构已停用：TENANT_INACTIVE + 「机构已停用，请联系灵策运营或您的专属顾问」
//   - 服务到期：SUBSCRIPTION_EXPIRED + 「服务已到期，请联系您的专属顾问」
//   - 产品未开通：PRODUCT_NOT_OPENED + 「该产品未开通，请联系顾问开通试用或正式」
//   - 额度不足：INSUFFICIENT_ENTITLEMENT + 「当前额度已用完，请联系客服加购增量包」
//
// 运营端自己的错误提示不走这里，仍保留在 institution_handler 的内部口径中。

import (
	"errors"
	"net/http"
)

const (
	// CodeProductNotOpened 表示该产品未开通（不是「额度不足」，两者语义必须分开）。
	CodeProductNotOpened = "PRODUCT_NOT_OPENED"
	// CodeSubscriptionExpired 表示服务期已到期，新的交付不再执行。
	CodeSubscriptionExpired = "SUBSCRIPTION_EXPIRED"
	// CodeTenantInactive 表示机构已被停用，新的交付不再执行。
	CodeTenantInactive = "TENANT_INACTIVE"
	// CodeInsufficientEntitlement 表示额度不足以完成本次交付。
	CodeInsufficientEntitlement = "INSUFFICIENT_ENTITLEMENT"

	// MessageProductNotOpened 是客户侧未开通文案（与 middleware.ProductGate 同一句）。
	MessageProductNotOpened = "该产品未开通，请联系顾问开通试用或正式"
	// MessageSubscriptionExpired 是客户侧到期文案，不能出现「运营」等内部称呼。
	MessageSubscriptionExpired = "服务已到期，请联系您的专属顾问"
	// MessageTenantInactive 是机构停用的统一文案（与登录/会话校验同口径）。
	MessageTenantInactive = "机构已停用，请联系灵策运营或您的专属顾问"
	// MessageInsufficientEntitlement 是客户侧额度不足文案。
	MessageInsufficientEntitlement = "当前额度已用完，请联系客服加购增量包"
)

// CustomerGate 是一次客户侧交付拒绝的完整口径。
type CustomerGate struct {
	Status  int
	Code    string
	Message string
	// Insufficient 只在额度不足时非空，便于调用方透传 unit/current/required/shortfall。
	Insufficient *InsufficientEntitlementError
}

// ErrProductNotOpened 表示该产品没有为租户开通；gate 用它区分「未开通」与「没额度」。
var ErrProductNotOpened = errors.New("billing: product is not opened for tenant")

// GateRejection 把交付闸门错误翻译成客户侧口径。
//
// 识别四种情况（未开通 / 到期 / 机构停用 / 额度不足）；计费自身故障（连不上库、参数错误等）
// 返回 ok=false，调用方仍按各自既有策略 fail-open，不能因为计费故障拖垮业务。
func GateRejection(err error) (*CustomerGate, bool) {
	if err == nil {
		return nil, false
	}
	switch {
	case errors.Is(err, ErrProductNotOpened):
		return &CustomerGate{
			Status:  http.StatusForbidden,
			Code:    CodeProductNotOpened,
			Message: MessageProductNotOpened,
		}, true
	case errors.Is(err, ErrSubscriptionExpired):
		return &CustomerGate{
			Status:  http.StatusConflict,
			Code:    CodeSubscriptionExpired,
			Message: MessageSubscriptionExpired,
		}, true
	case errors.Is(err, ErrTenantInactive):
		return &CustomerGate{
			Status:  http.StatusForbidden,
			Code:    CodeTenantInactive,
			Message: MessageTenantInactive,
		}, true
	case errors.Is(err, ErrInsufficientEntitlement):
		gate := &CustomerGate{
			Status:  http.StatusPaymentRequired,
			Code:    CodeInsufficientEntitlement,
			Message: MessageInsufficientEntitlement,
		}
		var insufficient *InsufficientEntitlementError
		if errors.As(err, &insufficient) {
			gate.Insufficient = insufficient
		}
		return gate, true
	default:
		return nil, false
	}
}

// IsGateRejection 判断错误是否属于客户侧交付拒绝之一。
func IsGateRejection(err error) bool {
	_, ok := GateRejection(err)
	return ok
}
