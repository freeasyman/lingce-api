// Package unitswitch 实现 2027 定价切换的存量额度折算：hour → 人次（×6，四舍五入），
// 听写病历的 record / round 并入人次接诊（1:1）。
//
// 口径（2026-12-13 创始人确认，不可改）：
//
//	hour   → person（×6，四舍五入）
//	record → person（听写病历 1:1；获客的 record 保持「篇文章」，不换单位）
//	round  → person（听写病历，并入人次接诊）
//	shot   → 保持 shot（张图片 1:1，不换单位）
//	prompt → 不迁移（AI 诊断白送，历史行留档）
//	person → 客户总监另案，本轮不动；四产品的 person 不受影响
//
// 折算只处理 unit 属于映射源的额度行；过期/清零行（expired/cleared）不折算，只保留痕迹。
// 本包只做纯计算（不碰数据库），便于单测覆盖取整与恒等式；落库由 runner.go 负责。
package unitswitch

import (
	"fmt"
	"sort"
	"strings"
)

// SourceRule 是一条「源单位 → 目标单位」的折算规则。
type SourceRule struct {
	Unit   string
	Factor int64 // 目标单位 = round(源单位 × Factor)
}

// ProductRule 是一个产品的折算规则：所有 Sources 并入 TargetUnit。
type ProductRule struct {
	Product    string
	TargetUnit string
	Sources    []SourceRule
}

// ProductRules 是本次切换的产品级映射（客户总监 kehu 不在其中：另案不动）。
//
// 获客（huoke）不在折算范围内：它的旧 hour 是「沟通录音/洞察时长」，新模型里洞察与诊断已白送，
// 获客只按 shot / record / video_script 计费，没有任何单位可以承接这批小时数。
// 把 hour 折成 person 会生成一条没有任何获客入口能扣的「死额度」（客户付了钱用不掉），
// 因此获客的旧 hour 行按 A 方案归档作废（见 product_entitlements_archive），不折算。
var ProductRules = []ProductRule{
	{Product: "yingke", TargetUnit: "person", Sources: []SourceRule{{Unit: "hour", Factor: 6}}},
	{Product: "suifang", TargetUnit: "person", Sources: []SourceRule{{Unit: "hour", Factor: 6}}},
	{Product: "hegui", TargetUnit: "person", Sources: []SourceRule{{Unit: "hour", Factor: 6}}},
	{Product: "tingxie", TargetUnit: "person", Sources: []SourceRule{
		{Unit: "hour", Factor: 6}, {Unit: "record", Factor: 1}, {Unit: "round", Factor: 1},
	}},
}

// RuleForProduct 返回产品的折算规则。
func RuleForProduct(productCode string) (ProductRule, bool) {
	code := strings.ToLower(strings.TrimSpace(productCode))
	for _, rule := range ProductRules {
		if rule.Product == code {
			return rule, true
		}
	}
	return ProductRule{}, false
}

// SourceUnit 返回某个产品支持折算的源单位集合。
func (r ProductRule) SourceUnit(unit string) (SourceRule, bool) {
	unit = strings.ToLower(strings.TrimSpace(unit))
	for _, source := range r.Sources {
		if source.Unit == unit {
			return source, true
		}
	}
	return SourceRule{}, false
}

// SourceRow 是一条待折算的源额度行（金额单位：分，与 NUMERIC(14,2) 一一对应）。
type SourceRow struct {
	ID          int64  `json:"id"`
	TenantID    int64  `json:"tenant_id"`
	ProductCode string `json:"product_code"`
	Unit        string `json:"unit"`
	Edition     string `json:"edition"`
	QuotaType   string `json:"quota_type"`
	PeriodEnd   string `json:"period_end"`
	Status      string `json:"status"`
	// PeriodID 是源行归属的合同/服务期行（product_entitlements.period_id，可能为 NULL）。
	// 目标行必须继承它，否则 contract.ProductActive 的 JOIN 不上，产品会被判「未开通」→ 403。
	PeriodID *int64 `json:"period_id,omitempty"`
	// 金额单位统一为「分」（NUMERIC(14,2) × 100），避免浮点误差。
	Granted  int64 `json:"granted_cents"`
	Used     int64 `json:"used_cents"`
	Rollover int64 `json:"rollover_cents"`
	Balance  int64 `json:"balance_cents"`
}

// TargetGroup 是折算后要写入的一行目标额度（同租户+产品+目标单位+档位+额度类型合并）。
type TargetGroup struct {
	TenantID    int64  `json:"tenant_id"`
	ProductCode string `json:"product_code"`
	TargetUnit  string `json:"target_unit"`
	Edition     string `json:"edition"`
	QuotaType   string `json:"quota_type"`
	PeriodEnd   string `json:"period_end"`
	Status      string `json:"status"`
	// PeriodID 是折算后目标行要写入的合同/服务期行，由 runner 解析源行继承而来；
	// 落库前必须非空（见 runner.resolveGroupPeriods / upsertTargetRow）。
	PeriodID *int64 `json:"period_id,omitempty"`
	// 金额单位统一为「分」；used = rollover + granted − balance。
	Granted  int64 `json:"granted_cents"`
	Rollover int64 `json:"rollover_cents"`
	Balance  int64 `json:"balance_cents"`
	// Sources 是并入本组的源行（排序稳定，供逐行存档与回滚）。
	Sources []SourceRow
}

// Used 返回恒等式推出的已用量：balance = rollover + granted − used。
func (g TargetGroup) Used() int64 { return g.Rollover + g.Granted - g.Balance }

// Skipped 是被跳过的源行及原因（过期/清零/空行）。
type Skipped struct {
	Row    SourceRow `json:"row"`
	Reason string    `json:"reason"`
}

// Plan 把源额度行折算成目标额度行，返回目标组、跳过清单与逐行折算明细。
//
// 校验（任一不满足直接报错，迁移整体回滚）：
//   - 每条源行必须满足 balance = rollover + granted − used（数据库表结构约定）；
//   - 产品必须有折算规则，源单位必须在该产品的规则里；
//   - 折算后 used 不得为负（余额不能大于「发放 + 结转」）。
func Plan(rows []SourceRow) ([]TargetGroup, []Skipped, error) {
	groups := make(map[string]*TargetGroup, len(rows)/2+1)
	order := make([]string, 0, len(rows)/2+1)
	skipped := make([]Skipped, 0)
	ids := make(map[int64]struct{}, len(rows))

	for _, row := range rows {
		if _, exists := ids[row.ID]; exists {
			return nil, nil, fmt.Errorf("源额度行 %d 重复", row.ID)
		}
		ids[row.ID] = struct{}{}

		rule, ok := RuleForProduct(row.ProductCode)
		if !ok {
			return nil, nil, fmt.Errorf("产品 %s 没有折算规则（客户总监另案，不应进入折算）", row.ProductCode)
		}
		source, ok := rule.SourceUnit(row.Unit)
		if !ok {
			return nil, nil, fmt.Errorf("%s 的单位 %s 不在折算规则里", row.ProductCode, row.Unit)
		}
		status := strings.ToLower(strings.TrimSpace(row.Status))
		if status == "expired" || status == "cleared" {
			// 过期/清零行是历史痕迹（清零口径会保留 granted/used），不参与恒等式校验与折算。
			skipped = append(skipped, Skipped{Row: row, Reason: "已到期/已清零，保留痕迹不折算"})
			continue
		}
		if row.Granted == 0 && row.Balance == 0 && row.Used == 0 && row.Rollover == 0 {
			skipped = append(skipped, Skipped{Row: row, Reason: "空额度行"})
			continue
		}
		if row.Balance != row.Rollover+row.Granted-row.Used {
			return nil, nil, fmt.Errorf(
				"源额度行 %d（租户 %d %s/%s）余额不自洽：balance=%d，rollover+granted-used=%d",
				row.ID, row.TenantID, row.ProductCode, row.Unit,
				row.Balance, row.Rollover+row.Granted-row.Used)
		}

		key := groupKey(row.TenantID, row.ProductCode, rule.TargetUnit, row.Edition, row.QuotaType)
		group, exists := groups[key]
		if !exists {
			group = &TargetGroup{
				TenantID:    row.TenantID,
				ProductCode: strings.ToLower(strings.TrimSpace(row.ProductCode)),
				TargetUnit:  rule.TargetUnit,
				Edition:     row.Edition,
				QuotaType:   row.QuotaType,
				PeriodEnd:   row.PeriodEnd,
				// 产品行已取消 paused 语义；参与折算的源行统一落成 active。
				Status: "active",
			}
			groups[key] = group
			order = append(order, key)
		}
		group.Granted += ScaleCents(row.Granted, source.Factor)
		group.Balance += ScaleCents(row.Balance, source.Factor)
		group.Rollover += ScaleCents(row.Rollover, source.Factor)
		if status == "active" {
			group.Status = "active"
		}
		if row.PeriodEnd > group.PeriodEnd {
			group.PeriodEnd = row.PeriodEnd
		}
		group.Sources = append(group.Sources, row)
	}

	result := make([]TargetGroup, 0, len(order))
	for _, key := range order {
		group := groups[key]
		if group.Used() < 0 {
			return nil, nil, fmt.Errorf(
				"租户 %d %s 折算后已用量为负（granted=%d rollover=%d balance=%d）：源行本身不自洽",
				group.TenantID, group.ProductCode, group.Granted, group.Rollover, group.Balance)
		}
		sort.SliceStable(group.Sources, func(left, right int) bool {
			if group.Sources[left].Unit != group.Sources[right].Unit {
				return group.Sources[left].Unit < group.Sources[right].Unit
			}
			return group.Sources[left].ID < group.Sources[right].ID
		})
		result = append(result, *group)
	}
	sort.SliceStable(result, func(left, right int) bool {
		if result[left].TenantID != result[right].TenantID {
			return result[left].TenantID < result[right].TenantID
		}
		if result[left].ProductCode != result[right].ProductCode {
			return result[left].ProductCode < result[right].ProductCode
		}
		return result[left].QuotaType < result[right].QuotaType
	})
	return result, skipped, nil
}

// Scale 把额度分值按 Factor 放大并四舍五入为整数目标单位（.5 远离 0）。
//
// 例：7189.80 小时 = 718980 分，×6 = 4313880 分 = 43138.8 人次 → 43139 人次。
func Scale(cents, factor int64) int64 {
	if factor <= 0 {
		factor = 1
	}
	product := cents * factor
	if product >= 0 {
		return (product + 50) / 100
	}
	return -((-product + 50) / 100)
}

// ScaleCents 是同口径的「分」版本：整数单位 × 100，便于写 NUMERIC(14,2)。
func ScaleCents(cents, factor int64) int64 {
	return Scale(cents, factor) * 100
}

// GroupKey 返回目标组的唯一键（runner 用它建索引）。
func GroupKey(group TargetGroup) string {
	return groupKey(group.TenantID, group.ProductCode, group.TargetUnit, group.Edition, group.QuotaType)
}

// groupKey 是「租户 + 产品 + 目标单位 + 档位 + 额度类型」的合并键：
// 同一租户同一产品的 hour/record/round 会并入同一行 person。
func groupKey(tenantID int64, productCode, targetUnit, edition, quotaType string) string {
	return fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%s",
		tenantID,
		strings.ToLower(strings.TrimSpace(productCode)),
		strings.ToLower(strings.TrimSpace(targetUnit)),
		strings.ToLower(strings.TrimSpace(edition)),
		strings.ToLower(strings.TrimSpace(quotaType)))
}
