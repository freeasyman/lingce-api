package billing

// 计费单位字典（Go 侧镜像）。
//
// 数据库里的唯一事实来源是 billing_unit_dict；这里保留一份静态镜像，
// 供不查库的纯函数（通知函文案、入参校验、整数校验）使用，
// 两边由 unit_model_test.go 对照。
//
// 口径（2026-12-13 定价切换）：
//   单位：人次成交分析 / 人次随访分析 / 人次合规检查 / 人次接诊 / 张图片 / 篇文章 / 条视频脚本
//   键  ：person（四个「人次 X」共用）/ shot / record / video_script
//   hour：只保留给客户总监（kehu 另案），五产品不再按小时计费。
//   round / prompt 已整体删除（质控并入人次接诊、AI 诊断白送），
//   它们只存在于历史额度行与流水的归档数据里，不在字典、不在校验、不在展示。
//
// 注意：「人次型 / 交付型」是产品维度的计量口径（product_catalog.gate_mode），
// 不是单位维度：person 在赢客/随访/合规是人次型（一次动作 1 人次），在听写也是；
// 获客按产出数量（per_output）。

const (
	// UnitHour 是旧的小时口径（历史只读；客户总监另案仍用）。
	UnitHour = "hour"
	// UnitRecord 是「篇文章」（获客文稿）；听写病历的旧 record 已并入人次接诊。
	UnitRecord = "record"
	// UnitShot 是「张图片」（图文笔记/海报/朋友圈统一按张）。
	UnitShot = "shot"
	// UnitPerson 是「人次」（人次成交分析 / 人次随访分析 / 人次合规检查 / 人次接诊）。
	UnitPerson = "person"
	// UnitVideoScript 是「条视频脚本」（新增单位，2027 起独立计价）。
	UnitVideoScript = "video_script"
)

// 单位计量类型：人次（整数）、计数（张/篇/条/轮/次，整数）、时长（小时，小数）。
const (
	UnitKindPersonTime = "person_time"
	UnitKindCount      = "count"
	UnitKindDuration   = "duration"
)

// 产品维度（不是单位维度）的 gate 口径，落 product_catalog.gate_mode。
const (
	// GateModePerAction 人次型计量：一次动作扣 1 人次。
	GateModePerAction = "per_action"
	// GateModePerOutput 交付型计量：按实际产出数量扣（几图扣几图）。
	GateModePerOutput = "per_output"
)

// 价目模型：legacy（2026 及以前的单值增量价镜像）/ per_unit（2027 起按单位定价）。
const (
	CatalogPricingLegacy  = "legacy"
	CatalogPricingPerUnit = "per_unit"
)

// UnitDefinition 是一个计费单位的元数据。
type UnitDefinition struct {
	Key         string `json:"unit"`
	Label       string `json:"label"`
	Kind        string `json:"unit_kind"`
	IntegerOnly bool   `json:"is_integer"`
	SortOrder   int    `json:"sort_order"`
}

// unitDefinitions 的声明顺序即默认展示顺序（新单位在前，旧单位垫底）。
var unitDefinitions = []UnitDefinition{
	{Key: UnitPerson, Label: "人次", Kind: UnitKindPersonTime, IntegerOnly: true, SortOrder: 10},
	{Key: UnitShot, Label: "张图片", Kind: UnitKindCount, IntegerOnly: true, SortOrder: 20},
	{Key: UnitRecord, Label: "篇文章", Kind: UnitKindCount, IntegerOnly: true, SortOrder: 30},
	{Key: UnitVideoScript, Label: "条视频脚本", Kind: UnitKindCount, IntegerOnly: true, SortOrder: 40},
	{Key: UnitHour, Label: "小时", Kind: UnitKindDuration, IntegerOnly: false, SortOrder: 90},
}

// unitDefinitionIndex 是 unitDefinitions 的按键索引。
var unitDefinitionIndex = func() map[string]UnitDefinition {
	index := make(map[string]UnitDefinition, len(unitDefinitions))
	for _, definition := range unitDefinitions {
		index[definition.Key] = definition
	}
	return index
}()

// UnitDefinitions 返回全部单位元数据（含旧单位）的副本。
func UnitDefinitions() []UnitDefinition {
	items := make([]UnitDefinition, len(unitDefinitions))
	copy(items, unitDefinitions)
	return items
}

// UnitDefinitionOf 按单位键取元数据；未知单位返回 false。
func UnitDefinitionOf(unit string) (UnitDefinition, bool) {
	definition, ok := unitDefinitionIndex[normalizeEnum(unit)]
	return definition, ok
}

// UnitLabel 返回单位的通用中文名（产品专属文案见 documentUnitLabel）。
func UnitLabel(unit string) string {
	if definition, ok := UnitDefinitionOf(unit); ok {
		return definition.Label
	}
	return unit
}

// UnitIsIntegerOnly 判断单位是否只允许整数（人次/张/篇/条/轮/次）。
func UnitIsIntegerOnly(unit string) bool {
	definition, ok := UnitDefinitionOf(unit)
	return ok && definition.IntegerOnly
}

// gateModeOrDefault 归一化 gate 口径（per_action / per_output），未知值回退 per_output。
//
// 两种口径在「查不查额度」上没有区别（都查）；这个字段只描述计量方式：
// per_action 一次动作 1 人次，per_output 按实际产出数量。回退 per_output 是因为
// 它要求调用方给出具体产出数量，少猜一步就少一次错扣。
func gateModeOrDefault(mode string) string {
	if normalizeEnum(mode) == GateModePerAction {
		return GateModePerAction
	}
	return GateModePerOutput
}

// pricingModelOrDefault 归一化价目模型，未知值回退 legacy。
func pricingModelOrDefault(model string) string {
	if normalizeEnum(model) == CatalogPricingPerUnit {
		return CatalogPricingPerUnit
	}
	return CatalogPricingLegacy
}
