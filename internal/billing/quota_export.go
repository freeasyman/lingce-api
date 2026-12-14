package billing

// 额度金额解析/格式化的导出包装：迁移工具（cmd/billing-unit-switch）与校验脚本
// 复用同一套「整数分」口径，避免工具侧自己再写一份浮点加减。

// ParseQuotaCents 把额度 Decimal 解析成整数分（与扣量/发放同一套校验）。
func ParseQuotaCents(field string, value Decimal) (int64, error) {
	return parseEntitlementCents(field, value)
}

// FormatQuotaCents 把整数分格式化成两位小数的 Decimal 文本（可安全写 NUMERIC(14,2)）。
func FormatQuotaCents(cents int64) Decimal {
	return centsToDecimal(cents)
}
