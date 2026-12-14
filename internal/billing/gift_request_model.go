package billing

// 赠量审批流（第 2 批）：提交 → 审批 → 发放，单据与状态流转缺一不可。
//
// 为什么不是「只挂政策号」：赠量是白送额度，必须能回答「谁申请的、谁批的、批了多少、
// 什么时候发的、发的哪张订单」。政策号只能说明「按哪条促销」，回答不了这些。
//
// 状态机（只允许向前）：
//
//	pending ──approve──▶ approved ──grant──▶ granted
//	   └──────reject────▶ rejected
//
// 约束：
//   - 申请人 ≠ 审批人（同一账号不能自己批自己的赠量）；
//   - 发放必须引用一张 approved 的单据，发放成功后单据记 granted + 订单号；
//   - 没有任何绕过入口：赠送额度的唯一出口是「已审批单据 → 发放」。

import (
	"strings"
)

// 赠量单据状态。
const (
	GiftRequestPending  = "pending"
	GiftRequestApproved = "approved"
	GiftRequestRejected = "rejected"
	GiftRequestGranted  = "granted"
)

// GiftRequest 是一张赠量单据。
type GiftRequest struct {
	ID           int64   `json:"id"`
	RequestNo    string  `json:"request_no"`
	TenantID     int64   `json:"tenant_id"`
	TenantName   string  `json:"tenant_name,omitempty"`
	ProductCode  string  `json:"product_code"`
	ProductName  string  `json:"product_name,omitempty"`
	Unit         string  `json:"unit"`
	UnitLabel    string  `json:"unit_label,omitempty"`
	Packs        int     `json:"packs"`
	Quantity     Decimal `json:"quantity"`
	// Amount 是单据金额 = Σ(包数 × 包价)（D-7：赠量按增量包定价记账）。
	// 提交时固化，发放订单的 gift_amount 与报表都取这个值，三处口径一致。
	Amount       Decimal `json:"amount"`
	Reason       string  `json:"reason"`
	Status       string  `json:"status"`
	ApplicantID  int64   `json:"applicant_id"`
	Applicant    string  `json:"applicant"`
	ApproverID   int64   `json:"approver_id,omitempty"`
	Approver     string  `json:"approver,omitempty"`
	ApprovedAt   string  `json:"approved_at,omitempty"`
	RejectReason string  `json:"reject_reason,omitempty"`
	GrantedAt    string  `json:"granted_at,omitempty"`
	GrantOrderID *int64  `json:"grant_order_id,omitempty"`
	CreatedAt    string  `json:"created_at"`
}

// GiftRequestCreate 是提交赠量单据的请求体。
type GiftRequestCreate struct {
	TenantID    int64  `json:"tenantId"`
	ProductCode string `json:"productCode"`
	Unit        string `json:"unit"`
	Packs       int    `json:"packs"`
	Reason      string `json:"reason"`

	SnakeTenantID    int64  `json:"tenant_id"`
	SnakeProductCode string `json:"product_code"`
	SnakeUnit        string `json:"unit_key"`
}

// normalize 合并 camelCase / snake_case 并做基础校验（价目相关校验在 service 层）。
func (r GiftRequestCreate) normalize() (GiftRequestCreate, error) {
	if r.TenantID == 0 {
		r.TenantID = r.SnakeTenantID
	}
	if strings.TrimSpace(r.ProductCode) == "" {
		r.ProductCode = r.SnakeProductCode
	}
	if strings.TrimSpace(r.Unit) == "" {
		r.Unit = r.SnakeUnit
	}
	r.ProductCode = normalizeEnum(r.ProductCode)
	r.Unit = normalizeEnum(r.Unit)
	r.Reason = strings.TrimSpace(r.Reason)

	if r.TenantID <= 0 {
		return GiftRequestCreate{}, invalidf("请选择机构")
	}
	if r.ProductCode == "" {
		return GiftRequestCreate{}, invalidf("请选择产品")
	}
	if r.Unit == "" {
		return GiftRequestCreate{}, invalidf("请选择单位")
	}
	if !IsValidUnit(r.Unit) {
		return GiftRequestCreate{}, invalidf("赠量单位不合法")
	}
	if r.Packs < 1 {
		return GiftRequestCreate{}, invalidf("包数至少 1")
	}
	if r.Packs > maxGiftPacks {
		return GiftRequestCreate{}, invalidf("单次最多 %d 个增量包", maxGiftPacks)
	}
	if r.Reason == "" {
		return GiftRequestCreate{}, invalidf("请填赠量理由")
	}
	if len([]rune(r.Reason)) > maxLifecycleReasonLength {
		return GiftRequestCreate{}, invalidf("赠量理由过长")
	}
	return r, nil
}

// GiftRequestDecision 是审批/驳回的请求体。
type GiftRequestDecision struct {
	// Reason 是驳回理由（驳回必填）；审批时可作备注。
	Reason string `json:"reason"`
}

// GiftRequestQuery 是单据列表的查询条件。
type GiftRequestQuery struct {
	TenantID int64
	Status   string
	Page     int
	PageSize int
}

// GiftRequestPage 是单据列表的一页。
type GiftRequestPage struct {
	Items    []GiftRequest `json:"items"`
	Total    int64         `json:"total"`
	Page     int           `json:"page"`
	PageSize int           `json:"page_size"`
}

// normalize 归一化查询条件。
func (q GiftRequestQuery) normalize() GiftRequestQuery {
	q.Status = normalizeEnum(q.Status)
	if q.Status != "" && !isGiftRequestStatus(q.Status) {
		q.Status = ""
	}
	if q.Page < 1 {
		q.Page = 1
	}
	if q.PageSize < 1 {
		q.PageSize = 20
	}
	if q.PageSize > 100 {
		q.PageSize = 100
	}
	return q
}

// isGiftRequestStatus 判断状态是否合法（非法状态按「不过滤」处理）。
func isGiftRequestStatus(status string) bool {
	switch status {
	case GiftRequestPending, GiftRequestApproved, GiftRequestRejected, GiftRequestGranted:
		return true
	default:
		return false
	}
}
