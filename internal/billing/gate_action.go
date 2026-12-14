package billing

// 动作 → 产品 / 计费单位 / 计量方式的映射表（第 2 批 G01-G12 的唯一登记处）。
//
// 口径（2026-12-13 创始人已定，以工单 §14 为准）：
//
//	所有产品都查【开通 + 有效期 + 额度】，三样缺一不可。
//	gate_mode 只决定计量方式，不决定查不查：
//	  per_action  人次型（yingke / suifang / hegui / tingxie）：一次动作扣 1 人次
//	  per_output  交付型（huoke 三件套）：按实际产出数量扣（几图扣几图）
//	白送动作（需求洞察 / AI 回答诊断）：只查开通 + 有效期，不扣额度；
//	  归属产品是 huoke，未开通 huoke 时 gate 拒绝（reason=not_opened，不是「没额度」）。
//
// 产品维度只在这里出现一次：产品团队调用 gate 时传 action_code（+ 可选 form），
// 不再各自维护「哪些产品免额度」的表（第 1 批已把 gate_mode 落在 product_catalog）。

import (
	"sort"
	"strings"
)

// GateMetering 是计量方式：决定这次动作要按几个单位去查额度。
type GateMetering string

const (
	// GateMeteringPerAction 一次动作 = 1 个人次（人次型四产品）。
	GateMeteringPerAction GateMetering = "per_action"
	// GateMeteringPerOutput 按实际产出数量（交付型：获客的图 / 篇 / 条）。
	GateMeteringPerOutput GateMetering = "per_output"
	// GateMeteringFree 白送动作：只查开通 + 有效期，不查也不扣额度。
	GateMeteringFree GateMetering = "free"
)

// GateAction 是映射表的一行。
type GateAction struct {
	// Code 是动作码（对外稳定标识，产品端按它调用 gate）。
	Code string `json:"action_code"`
	// Name 是动作中文名（审计/日志用）。
	Name string `json:"action_name"`
	// ProductCode 是动作归属产品（六产品码；洞察/诊断归 huoke）。
	ProductCode string `json:"product_code"`
	// Unit 是默认计费单位；free 动作为空。
	Unit string `json:"unit,omitempty"`
	// Metering 是计量方式。
	Metering GateMetering `json:"metering"`
	// DefaultAmount 是动作不传 items 时的默认需求数量（per_action = 1）。
	DefaultAmount Decimal `json:"default_amount,omitempty"`
	// FormUnits 只用于「按内容 form 生成」这类可复用动作：form → 计费单位。
	// 传了 Form 就必须命中，否则是调用方 bug（会返回错误，不 fail-open）。
	FormUnits map[string]string `json:"form_units,omitempty"`
}

// gateContentFormUnits 是内容 form → 计费单位的唯一映射（工单 G08 / C06，
// 最终口径 2026-12-14 创始人定版）：
//
//	article                             → record（篇文章，纯文字，保存即扣 1 篇）
//	script / storyboard                 → video_script（条视频脚本，保存即扣 1 条；分镜图生成按张扣 shot）
//	xhs_note / moments / poster / graphic → shot（图类 form：文字白送，保存不扣；
//	                                           唯一扣点 = 图片生成成功按张扣 shot，D12）
//	shot / image / storyboard_image     → shot（图片生成按张）
//
// 任何新 form 都必须先在这里登记，否则生成入口会拿到「未登记 form」错误——
// 这正是为了防止「生成口播稿扣了篇文章」这类漏改。
var gateContentFormUnits = map[string]string{
	"article":          UnitRecord,
	"xhs_note":         UnitShot,
	"moments":          UnitShot,
	"poster":           UnitShot,
	"script":           UnitVideoScript,
	"storyboard":       UnitVideoScript,
	"graphic":          UnitShot,
	"shot":             UnitShot,
	"image":            UnitShot,
	"storyboard_image": UnitShot,
}

// ContentFormBillingUnit 返回内容 form 对应的计费单位（G08 的唯一映射函数）。
//
// 第 3 批把 9 个生成入口从「硬编码单位」改成「传 form 进来」，都必须走这里。
func ContentFormBillingUnit(form string) (string, bool) {
	unit, ok := gateContentFormUnits[normalizeEnum(form)]
	return unit, ok
}

// gateActionTable 是动作 → 产品 / 单位 / 计量方式的完整映射。
//
// 一个产品可以有多行（获客三件套、白送动作）；每个产品至少一行。
// 客户总监（kehu）本轮不进表：另案不动，它的 gate 仍走既有 patientops 预检。
var gateActionTable = []GateAction{
	// ---- 人次型四产品：一次动作扣 1 人次 ----
	{
		Code: "deal.analysis", Name: "人次成交分析（录音分析）",
		ProductCode: "yingke", Unit: UnitPerson, Metering: GateMeteringPerAction, DefaultAmount: "1",
	},
	{
		Code: "followup.analysis", Name: "人次随访分析",
		ProductCode: "suifang", Unit: UnitPerson, Metering: GateMeteringPerAction, DefaultAmount: "1",
	},
	{
		Code: "compliance.check", Name: "人次合规检查",
		ProductCode: "hegui", Unit: UnitPerson, Metering: GateMeteringPerAction, DefaultAmount: "1",
	},
	{
		Code: "emr.visit", Name: "人次接诊（含电子病历与医患沟通分析）",
		ProductCode: "tingxie", Unit: UnitPerson, Metering: GateMeteringPerAction, DefaultAmount: "1",
	},
	{
		// 质控已并入人次接诊、不再单独计费（D1）：这里保留成白送动作，
		// 供提交链路只查「开通 + 有效期」，不查额度也不扣量。
		Code: "emr.quality", Name: "病历质控（并入人次接诊，不计费）",
		ProductCode: "tingxie", Metering: GateMeteringFree,
	},

	// ---- 交付型（获客三件套）：按实际产出数量扣 ----
	{
		Code: "content.image.generate", Name: "图片生成（张）",
		ProductCode: "huoke", Unit: UnitShot, Metering: GateMeteringPerOutput, DefaultAmount: "1",
	},
	{
		Code: "content.article.generate", Name: "文章生成（篇）",
		ProductCode: "huoke", Unit: UnitRecord, Metering: GateMeteringPerOutput, DefaultAmount: "1",
	},
	{
		Code: "content.script.generate", Name: "视频脚本生成（条）",
		ProductCode: "huoke", Unit: UnitVideoScript, Metering: GateMeteringPerOutput, DefaultAmount: "1",
	},
	{
		// 按 form 分流（最终口径）：article → record；script/storyboard → video_script；
		// 图类 form（xhs_note/moments/poster/graphic）→ shot（保存不扣，唯一扣点是生图按张）。
		// 供「一个入口生成多种内容」的场景使用（G08 的 form 映射）。
		Code: "content.form.generate", Name: "内容生成（按 form 计费）",
		ProductCode: "huoke", Metering: GateMeteringPerOutput, DefaultAmount: "1",
		FormUnits: gateContentFormUnits,
	},

	// ---- 白送动作：只查开通 + 有效期，不扣额度（D11 / C08） ----
	{
		Code: "content.insight", Name: "需求洞察（白送，不扣额度）",
		ProductCode: "huoke", Metering: GateMeteringFree,
	},
	{
		Code: "content.ai_visibility", Name: "AI 回答诊断（白送，不扣额度）",
		ProductCode: "huoke", Metering: GateMeteringFree,
	},
}

// gateActionAliases 兼容历史/口语化的动作码；只做映射，不新增语义。
var gateActionAliases = map[string]string{
	"deal.expert.analysis":     "deal.analysis",
	"dealexpert.analysis":      "deal.analysis",
	"followup.analyze":         "followup.analysis",
	"compliance.run":           "compliance.check",
	"emr.record.draft":         "emr.visit",
	"emr.draft":                "emr.visit",
	"content.ai-visibility":    "content.ai_visibility",
	"ai_visibility":            "content.ai_visibility",
	"content.diagnosis":        "content.ai_visibility",
	"content.image":            "content.image.generate",
	"content.article":          "content.article.generate",
	"content.script":           "content.script.generate",
	"content.storyboard_image": "content.image.generate",
}

// gateActionIndex 是动作码索引（含别名归一）。
var gateActionIndex = func() map[string]GateAction {
	index := make(map[string]GateAction, len(gateActionTable))
	for _, action := range gateActionTable {
		index[action.Code] = action
	}
	return index
}()

// GateActionOf 按动作码取映射；未知动作返回 false（调用方 bug，不是计费异常）。
func GateActionOf(code string) (GateAction, bool) {
	code = normalizeEnum(code)
	if alias, ok := gateActionAliases[code]; ok {
		code = alias
	}
	action, ok := gateActionIndex[code]
	return action, ok
}

// GateActions 返回映射表副本（供文档、运营端与测试枚举）。
func GateActions() []GateAction {
	items := make([]GateAction, len(gateActionTable))
	copy(items, gateActionTable)
	return items
}

// resolveGateUnit 解析动作的计费单位：有 form 的动作必须命中 form 映射。
//
// 返回空单位表示这是白送动作（不查额度）。
func resolveGateUnit(action GateAction, form string) (string, error) {
	form = normalizeEnum(form)
	if len(action.FormUnits) == 0 {
		if form != "" {
			return "", invalidf("动作 %s 不需要 form（收到 %q）", action.Code, form)
		}
		return normalizeEnum(action.Unit), nil
	}
	if form == "" {
		return "", invalidf("动作 %s 需要 form（可选：%s）", action.Code, strings.Join(sortedMapKeys(action.FormUnits), "/"))
	}
	unit, ok := action.FormUnits[form]
	if !ok {
		return "", invalidf("动作 %s 不支持 form %q（可选：%s）", action.Code, form, strings.Join(sortedMapKeys(action.FormUnits), "/"))
	}
	return unit, nil
}

// sortedMapKeys 返回 map 的有序键（错误提示稳定，测试可断言）。
func sortedMapKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
