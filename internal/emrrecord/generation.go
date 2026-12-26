package emrrecord

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/freeasyman/lingce-api/internal/emrdiagnosis"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
)

// 生成状态：与 emr_records.status（草稿/需补全/已完成…）分开维护。
// status 描述病历的流转阶段；generation_status 只描述最近一次 AI 生成结果。
const (
	GenerationStatusValid      = "合格"
	GenerationStatusIncomplete = "需补全"
	GenerationStatusFailed     = "生成失败"
)

// 问题清单类型。前端按 severity 区分「必须处理」和「建议补全」。
const (
	GenerationIssueMissingRequired = "missing_required"
	GenerationIssueMissingOptional = "missing_optional"
	GenerationIssueEmptyRequired   = "empty_required"
	GenerationIssueInvalidFormat   = "invalid_format"
	GenerationIssueUnknownField    = "unknown_field"
	GenerationIssueUnresolved      = "unresolved_item"
	GenerationIssueUnparseable     = "unparseable"
	GenerationIssueLLMFailed       = "llm_failed"
	GenerationIssueConfigFailed    = "config_failed"
)

const (
	GenerationIssueSeverityBlocking = "blocking"
	GenerationIssueSeverityWarning  = "warning"
)

// GenerationIssue 是持久化在 emr_records.generation_issues_json 的问题项。
type GenerationIssue struct {
	FieldCode string `json:"field_code,omitempty"`
	FieldName string `json:"field_name,omitempty"`
	Type      string `json:"type"`
	Severity  string `json:"severity"`
	Required  bool   `json:"required,omitempty"`
	Message   string `json:"message"`
}

// emrGenerationResult 是解析/校验后的完整结构：调用方始终可以把它写进 emr_records，
// 不再用 error 拒绝整张病历。
type emrGenerationResult struct {
	Status          string
	WorkingContent  map[string]any
	UnresolvedItems []any
	Issues          []GenerationIssue
	FailureReason   string
}

// generationFailureResult 用于模型调用失败、配置失败、写库前失败等「拿不到可解析结果」的场景。
// 仍然返回一份带全部模板栏位空壳的 WorkingContent，确保可以落一份可编辑占位病历。
func generationFailureResult(template *emrtemplate.PublishedVersionDetail, reason string, issueType string) *emrGenerationResult {
	return &emrGenerationResult{
		Status:          GenerationStatusFailed,
		WorkingContent:  placeholderGenerationContent(template),
		UnresolvedItems: []any{},
		FailureReason:   reason,
		Issues: []GenerationIssue{{
			Type:     issueType,
			Severity: GenerationIssueSeverityBlocking,
			Message:  reason,
		}},
	}
}

// parseAndValidateEMRResult 按创始人原则分级校验：
//   - 缺任何模板栏位：仍保存，状态「需补全」，并在 problem 清单中列出；
//     is_required=true 标记为 blocking，false 标记为 warning（不阻断保存/提交）。
//   - 栏位有值但格式不合法：尽量保留合法部分，记录格式问题；必填栏位降级为「需补全」。
//   - 空返回 / 非 JSON / 缺少 working_content：状态「生成失败」，返回全模板占位内容。
//
// 返回值永不为 nil，也不返回 error；调用方拿到的永远是一份可写入 emr_records 的内容。
func parseAndValidateEMRResult(raw string, template *emrtemplate.PublishedVersionDetail) *emrGenerationResult {
	result := &emrGenerationResult{
		Status:          GenerationStatusValid,
		WorkingContent:  placeholderGenerationContent(template),
		UnresolvedItems: []any{},
	}
	fail := func(reason string, issueType string) *emrGenerationResult {
		result.Status = GenerationStatusFailed
		result.FailureReason = reason
		result.Issues = append(result.Issues, GenerationIssue{
			Type:     issueType,
			Severity: GenerationIssueSeverityBlocking,
			Message:  reason,
		})
		return result
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fail("模型返回内容为空", GenerationIssueUnparseable)
	}
	normalized, extracted := extractGenerationJSON(trimmed)
	if extracted {
		result.Issues = append(result.Issues, GenerationIssue{
			Type:     GenerationIssueInvalidFormat,
			Severity: GenerationIssueSeverityWarning,
			Message:  "模型返回内容包含多余文字，已提取其中的结构化内容",
		})
	}

	var envelope map[string]json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(normalized))
	if err := decoder.Decode(&envelope); err != nil {
		return fail("模型返回内容无法解析为结构化内容", GenerationIssueUnparseable)
	}
	if len(envelope) == 0 {
		return fail("模型返回的结构化内容为空", GenerationIssueUnparseable)
	}

	for key := range envelope {
		if key != "working_content" && key != "unresolved_items" {
			result.Issues = append(result.Issues, GenerationIssue{
				FieldName: "未识别内容",
				Type:      GenerationIssueUnknownField,
				Severity:  GenerationIssueSeverityWarning,
				Message:   "模型返回了未识别的顶层内容（已忽略）",
			})
		}
	}

	workingRaw, ok := envelope["working_content"]
	if !ok || strings.TrimSpace(string(workingRaw)) == "null" {
		return fail("模型返回缺少病历正文内容", GenerationIssueUnparseable)
	}
	var working map[string]any
	if err := json.Unmarshal(workingRaw, &working); err != nil {
		return fail("模型返回的病历正文不是有效内容", GenerationIssueUnparseable)
	}
	if len(working) == 0 {
		return fail("模型返回的病历正文为空", GenerationIssueUnparseable)
	}

	// unresolved_items 是模型自报的待确认项。格式有问题时只记警告，不能因此丢掉整张病历。
	if unresolvedRaw, exists := envelope["unresolved_items"]; exists && strings.TrimSpace(string(unresolvedRaw)) != "null" {
		var parsed []struct {
			FieldCode string `json:"field_code"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(unresolvedRaw, &parsed); err != nil {
			result.Issues = append(result.Issues, GenerationIssue{
				FieldName: "待确认项",
				Type:      GenerationIssueInvalidFormat,
				Severity:  GenerationIssueSeverityWarning,
				Message:   "模型返回的待确认项格式不正确（已忽略）",
			})
		} else {
			allowedSections := sectionLookup(template)
			for _, item := range parsed {
				fieldCode := strings.TrimSpace(item.FieldCode)
				reason := strings.TrimSpace(item.Reason)
				section, allowed := allowedSections[fieldCode]
				if fieldCode == "" {
					result.Issues = append(result.Issues, GenerationIssue{
						FieldName: "待确认项",
						Type:      GenerationIssueInvalidFormat,
						Severity:  GenerationIssueSeverityWarning,
						Message:   "待确认项缺少对应栏位（已忽略）",
					})
					continue
				}
				if !allowed {
					result.Issues = append(result.Issues, GenerationIssue{
						FieldCode: fieldCode,
						FieldName: "模板外栏位",
						Type:      GenerationIssueUnknownField,
						Severity:  GenerationIssueSeverityWarning,
						Message:   "待确认项指向模板之外的栏位（已忽略）",
					})
					continue
				}
				if reason == "" {
					result.Issues = append(result.Issues, GenerationIssue{
						FieldCode: fieldCode,
						FieldName: sectionName(section),
						Type:      GenerationIssueInvalidFormat,
						Severity:  GenerationIssueSeverityWarning,
						Message:   "待确认项缺少待确认原因（已忽略）",
					})
					continue
				}
				result.UnresolvedItems = append(result.UnresolvedItems, map[string]any{
					"field_code": fieldCode,
					"reason":     reason,
				})
				result.Issues = append(result.Issues, GenerationIssue{
					FieldCode: fieldCode,
					FieldName: sectionName(section),
					Type:      GenerationIssueUnresolved,
					Severity:  GenerationIssueSeverityWarning,
					Required:  section != nil && section.IsRequired,
					Message:   localizeGenerationIssueText(reason, template),
				})
			}
		}
	} else {
		result.Issues = append(result.Issues, GenerationIssue{
			FieldName: "待确认项",
			Type:      GenerationIssueInvalidFormat,
			Severity:  GenerationIssueSeverityWarning,
			Message:   "模型返回缺少待确认项（已按无待确认项处理）",
		})
	}

	allowedSections := sectionLookup(template)
	for _, section := range templateSections(template) {
		if section == nil || strings.TrimSpace(section.Code) == "" {
			continue
		}
		code := strings.TrimSpace(section.Code)
		rawValue, exists := working[code]
		if !exists {
			issueType := GenerationIssueMissingOptional
			severity := GenerationIssueSeverityWarning
			if section.IsRequired {
				issueType = GenerationIssueMissingRequired
				severity = GenerationIssueSeverityBlocking
			}
			result.Issues = append(result.Issues, GenerationIssue{
				FieldCode: code,
				FieldName: sectionName(section),
				Type:      issueType,
				Severity:  severity,
				Required:  section.IsRequired,
				Message:   fmt.Sprintf("模型未返回栏位「%s」，已保留空占位", sectionName(section)),
			})
			// 任何模板栏位缺失都标记为「需补全」；is_required 决定严重级别，不阻断保存/提交。
			result.Status = GenerationStatusIncomplete
			continue
		}
		value, formatIssues := normalizeGenerationSectionValue(section, rawValue)
		result.WorkingContent[code] = value
		for _, issue := range formatIssues {
			issue.FieldCode = code
			issue.FieldName = sectionName(section)
			issue.Required = section.IsRequired
			if issue.Severity == "" {
				issue.Severity = GenerationIssueSeverityWarning
			}
			if section.IsRequired {
				issue.Severity = GenerationIssueSeverityBlocking
				result.Status = GenerationStatusIncomplete
			}
			result.Issues = append(result.Issues, issue)
		}
		if section.IsRequired && rawGenerationValueIsEmpty(rawValue) {
			result.Issues = append(result.Issues, GenerationIssue{
				FieldCode: code,
				FieldName: sectionName(section),
				Type:      GenerationIssueEmptyRequired,
				Severity:  GenerationIssueSeverityBlocking,
				Required:  true,
				Message:   fmt.Sprintf("必填栏位「%s」返回为空，需医生补全", sectionName(section)),
			})
			result.Status = GenerationStatusIncomplete
		}
	}

	// 模板之外的栏位不写入 content（避免旧诊断别名等破坏落库契约），只记录问题。
	unknownCodes := make([]string, 0)
	for code := range working {
		if _, ok := allowedSections[code]; !ok {
			unknownCodes = append(unknownCodes, code)
		}
	}
	sort.Strings(unknownCodes)
	for _, code := range unknownCodes {
		result.Issues = append(result.Issues, GenerationIssue{
			FieldCode: code,
			FieldName: "模板外栏位",
			Type:      GenerationIssueUnknownField,
			Severity:  GenerationIssueSeverityWarning,
			Message:   "模型返回了模板之外的栏位（已忽略）",
		})
	}

	for index := range result.Issues {
		result.Issues[index].Message = localizeGenerationIssueText(result.Issues[index].Message, template)
	}

	return result
}

// extractGenerationJSON 兼容 markdown 代码块与模型在 JSON 前后追加解释文本的情况。
func extractGenerationJSON(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "```") {
		lines := strings.Split(trimmed, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
			if strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
				lines = lines[:len(lines)-1]
			}
			trimmed = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, false
	}
	start := strings.Index(trimmed, "{")
	end := strings.LastIndex(trimmed, "}")
	if start >= 0 && end > start {
		candidate := strings.TrimSpace(trimmed[start : end+1])
		if json.Valid([]byte(candidate)) {
			return candidate, true
		}
	}
	return trimmed, false
}

func templateSections(template *emrtemplate.PublishedVersionDetail) []*emrtemplate.Section {
	if template == nil {
		return nil
	}
	return template.Sections
}

func sectionLookup(template *emrtemplate.PublishedVersionDetail) map[string]*emrtemplate.Section {
	sections := templateSections(template)
	out := make(map[string]*emrtemplate.Section, len(sections))
	for _, section := range sections {
		if section == nil {
			continue
		}
		if code := strings.TrimSpace(section.Code); code != "" {
			out[code] = section
		}
	}
	return out
}

func sectionName(section *emrtemplate.Section) string {
	if section == nil {
		return ""
	}
	if name := strings.TrimSpace(section.Name); name != "" {
		return name
	}
	return "未命名栏位"
}

func placeholderGenerationContent(template *emrtemplate.PublishedVersionDetail) map[string]any {
	sections := templateSections(template)
	content := make(map[string]any, len(sections))
	for _, section := range sections {
		if section == nil || strings.TrimSpace(section.Code) == "" {
			continue
		}
		content[strings.TrimSpace(section.Code)] = placeholderSectionValue(section)
	}
	return content
}

func placeholderSectionValue(section *emrtemplate.Section) any {
	if section == nil {
		return ""
	}
	switch section.Code {
	case "diagnosis":
		return map[string]any{"diagnosis_name": "", "icd10_code": "", "basis": ""}
	case "tcm_diagnosis":
		return map[string]any{"diagnosis_name": "", "pattern_name": "", "basis": ""}
	}
	if template, ok := inlineTemplateOf(section); ok {
		return normalizeInlineTemplateValue(nil, template)
	}
	if sectionUsesStructuredContent(section) {
		return map[string]any{}
	}
	return ""
}

func normalizeGenerationSectionValue(section *emrtemplate.Section, value any) (any, []GenerationIssue) {
	if section == nil {
		return value, nil
	}
	if section.Code == "diagnosis" || section.Code == "tcm_diagnosis" {
		if err := emrdiagnosis.ValidateField(section.Code, value); err != nil {
			return placeholderSectionValue(section), []GenerationIssue{{
				Type:     GenerationIssueInvalidFormat,
				Severity: GenerationIssueSeverityWarning,
				Message:  diagnosisValidationIssueMessage(section, err),
			}}
		}
		return value, nil
	}
	if template, ok := inlineTemplateOf(section); ok {
		normalized, warning := normalizeInlineTemplateValueDetailed(value, template)
		issues := []GenerationIssue{}
		if warning != "" {
			issues = append(issues, GenerationIssue{
				Type:     GenerationIssueInvalidFormat,
				Severity: GenerationIssueSeverityWarning,
				Message:  fmt.Sprintf("栏位「%s」%s", sectionName(section), warning),
			})
		}
		return normalized, issues
	}
	if sectionUsesStructuredContent(section) {
		normalized, issues := normalizeGenerationStructuredValue(value, section)
		for index := range issues {
			issues[index].Message = fmt.Sprintf("栏位「%s」%s", sectionName(section), issues[index].Message)
		}
		return normalized, issues
	}
	return formatEMRContentValue(value), nil
}

// normalizeInlineTemplateValueDetailed 在原有拼接逻辑之上补充可解释的格式问题。
func normalizeInlineTemplateValueDetailed(value any, template string) (string, string) {
	segments, defaults := emrtemplate.InlineTemplateSegments(template)
	switch typed := value.(type) {
	case map[string]any:
		raw, ok := typed["slots"]
		if !ok {
			return emrtemplate.AssembleInlineTemplate(segments, defaults, defaults), "该栏位未按固定句式分段填写，已回退默认句式"
		}
		slots, ok := toStringSlice(raw)
		if !ok || len(slots) != len(defaults) {
			return emrtemplate.AssembleInlineTemplate(segments, defaults, defaults), fmt.Sprintf("固定句式的文本槽位数量或格式不符（需要 %d 个），已回退默认句式", len(defaults))
		}
		return emrtemplate.AssembleInlineTemplate(segments, defaults, slots), ""
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed != "" && inlineTextMatchesTemplate(segments, trimmed) {
			return trimmed, ""
		}
		return emrtemplate.AssembleInlineTemplate(segments, defaults, defaults), "固定句式内容与模板不一致，已回退默认句式"
	default:
		return emrtemplate.AssembleInlineTemplate(segments, defaults, defaults), "固定句式栏位格式无法识别，已回退默认句式"
	}
}

// normalizeGenerationStructuredValue 宽松版结构化校验：合法子字段保留，非法/未定义子字段跳过并记问题。
func normalizeGenerationStructuredValue(value any, section *emrtemplate.Section) (map[string]any, []GenerationIssue) {
	object, ok := value.(map[string]any)
	if !ok {
		return map[string]any{}, []GenerationIssue{{
			Type:     GenerationIssueInvalidFormat,
			Severity: GenerationIssueSeverityWarning,
			Message:  "结构化栏位的内容格式不正确，已保留空内容",
		}}
	}
	allowed := make(map[string]struct{})
	collectStructuredKeys(section.Structure, allowed)
	groupKeys := make(map[string]map[string]struct{})
	for group, definition := range section.Structure {
		children := make(map[string]struct{})
		collectStructuredKeys(definition, children)
		if len(children) > 0 {
			groupKeys[group] = children
		}
	}
	allowed["text"] = struct{}{}

	result := make(map[string]any, len(object))
	issues := make([]GenerationIssue, 0)
	for key, item := range object {
		if _, ok := allowed[key]; ok {
			result[key] = normalizeStructuredEMRValue(item)
			continue
		}
		children, isGroup := groupKeys[key]
		if !isGroup {
			issues = append(issues, GenerationIssue{
				Type:     GenerationIssueInvalidFormat,
				Severity: GenerationIssueSeverityWarning,
				Message:  "包含未定义子字段（已忽略）",
			})
			continue
		}
		// 物理检查等结构化栏位允许用空字符串表示「整组无信息」，与严格校验保持一致。
		if text, ok := item.(string); ok && strings.TrimSpace(text) == "" {
			continue
		}
		objects := make([]map[string]any, 0, 1)
		switch typed := item.(type) {
		case map[string]any:
			objects = append(objects, typed)
		case []any:
			valid := true
			for _, entry := range typed {
				child, ok := entry.(map[string]any)
				if !ok {
					valid = false
					break
				}
				objects = append(objects, child)
			}
			if !valid {
				issues = append(issues, GenerationIssue{
					Type:     GenerationIssueInvalidFormat,
					Severity: GenerationIssueSeverityWarning,
					Message:  "结构化分组必须是对象或对象数组（已忽略）",
				})
				continue
			}
		default:
			issues = append(issues, GenerationIssue{
				Type:     GenerationIssueInvalidFormat,
				Severity: GenerationIssueSeverityWarning,
				Message:  "结构化分组必须是对象或对象数组（已忽略）",
			})
			continue
		}
		for _, child := range objects {
			for childKey, childValue := range child {
				if _, ok := children[childKey]; !ok {
					issues = append(issues, GenerationIssue{
						FieldCode: section.Code,
						Type:      GenerationIssueInvalidFormat,
						Severity:  GenerationIssueSeverityWarning,
						Message:   "结构化分组包含未定义子字段（已忽略）",
					})
					continue
				}
				result[childKey] = normalizeStructuredEMRValue(childValue)
			}
		}
	}
	return result, issues
}

// workingContentHasActualValue 判断一份工作稿正文是否包含实际栏位内容。
// 空对象、只有空字符串/空数组/空结构体的占位草稿，以及内容与当前模板占位
// 完全一致的草稿，都视为「尚无正文」；这样重新生成时才能用完整结果覆盖
// 空草稿，而不会误把占位当成医生正文保护起来。固定句式栏位的占位可能包含
// 模板自带的固定文字（如「无」「术前检查」），所以必须以模板占位为基准比较。
func workingContentHasActualValue(content map[string]any, placeholderContent map[string]any) bool {
	for key, value := range content {
		if placeholderValue, ok := placeholderContent[key]; ok && reflect.DeepEqual(value, placeholderValue) {
			continue
		}
		if rawGenerationValueIsEmpty(value) {
			continue
		}
		return true
	}
	return false
}

// shouldPreserveExistingWorkingContent 判断本次 AI 结果是否应保留已有正文：
// 只有「已有实际正文」且「本次结果不是合格」时保留；合格结果正常覆盖。
func shouldPreserveExistingWorkingContent(generationStatus string, existingContent, placeholderContent map[string]any) bool {
	if generationStatus == GenerationStatusValid {
		return false
	}
	return workingContentHasActualValue(existingContent, placeholderContent)
}

// rawGenerationValueIsEmpty 判断模型返回的原始栏位是否等价于空值。
// 结构化诊断对象的所有字符串都为空时也算空。
func rawGenerationValueIsEmpty(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(typed) == ""
	case []any:
		if len(typed) == 0 {
			return true
		}
		for _, item := range typed {
			if !rawGenerationValueIsEmpty(item) {
				return false
			}
		}
		return true
	case map[string]any:
		if len(typed) == 0 {
			return true
		}
		if slots, ok := typed["slots"]; ok {
			return rawGenerationValueIsEmpty(slots)
		}
		for _, item := range typed {
			if !rawGenerationValueIsEmpty(item) {
				return false
			}
		}
		return true
	default:
		return strings.TrimSpace(fmt.Sprint(value)) == ""
	}
}

// diagnosisValidationIssueMessage 把 emrdiagnosis 返回的结构键错误翻译成医生可读的中文，
// 避免问题清单直接暴露 diagnosis、items 等内部键名。
func diagnosisValidationIssueMessage(section *emrtemplate.Section, err error) string {
	return fmt.Sprintf("栏位「%s」%s，已保留空诊断", sectionName(section), diagnosisValidationDetail(err))
}

// diagnosisValidationDetail 只翻译 emrdiagnosis 的固定错误类型，不透传带内部键名的原始错误。
func diagnosisValidationDetail(err error) string {
	if err == nil {
		return "诊断内容格式不正确"
	}
	switch {
	case strings.Contains(err.Error(), "不允许字段"):
		return "不允许附加子项"
	case strings.Contains(err.Error(), "必须是结构化对象"):
		return "必须是结构化内容"
	default:
		return "诊断内容格式不正确"
	}
}

// localizeGenerationIssueText 把模型自由文本中可能带回的栏位编码、内部键名替换成中文，
// 保证问题清单的 message 不出现英文字段码。
func localizeGenerationIssueText(text string, template *emrtemplate.PublishedVersionDetail) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	labels := map[string]string{
		"working_content":  "病历正文",
		"unresolved_items": "待确认项",
		"field_code":       "栏位信息",
		"diagnosis_name":   "诊断名称",
		"icd10_code":       "疾病编码",
		"pattern_name":     "证候名称",
		"slots":            "文本槽位",
		"items":            "子项",
		"reason":           "原因",
		"diagnosis":        "诊断",
		"tcm_diagnosis":    "中医诊断",
		"JSON":             "结构化数据",
		"json":             "结构化数据",
	}
	for _, section := range templateSections(template) {
		code := strings.TrimSpace(section.Code)
		name := strings.TrimSpace(section.Name)
		if code != "" && name != "" {
			labels[code] = name
		}
	}
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) > len(keys[j])
		}
		return keys[i] < keys[j]
	})
	for _, key := range keys {
		text = strings.ReplaceAll(text, key, labels[key])
	}
	return text
}

var (
	legacyDiagnosisInvalidPattern        = regexp.MustCompile(`^栏位「([^」]+)」诊断结构无效：.*，已保留空诊断$`)
	legacySlotsCountPattern              = regexp.MustCompile(`固定句式 slots 数量或类型不符（需要 (\d+) 个文本槽位），已回退默认句式`)
	legacyUnresolvedIndexPattern         = regexp.MustCompile(`unresolved_items\[(\d+)\]`)
	legacyUnresolvedOutsidePattern       = regexp.MustCompile(`^unresolved_items\[(\d+)\] 包含模板之外的栏位：.*（已忽略）$`)
	legacyUnresolvedMissingFieldPattern  = regexp.MustCompile(`^unresolved_items\[(\d+)\] 缺少 field_code（已忽略）$`)
	legacyUnresolvedMissingReasonPattern = regexp.MustCompile(`^unresolved_items\[(\d+)\] 缺少 reason（已忽略）$`)
	legacyQuotedKeyPattern               = regexp.MustCompile(`"[A-Za-z][A-Za-z0-9_]*"`)
	legacyParenCodePattern               = regexp.MustCompile(`\s*[（(][A-Za-z][A-Za-z0-9_]*[）)]`)
	legacySnakeCodePattern               = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)
	legacyMultipleSpacesPattern          = regexp.MustCompile(`[ \t]{2,}`)
)

// normalizeLegacyGenerationIssueCopy 兼容历史已落库的问题文案与失败原因：读取时只做展示层中文化，
// 不回写数据库，确保旧病历（如生产 2784）也不必重新生成即可隐藏字段码和英文键。
func normalizeLegacyGenerationIssueCopy(message string) string {
	text := strings.TrimSpace(message)
	if text == "" {
		return text
	}
	if matches := legacyDiagnosisInvalidPattern.FindStringSubmatch(text); len(matches) == 2 {
		detail := "诊断内容格式不正确"
		switch {
		case strings.Contains(text, "不允许字段"):
			detail = "不允许附加子项"
		case strings.Contains(text, "必须是结构化对象"):
			detail = "必须是结构化内容"
		}
		text = fmt.Sprintf("栏位「%s」%s，已保留空诊断", matches[1], detail)
	}
	text = legacySlotsCountPattern.ReplaceAllString(text, "固定句式的文本槽位数量或格式不符（需要 $1 个），已回退默认句式")
	text = legacyUnresolvedOutsidePattern.ReplaceAllString(text, "待确认项指向模板之外的栏位（已忽略）")
	text = legacyUnresolvedMissingFieldPattern.ReplaceAllString(text, "待确认项缺少对应栏位（已忽略）")
	text = legacyUnresolvedMissingReasonPattern.ReplaceAllString(text, "待确认项缺少待确认原因（已忽略）")
	for _, rewrite := range []struct{ prefix, replacement string }{
		{"加载电子病历模型配置失败：", "加载电子病历模型配置失败，请稍后重试或联系管理员"},
		{"调用模型网关失败：", "调用模型服务失败，请稍后重试或联系管理员"},
		{"LLM 网关返回为空", "模型服务返回为空"},
		{"模型返回了未识别的顶层字段：", "模型返回了未识别的顶层内容（已忽略）"},
		{"模型返回了模板之外的栏位：", "模型返回了模板之外的栏位（已忽略）"},
		{"unresolved_items 必须是对象数组", "模型返回的待确认项格式不正确（已忽略）"},
		{"模型返回缺少 unresolved_items", "模型返回缺少待确认项（已按无待确认项处理）"},
		{"模型返回缺少 working_content", "模型返回缺少病历正文内容"},
		{"working_content 不是合法 JSON 对象", "模型返回的病历正文不是有效内容"},
		{"模型返回的 working_content 为空", "模型返回的病历正文为空"},
		{"模型返回的 JSON 对象为空", "模型返回的结构化内容为空"},
		{"模型返回不是合法 JSON", "模型返回内容无法解析为结构化内容"},
		{"模型输出包含 JSON 之外的文本", "模型返回内容包含多余文字，已提取其中的结构化内容"},
		{"固定句式栏位必须返回", "该栏位未按固定句式分段填写，已回退默认句式"},
		{"结构化栏位必须返回 JSON 对象", "结构化栏位的内容格式不正确，已保留空内容"},
	} {
		if strings.HasPrefix(text, rewrite.prefix) {
			text = rewrite.replacement
			break
		}
	}
	text = legacyUnresolvedIndexPattern.ReplaceAllString(text, "待确认项")
	text = legacyQuotedKeyPattern.ReplaceAllString(text, "")
	text = legacyParenCodePattern.ReplaceAllString(text, "")
	for _, pair := range []struct{ from, to string }{
		{"working_content", "病历正文"},
		{"unresolved_items", "待确认项"},
		{"tcm_diagnosis", "中医诊断"},
		{"diagnosis_name", "诊断名称"},
		{"icd10_code", "疾病编码"},
		{"pattern_name", "证候名称"},
		{"field_code", "栏位信息"},
		{"slots", "文本槽位"},
		{"items", "子项"},
		{"reason", "原因"},
		{"diagnosis", "诊断"},
		{"JSON", "结构化数据"},
		{"json", "结构化数据"},
	} {
		text = strings.ReplaceAll(text, pair.from, pair.to)
	}
	text = legacySnakeCodePattern.ReplaceAllString(text, "")
	text = legacyMultipleSpacesPattern.ReplaceAllString(text, " ")
	return strings.TrimSpace(text)
}

func decodeGenerationIssues(raw []byte) []GenerationIssue {
	if len(raw) == 0 {
		return nil
	}
	var issues []GenerationIssue
	if err := json.Unmarshal(raw, &issues); err != nil {
		return nil
	}
	for index := range issues {
		issues[index].Message = normalizeLegacyGenerationIssueCopy(issues[index].Message)
	}
	return issues
}
