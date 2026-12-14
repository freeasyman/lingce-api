package billing

// 销售政策（折扣 / 赠量）的登记与校验。
//
// 定价口径（定价文 §1 ⑩）：门市价不折，促销、折扣、赠量一律走销售政策，不改价目表。
// 因此折扣不是「把价目改低」，而是订单上的一组字段：
//
//	门市价 list_amount → 折扣 discount_amount + 政策号 policy_no → 应收 payable_amount → 实收 paid_amount
//
// 财务据此把「促销」（discount_amount / gift_amount）与「坏账」（payable - paid）分开。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var (
	// ErrSalesPolicyNotFound 表示政策号不存在。
	ErrSalesPolicyNotFound = errors.New("billing: sales policy not found")
)

// 政策类型与折扣模式。
const (
	SalesPolicyTypeDiscount = "discount"
	SalesPolicyTypeGift     = "gift"
	SalesPolicyTypeMixed    = "mixed"

	DiscountModeAmount  = "amount"
	DiscountModePercent = "percent"
)

// SalesPolicy 是 billing_sales_policy 的一行。
type SalesPolicy struct {
	PolicyNo      string  `json:"policy_no"`
	Name          string  `json:"name"`
	PolicyType    string  `json:"policy_type"`
	DiscountMode  string  `json:"discount_mode"`
	DiscountValue Decimal `json:"discount_value"`
	ValidFrom     string  `json:"valid_from"`
	ValidTo       string  `json:"valid_to,omitempty"`
	Approver      string  `json:"approver,omitempty"`
	IsActive      bool    `json:"is_active"`
	Note          string  `json:"note,omitempty"`
}

// CoversDiscount 判断政策是否可用于折扣。
func (p SalesPolicy) CoversDiscount() bool {
	return p.PolicyType == SalesPolicyTypeDiscount || p.PolicyType == SalesPolicyTypeMixed
}

// CoversGift 判断政策是否可用于赠量。
func (p SalesPolicy) CoversGift() bool {
	return p.PolicyType == SalesPolicyTypeGift || p.PolicyType == SalesPolicyTypeMixed
}

// ValidateWindow 校验政策在 today 是否生效。
func (p SalesPolicy) ValidateWindow(today time.Time) error {
	if !p.IsActive {
		return invalidf("销售政策 %s 已停用，请换一个政策号", p.PolicyNo)
	}
	if start, err := parseDateOnly(strings.TrimSpace(p.ValidFrom)); err == nil && start.After(today) {
		return invalidf("销售政策 %s 尚未生效（%s 起）", p.PolicyNo, p.ValidFrom)
	}
	if strings.TrimSpace(p.ValidTo) != "" {
		if end, err := parseDateOnly(strings.TrimSpace(p.ValidTo)); err == nil && end.Before(today) {
			return invalidf("销售政策 %s 已过期（截止 %s）", p.PolicyNo, p.ValidTo)
		}
	}
	return nil
}

// ValidateDiscount 校验折扣额是否在政策的授权范围内。
//
//   - amount  模式：discount_value > 0 时作为单笔折扣上限，0 表示「按审批单」不设上限；
//   - percent 模式：discount_value 是百分比（0~100），超过按门市价算出的上限即拒绝。
func (p SalesPolicy) ValidateDiscount(listCents, discountCents int64) error {
	if discountCents <= 0 {
		return nil
	}
	if !p.CoversDiscount() {
		return invalidf("销售政策 %s 不适用于折扣（类型 %s）", p.PolicyNo, p.PolicyType)
	}
	if p.DiscountMode == DiscountModePercent {
		percent, err := parseDecimalFloat(p.DiscountValue)
		if err != nil || percent <= 0 || percent > 100 {
			return invalidf("销售政策 %s 的折扣比例配置不合法，请联系运营", p.PolicyNo)
		}
		limit := int64(float64(listCents) * percent / 100)
		if discountCents > limit {
			return invalidf("折扣额超过销售政策 %s 的 %g%% 上限（最多 %s 元）",
				p.PolicyNo, percent, centsToDecimal(limit))
		}
		return nil
	}
	limitCents, err := parseAmountCents(p.DiscountValue)
	if err != nil {
		return invalidf("销售政策 %s 的折扣上限配置不合法，请联系运营", p.PolicyNo)
	}
	if limitCents > 0 && discountCents > limitCents {
		return invalidf("折扣额超过销售政策 %s 的上限（最多 %s 元）",
			p.PolicyNo, centsToDecimal(limitCents))
	}
	return nil
}

// GetSalesPolicy 按政策号取一条政策；不存在返回 ErrSalesPolicyNotFound。
func (s *Store) GetSalesPolicy(ctx context.Context, policyNo string) (SalesPolicy, error) {
	var (
		item      SalesPolicy
		value     string
		validFrom string
		validTo   string
	)
	err := s.pool.QueryRow(ctx, `
SELECT policy_no, name, policy_type, discount_mode, discount_value::text,
       to_char(valid_from, 'YYYY-MM-DD'), COALESCE(to_char(valid_to, 'YYYY-MM-DD'), ''),
       approver, is_active, note
FROM billing_sales_policy
WHERE policy_no = $1`, strings.TrimSpace(policyNo)).
		Scan(&item.PolicyNo, &item.Name, &item.PolicyType, &item.DiscountMode, &value,
			&validFrom, &validTo, &item.Approver, &item.IsActive, &item.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return SalesPolicy{}, ErrSalesPolicyNotFound
	}
	if err != nil {
		return SalesPolicy{}, fmt.Errorf("get sales policy: %w", err)
	}
	item.DiscountValue = Decimal(value)
	item.ValidFrom = validFrom
	item.ValidTo = validTo
	return item, nil
}
