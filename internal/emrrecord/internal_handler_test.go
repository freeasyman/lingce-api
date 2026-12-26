package emrrecord

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrtemplate"
)

func TestParseAndValidateEMRResult(t *testing.T) {
	template := &emrtemplate.PublishedVersionDetail{
		Sections: []*emrtemplate.Section{
			{Code: "chief_complaint", Name: "主诉", IsRequired: true},
			{Code: "diagnosis", Name: "西医诊断", IsRequired: true, InputType: "结构化内容", Structure: map[string]any{"items": []any{"diagnosis_name", "icd10_code", "basis"}}},
		},
	}

	t.Run("accepts complete fenced JSON", func(t *testing.T) {
		result := parseAndValidateEMRResult("```json\n{\n  \"working_content\": {\"chief_complaint\": \"咳嗽\", \"diagnosis\": {\"diagnosis_name\": \"待明确\", \"icd10_code\": \"\", \"basis\": \"\"}},\n  \"unresolved_items\": [{\"field_code\": \"diagnosis\", \"reason\": \"诊断需要医生核对\"}]\n}\n```", template)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q; issues=%#v", result.Status, GenerationStatusValid, result.Issues)
		}
		if result.WorkingContent["chief_complaint"] != "咳嗽" {
			t.Fatalf("unexpected chief complaint: %#v", result.WorkingContent["chief_complaint"])
		}
		if len(result.UnresolvedItems) != 1 {
			t.Fatalf("unexpected unresolved item count: %d", len(result.UnresolvedItems))
		}
	})

	t.Run("records legacy diagnosis aliases instead of rejecting the record", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽","diagnosis":{"text":"咳嗽"}},"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusIncomplete {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusIncomplete)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool { return strings.Contains(issue.Message, "不允许附加子项") }) {
			t.Fatalf("expected legacy diagnosis issue, got %#v", result.Issues)
		}
		diagnosis, ok := result.WorkingContent["diagnosis"].(map[string]any)
		if !ok || diagnosis["diagnosis_name"] != "" {
			t.Fatalf("invalid diagnosis must be replaced by empty diagnosis: %#v", result.WorkingContent["diagnosis"])
		}
	})

	t.Run("missing required template field is saved as incomplete with issue", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽"},"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusIncomplete {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusIncomplete)
		}
		if _, ok := result.WorkingContent["diagnosis"]; !ok {
			t.Fatalf("missing diagnosis must still be present as placeholder: %#v", result.WorkingContent)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return issue.FieldCode == "diagnosis" && issue.Type == GenerationIssueMissingRequired && issue.Severity == GenerationIssueSeverityBlocking
		}) {
			t.Fatalf("expected missing required diagnosis issue, got %#v", result.Issues)
		}
	})

	t.Run("missing optional template field is saved as incomplete with warning issue", func(t *testing.T) {
		optionalTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "chief_complaint", Name: "主诉", IsRequired: true},
			{Code: "surgery_injury_site", Name: "受伤/发病部位", IsRequired: false},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽"},"unresolved_items":[]}`, optionalTemplate)
		if result.Status != GenerationStatusIncomplete {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusIncomplete)
		}
		if result.WorkingContent["surgery_injury_site"] != "" {
			t.Fatalf("optional missing field must be empty placeholder: %#v", result.WorkingContent["surgery_injury_site"])
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return issue.FieldCode == "surgery_injury_site" && issue.Type == GenerationIssueMissingOptional && issue.Severity == GenerationIssueSeverityWarning
		}) {
			t.Fatalf("expected missing optional issue, got %#v", result.Issues)
		}
	})

	t.Run("unknown template field is ignored with warning", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽","diagnosis":{"diagnosis_name":"咳嗽","icd10_code":"","basis":""},"unknown":"不允许"},"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q; issues=%#v", result.Status, GenerationStatusValid, result.Issues)
		}
		if _, ok := result.WorkingContent["unknown"]; ok {
			t.Fatalf("unknown field must not be saved: %#v", result.WorkingContent)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return issue.FieldCode == "unknown" && issue.Type == GenerationIssueUnknownField
		}) {
			t.Fatalf("expected unknown field warning, got %#v", result.Issues)
		}
	})

	t.Run("string unresolved items become format warnings", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽","diagnosis":{"diagnosis_name":"咳嗽","icd10_code":"","basis":""}},"unresolved_items":["诊断需要核对"]}`, template)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q; issues=%#v", result.Status, GenerationStatusValid, result.Issues)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return strings.Contains(issue.Message, "待确认项格式不正确")
		}) {
			t.Fatalf("expected unresolved shape warning, got %#v", result.Issues)
		}
	})

	t.Run("unresolved item without reason becomes warning and is skipped", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽","diagnosis":{"diagnosis_name":"咳嗽","icd10_code":"","basis":""}},"unresolved_items":[{"field_code":"diagnosis"}]}`, template)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusValid)
		}
		if len(result.UnresolvedItems) != 0 {
			t.Fatalf("malformed unresolved item must be skipped: %#v", result.UnresolvedItems)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool { return strings.Contains(issue.Message, "缺少待确认原因") }) {
			t.Fatalf("expected unresolved reason warning, got %#v", result.Issues)
		}
	})

	t.Run("empty response creates failed placeholder with all template fields", func(t *testing.T) {
		result := parseAndValidateEMRResult("   ", template)
		if result.Status != GenerationStatusFailed {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusFailed)
		}
		if result.FailureReason == "" {
			t.Fatal("failed result must carry failure reason")
		}
		if _, ok := result.WorkingContent["chief_complaint"]; !ok {
			t.Fatalf("placeholder must contain chief_complaint: %#v", result.WorkingContent)
		}
		if _, ok := result.WorkingContent["diagnosis"]; !ok {
			t.Fatalf("placeholder must contain diagnosis: %#v", result.WorkingContent)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool { return issue.Type == GenerationIssueUnparseable }) {
			t.Fatalf("expected unparseable issue, got %#v", result.Issues)
		}
	})

	t.Run("non JSON response creates failed placeholder", func(t *testing.T) {
		result := parseAndValidateEMRResult("医生：您好，今天感觉怎么样？", template)
		if result.Status != GenerationStatusFailed {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusFailed)
		}
		if !strings.Contains(result.FailureReason, "无法解析") {
			t.Fatalf("failure reason = %q", result.FailureReason)
		}
		if len(result.WorkingContent) != len(template.Sections) {
			t.Fatalf("placeholder fields = %d, want %d", len(result.WorkingContent), len(template.Sections))
		}
	})

	t.Run("JSON with trailing text is salvaged", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽","diagnosis":{"diagnosis_name":"咳嗽","icd10_code":"","basis":""}},"unresolved_items":[]} 以上是结果`, template)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q; issues=%#v", result.Status, GenerationStatusValid, result.Issues)
		}
		if result.WorkingContent["chief_complaint"] != "咳嗽" {
			t.Fatalf("extracted content = %#v", result.WorkingContent)
		}
	})

	t.Run("empty working_content is generation failure", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{},"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusFailed {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusFailed)
		}
	})

	t.Run("missing working_content is generation failure", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusFailed {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusFailed)
		}
	})

	t.Run("preserves structured physical exam object", func(t *testing.T) {
		examTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "physical_exam", InputType: "结构化内容", Structure: map[string]any{"vitals": []any{"temperature"}, "metrics": []any{"height"}}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"physical_exam":{"temperature":"45","height":"160","text":"脉象提示气虚"}},"unresolved_items":[]}`, examTemplate)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q; issues=%#v", result.Status, result.Issues)
		}
		value, ok := result.WorkingContent["physical_exam"].(map[string]any)
		if !ok || value["temperature"] != "45" || value["height"] != "160" || value["text"] != "脉象提示气虚" {
			t.Fatalf("unexpected structured physical exam: %#v", result.WorkingContent["physical_exam"])
		}
	})

	t.Run("unknown structured subfield is skipped with warning", func(t *testing.T) {
		examTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "physical_exam", InputType: "结构化内容", Structure: map[string]any{"vitals": []any{"temperature"}}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"physical_exam":{"temperature":"36.5","unknown":"x"}},"unresolved_items":[]}`, examTemplate)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusValid)
		}
		value := result.WorkingContent["physical_exam"].(map[string]any)
		if value["temperature"] != "36.5" {
			t.Fatalf("valid subfield must be kept: %#v", value)
		}
		if _, ok := value["unknown"]; ok {
			t.Fatalf("unknown subfield must be dropped: %#v", value)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool { return strings.Contains(issue.Message, "未定义子字段") }) {
			t.Fatalf("expected unknown subfield issue, got %#v", result.Issues)
		}
	})

	t.Run("flattens grouped structured physical exam object", func(t *testing.T) {
		examTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "physical_exam", InputType: "结构化内容", Structure: map[string]any{
				"vitals":     []any{"temperature", "blood_pressure"},
				"metrics":    []any{"height", "weight", "bmi"},
				"text_items": []any{"general_exam", "positive_findings"},
			}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"physical_exam":{"vitals":{"temperature":"36.5","blood_pressure":"120/80"},"metrics":{"height":"170"},"text_items":{"general_exam":"精神可"}}},"unresolved_items":[]}`, examTemplate)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q; issues=%#v", result.Status, result.Issues)
		}
		value, ok := result.WorkingContent["physical_exam"].(map[string]any)
		if !ok || value["temperature"] != "36.5" || value["blood_pressure"] != "120/80" || value["height"] != "170" || value["general_exam"] != "精神可" {
			t.Fatalf("unexpected flattened physical exam: %#v", result.WorkingContent["physical_exam"])
		}
	})

	t.Run("accepts empty physical exam groups as empty objects", func(t *testing.T) {
		examTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "physical_exam", InputType: "结构化内容", Structure: map[string]any{
				"vitals": []any{"temperature"}, "metrics": []any{"height"}, "text_items": []any{"general_exam"},
			}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"physical_exam":{"vitals":"","metrics":"","text_items":""}},"unresolved_items":[]}`, examTemplate)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q; issues=%#v", result.Status, result.Issues)
		}
		value := result.WorkingContent["physical_exam"].(map[string]any)
		if len(value) != 0 {
			t.Fatalf("empty groups must not introduce observations: %#v", value)
		}
	})

	t.Run("malformed populated physical exam group is skipped with warning", func(t *testing.T) {
		examTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "physical_exam", InputType: "结构化内容", Structure: map[string]any{"metrics": []any{"height"}}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{"physical_exam":{"metrics":"170"}},"unresolved_items":[]}`, examTemplate)
		if result.Status != GenerationStatusValid {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusValid)
		}
		if len(result.WorkingContent["physical_exam"].(map[string]any)) != 0 {
			t.Fatalf("malformed group must be ignored: %#v", result.WorkingContent["physical_exam"])
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return strings.Contains(issue.Message, "必须是对象或对象数组")
		}) {
			t.Fatalf("expected malformed group issue, got %#v", result.Issues)
		}
	})

	t.Run("inline template missing field keeps template default sentence", func(t *testing.T) {
		inlineTemplate := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "surgery_injury_site", Name: "受伤/发病部位", InputType: "固定句式", Structure: map[string]any{"template": "受伤/发病部位（　）"}},
		}}
		result := parseAndValidateEMRResult(`{"working_content":{},"unresolved_items":[]}`, inlineTemplate)
		if result.Status != GenerationStatusFailed {
			// empty working_content is a failed generation; use a present other field to test inline default
			t.Fatalf("unexpected status %q", result.Status)
		}
		inlineTemplate2 := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
			{Code: "chief_complaint", Name: "主诉", IsRequired: true},
			{Code: "surgery_injury_site", Name: "受伤/发病部位", InputType: "固定句式", Structure: map[string]any{"template": "受伤/发病部位（　）"}},
		}}
		result = parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"咳嗽"},"unresolved_items":[]}`, inlineTemplate2)
		if result.Status != GenerationStatusIncomplete {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusIncomplete)
		}
		if result.WorkingContent["surgery_injury_site"] != "受伤/发病部位　" {
			t.Fatalf("inline default = %#v", result.WorkingContent["surgery_injury_site"])
		}
	})

	t.Run("required present but empty is marked incomplete", func(t *testing.T) {
		result := parseAndValidateEMRResult(`{"working_content":{"chief_complaint":"","diagnosis":{"diagnosis_name":"","icd10_code":"","basis":""}},"unresolved_items":[]}`, template)
		if result.Status != GenerationStatusIncomplete {
			t.Fatalf("status = %q, want %q", result.Status, GenerationStatusIncomplete)
		}
		if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
			return issue.FieldCode == "chief_complaint" && issue.Type == GenerationIssueEmptyRequired
		}) {
			t.Fatalf("expected empty required issue, got %#v", result.Issues)
		}
	})
}

func TestGenerationIssueCopyHasNoEnglishFieldCodes(t *testing.T) {
	template := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{
		{Code: "chief_complaint", Name: "主诉", IsRequired: true},
		{Code: "diagnosis", Name: "西医诊断", IsRequired: true},
		{Code: "surgery_injury_site", Name: "受伤/发病部位"},
		{Code: "surgery_wound", Name: "伤口情况", InputType: "固定句式", Structure: map[string]any{"template": "伤口情况（　）"}},
		{Code: "physical_exam", Name: "体格检查", InputType: "结构化内容", Structure: map[string]any{"vitals": []any{"temperature"}}},
	}}
	result := parseAndValidateEMRResult(`{
		"working_content": {
			"chief_complaint": "",
			"diagnosis": {"items": ["x"]},
			"surgery_wound": {"bad": "shape"},
			"physical_exam": {"vitals": "170", "unknown": "x"},
			"template_outside": "x"
		},
		"unresolved_items": [
			{"reason": "需确认"},
			{"field_code": "not_in_template", "reason": "需确认"},
			{"field_code": "surgery_injury_site", "reason": "surgery_injury_site 需要医生确认"},
			{"field_code": "surgery_wound"}
		],
		"extra_top": 1
	}`, template)
	if len(result.Issues) == 0 {
		t.Fatal("expected generation issues")
	}
	asciiLetter := regexp.MustCompile(`[A-Za-z]`)
	for _, issue := range result.Issues {
		if asciiLetter.MatchString(issue.Message) {
			t.Fatalf("issue message contains English field code or key: %#v", issue)
		}
		if asciiLetter.MatchString(issue.FieldName) {
			t.Fatalf("issue field name contains English field code: %#v", issue)
		}
	}
	// 展示文案中文化，但落库字段编码保持不变，供模板和业务逻辑继续使用。
	if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
		return issue.FieldCode == "surgery_injury_site" && issue.FieldName == "受伤/发病部位"
	}) {
		t.Fatalf("expected true field code to be preserved for internal use, got %#v", result.Issues)
	}
	if !hasGenerationIssue(result.Issues, func(issue GenerationIssue) bool {
		return issue.Message == "受伤/发病部位 需要医生确认"
	}) {
		t.Fatalf("expected unresolved reason field code to be localized, got %#v", result.Issues)
	}
}

func TestGenerationFailureReasonHasNoEnglishFieldCodes(t *testing.T) {
	template := &emrtemplate.PublishedVersionDetail{Sections: []*emrtemplate.Section{{Code: "chief_complaint", Name: "主诉", IsRequired: true}}}
	result := parseAndValidateEMRResult("不是结构化内容", template)
	if result.Status != GenerationStatusFailed {
		t.Fatalf("status = %q, want %q", result.Status, GenerationStatusFailed)
	}
	asciiLetter := regexp.MustCompile(`[A-Za-z]`)
	if asciiLetter.MatchString(result.FailureReason) {
		t.Fatalf("failure reason contains English technical terms: %q", result.FailureReason)
	}
	for _, issue := range result.Issues {
		if asciiLetter.MatchString(issue.Message) {
			t.Fatalf("failure issue contains English technical terms: %#v", issue)
		}
	}
}

func TestDecodeGenerationIssuesNormalizesLegacyCopy(t *testing.T) {
	raw := []byte(`[
		{"field_code":"diagnosis","field_name":"西医诊断","type":"invalid_format","severity":"warning","message":"栏位「西医诊断」诊断结构无效：diagnosis 不允许字段 items，已保留空诊断"},
		{"field_code":"surgery_injury_site","field_name":"受伤/发病部位","type":"missing_optional","severity":"warning","message":"模型未返回栏位「受伤/发病部位」(surgery_injury_site)，已保留空占位"},
		{"type":"invalid_format","severity":"warning","message":"unresolved_items[0] 缺少 field_code（已忽略）"},
		{"type":"invalid_format","severity":"warning","message":"unresolved_items[0] 包含模板之外的栏位：unknown_field（已忽略）"},
		{"type":"invalid_format","severity":"warning","message":"模型输出包含 JSON 之外的文本，已提取 JSON 对象"},
		{"type":"unknown_field","severity":"warning","message":"模型返回了未识别的顶层字段：foo（已忽略）"},
		{"type":"invalid_format","severity":"warning","message":"固定句式 slots 数量或类型不符（需要 1 个文本槽位），已回退默认句式"}
	]`)
	issues := decodeGenerationIssues(raw)
	if len(issues) == 0 {
		t.Fatal("expected decoded issues")
	}
	asciiLetter := regexp.MustCompile(`[A-Za-z]`)
	for _, issue := range issues {
		if asciiLetter.MatchString(issue.Message) {
			t.Fatalf("legacy issue message still contains English field code or key: %#v", issue)
		}
	}
	if issues[0].Message != "栏位「西医诊断」不允许附加子项，已保留空诊断" {
		t.Fatalf("legacy diagnosis message = %q", issues[0].Message)
	}
	if issues[1].Message != "模型未返回栏位「受伤/发病部位」，已保留空占位" {
		t.Fatalf("legacy missing-field message = %q", issues[1].Message)
	}
	if issues[2].Message != "待确认项缺少对应栏位（已忽略）" {
		t.Fatalf("legacy unresolved message = %q", issues[2].Message)
	}
	if issues[6].Message != "固定句式的文本槽位数量或格式不符（需要 1 个），已回退默认句式" {
		t.Fatalf("legacy slots message = %q", issues[6].Message)
	}
}

func TestNormalizeLegacyGenerationFailureReasons(t *testing.T) {
	cases := map[string]string{
		"加载电子病历模型配置失败：database pool is not configured": "加载电子病历模型配置失败，请稍后重试或联系管理员",
		"调用模型网关失败：timeout":                             "调用模型服务失败，请稍后重试或联系管理员",
		"LLM 网关返回为空":                                   "模型服务返回为空",
	}
	asciiLetter := regexp.MustCompile(`[A-Za-z]`)
	for input, want := range cases {
		got := normalizeLegacyGenerationIssueCopy(input)
		if got != want {
			t.Fatalf("normalize(%q) = %q, want %q", input, got, want)
		}
		if asciiLetter.MatchString(got) {
			t.Fatalf("normalized failure reason contains English: %q", got)
		}
	}
}

func hasGenerationIssue(issues []GenerationIssue, match func(GenerationIssue) bool) bool {
	for _, issue := range issues {
		if match(issue) {
			return true
		}
	}
	return false
}

func TestRenderPromptUsesGenerationRequirementsOnly(t *testing.T) {
	specialty := "中医"
	template := &emrtemplate.PublishedVersionDetail{
		Version: &emrtemplate.TemplateVersion{
			TemplateCode:    "tcm",
			Name:            "中医门诊病历",
			VersionNo:       "1.0",
			DocumentType:    "门诊病历",
			VisitType:       "通用",
			SpecialtyModule: &specialty,
		},
		Sections: []*emrtemplate.Section{
			{
				ID:                "field-id-should-not-appear",
				TemplateVersionID: "template-id-should-not-appear",
				Code:              "tcm_treatment_principle",
				Name:              "治法",
				InputType:         "长文本",
				DisplayOrder:      400,
				Description:       "tcm_treatment_principle：治法\n\n质量要求：\n\n- 记录医生明确提出的治疗原则。\n- 不得根据诊断自动生成治法。\n\n病历生成要求：\n\n- 只记录医生明确说出的治法。\n- 不根据辨证自动补写治疗原则。\n\n可执行检查类型：非空、语义、栏位关系\n\n本栏位相关的多栏位联合质量要求：\n\n### 中医联合要求\n\n判断方式：大模型语义判断",
			},
		},
	}
	prompt := renderPrompt("{{template}}\n---\n{{template_fields}}\n---\n{{patient_context}}\n---\n{{encounter_context}}\n---\n{{transcript}}", EmrWorkerRequest{
		TenantID:          5,
		RecordingID:       1708,
		EncounterID:       37,
		EmployeeID:        104,
		DoctorName:        "胡欣",
		CustomerID:        8831,
		CustomerName:      "患者",
		RecordedAt:        time.Date(2026, 5, 28, 13, 34, 30, 0, time.UTC).Format(time.RFC3339),
		CleanedTranscript: "医生：热就是胃热。",
	}, map[string]any{"medical_department_code": "tcm"}, template)

	mustContain := []string{
		"模板编码：tcm",
		"【tcm_treatment_principle】治法",
		"病历生成要求：",
		"只记录医生明确说出的治法",
		"医生：热就是胃热。",
	}
	for _, expected := range mustContain {
		if !strings.Contains(prompt, expected) {
			t.Fatalf("expected prompt to contain %q\nprompt:\n%s", expected, prompt)
		}
	}

	structuredTemplate := &emrtemplate.PublishedVersionDetail{
		Version: template.Version,
		Sections: []*emrtemplate.Section{{
			Code: "physical_exam", Name: "体格检查", InputType: "结构化内容",
			Structure: map[string]any{"vitals": []any{"temperature", "blood_pressure"}, "metrics": []any{"height", "weight"}},
		}},
	}
	structuredPrompt := renderPrompt("{{template_fields}}", EmrWorkerRequest{}, map[string]any{}, structuredTemplate)
	if !strings.Contains(structuredPrompt, "结构化字段定义") || !strings.Contains(structuredPrompt, "temperature") {
		t.Fatalf("expected structured field definition in prompt: %s", structuredPrompt)
	}
	mustNotContain := []string{
		"field-id-should-not-appear",
		"template-id-should-not-appear",
		"DisplayOrder",
		"display_order",
		"质量要求",
		"可执行检查类型",
		"多栏位联合质量要求",
		"判断方式",
		"不得根据诊断自动生成治法",
	}
	for _, forbidden := range mustNotContain {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("expected prompt not to contain %q\nprompt:\n%s", forbidden, prompt)
		}
	}
}

func TestRenderGenerationFieldSpecsIncludesDiagnosisRequirements(t *testing.T) {
	tests := []struct {
		code string
		want string
	}{
		{"diagnosis", "医生明确说出疾病名称、病理状态、分级结论或诊断判断时必须提取"},
		{"tcm_diagnosis", "医生明确说出病名或证候时必须提取"},
	}
	for _, tc := range tests {
		got := renderGenerationFieldSpecs([]*emrtemplate.Section{{Code: tc.code, Name: tc.code, Description: "病历生成要求：\n- 模板字段要求"}})
		if !strings.Contains(got, tc.want) {
			t.Fatalf("%s prompt missing diagnosis extraction requirement %q: %s", tc.code, tc.want, got)
		}
	}
}

func TestExtractGenerationRequirements(t *testing.T) {
	description := "主诉\n\n质量要求：\n- 不进入生成\n\n病历生成要求：\n\n- 第一条\n- 第二条\n\n可执行检查类型：非空\n\n本栏位相关的多栏位联合质量要求：\n不进入生成"
	got := extractGenerationRequirements(description)
	if got != "- 第一条\n- 第二条" {
		t.Fatalf("unexpected requirements: %q", got)
	}
	if extractGenerationRequirements("没有生成要求") != "" {
		t.Fatalf("expected empty requirement")
	}
}

// 回归：已有正文的判断只认实际栏位内容，空对象/占位空壳不算正文；
// 且只有本次结果不是「合格」时才应保留正文。
func TestShouldPreserveExistingWorkingContent(t *testing.T) {
	placeholder := map[string]any{
		"chief_complaint":     "",
		"diagnosis":           map[string]any{"diagnosis_name": "", "icd10_code": "", "basis": ""},
		"surgery_injury_site": "",
	}
	templatePlaceholder := map[string]any{
		"chief_complaint": "",
		"physical_exam":   "术前检查",
	}
	// 固定句式栏位的占位可能自带固定文字，必须用模板占位作为比较基准。
	unchangedInline := map[string]any{"chief_complaint": "", "physical_exam": "术前检查"}
	if workingContentHasActualValue(unchangedInline, templatePlaceholder) {
		t.Fatal("unchanged inline placeholder should not count as existing content")
	}
	changedInline := map[string]any{"chief_complaint": "", "physical_exam": "术前检查：双眼视力差 3 年"}
	if !workingContentHasActualValue(changedInline, templatePlaceholder) {
		t.Fatal("modified inline content should be detected")
	}
	if workingContentHasActualValue(placeholder, placeholder) {
		t.Fatal("placeholder should not count as existing content")
	}
	if workingContentHasActualValue(map[string]any{}, placeholder) {
		t.Fatal("empty content should not count as existing content")
	}
	actual := map[string]any{"chief_complaint": "咳嗽"}
	if !workingContentHasActualValue(actual, placeholder) {
		t.Fatal("actual content should be detected")
	}
	if shouldPreserveExistingWorkingContent(GenerationStatusValid, actual, placeholder) {
		t.Fatal("valid result must be allowed to overwrite existing content")
	}
	if !shouldPreserveExistingWorkingContent(GenerationStatusIncomplete, actual, placeholder) {
		t.Fatal("incomplete result must preserve existing content")
	}
	if !shouldPreserveExistingWorkingContent(GenerationStatusFailed, actual, placeholder) {
		t.Fatal("failed result must preserve existing content")
	}
	if shouldPreserveExistingWorkingContent(GenerationStatusIncomplete, placeholder, placeholder) {
		t.Fatal("incomplete result must be written over placeholder content")
	}
}
