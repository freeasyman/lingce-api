package opsdashboard

import (
	"testing"
	"unicode"
)

func TestEveryFunctionTypeHasChineseLabel(t *testing.T) {
	expected := map[string]string{
		"ai_assistant":                      "AI 助手",
		"ai_assistant_compare":              "AI 助手对比",
		"ai_visibility_gap":                 "AI 可见度缺口诊断",
		"analysis":                          "录音分析（未细分）",
		"chat":                              "多轮对话",
		"compliance_check":                  "合规检查",
		"content_article":                   "文章生成",
		"content_article_insert_plan":       "文章插图规划",
		"content_faq":                       "FAQ 事实页",
		"content_generation":                "内容生成",
		"content_geo":                       "GEO 结构化文章",
		"content_graphic_note":              "小红书图文",
		"content_insight":                   "内容洞察提取",
		"content_layout_extract":            "版式提取",
		"content_moments":                   "朋友圈文案",
		"content_plan":                      "月度计划说明",
		"content_poster":                    "内容海报",
		"content_rewrite":                   "局部改写",
		"content_script":                    "医生口播脚本",
		"content_style_plan":                "内容风格计划",
		"content_style_recommend":           "风格推荐",
		"content_topic":                     "选题生成",
		"content_topic_generation":          "选题生成",
		"customer_identity_extraction":      "客户身份提取",
		"deal_expert_analysis":              "成交分析",
		"embedding":                         "向量生成",
		"emr_candidate_generation":          "病历候选生成",
		"emr_quality_check":                 "病历质控",
		"emr_score_evaluation":              "病历评分",
		"followup_task_generation":          "随访任务生成",
		"image_analysis":                    "图片理解",
		"image_generation":                  "图片生成",
		"image_understanding":               "图片理解",
		"institution_health_report":         "机构经营体检",
		"lead_analysis":                     "线索分析",
		"moments_post_generation":           "朋友圈文案",
		"patient_action_generation":         "客户动作生成",
		"patient_ops_plan_content":          "客户经营计划",
		"patient_product_keywords":          "客户产品关键词",
		"patient_recording_analysis":        "客户录音分析",
		"patient_screenshot_analysis":       "客户截图分析",
		"product_insight":                   "产品洞察",
		"promotion_analysis":                "推广分析",
		"promotion_script":                  "推广脚本",
		"qa":                                "问答生成",
		"realtime_transcript_correction":    "实时转写纠正",
		"realtime_transcription":            "实时转写",
		"recording_benchmark_comment":       "标杆点评",
		"recording_morning_meeting_comment": "晨会讲评",
		"search":                            "联网搜索",
		"structure":                         "结构化处理",
		"task_script_generation":            "随访任务生成",
		"transcription":                     "录音转写",
		"transcription_cleaning":            "转写清洗",
		"vision_analysis":                   "视觉分析",
	}

	for functionType, want := range expected {
		got := costLabelFor("", "", functionType)
		if got.FunctionName != want {
			t.Fatalf("function_type=%s function name=%q, want %q", functionType, got.FunctionName, want)
		}
		if got.FunctionName == functionType {
			t.Fatalf("function_type=%s leaked its raw key", functionType)
		}
		if got.FunctionName == "录音分析" {
			t.Fatalf("function_type=%s reused the generic 录音分析 label", functionType)
		}
		if !containsHan(got.FunctionName) {
			t.Fatalf("function_type=%s label %q has no Chinese character", functionType, got.FunctionName)
		}
	}
}

func TestCostLabelStepAndProductNames(t *testing.T) {
	cases := []struct {
		productCode  string
		subject      string
		functionType string
		wantProduct  string
		wantFunction string
	}{
		{"recording", "customer_identity_extraction", "customer_identity_extraction", "基础能力", "客户身份提取"},
		{"recording", "transcription", "transcription", "基础能力", "录音转写"},
		{"recording", "transcription_cleaning", "transcription_cleaning", "基础能力", "转写清洗"},
		{"recording", "recording_analysis", "analysis", "录音分析", "录音通用分析"},
		{"recording", "consultant_conversion_analysis_v1", "analysis", "赢客专家", "咨询师成交转化分析"},
		{"recording", "P_FRONTDESK_EVENT_ANALYZE", "analysis", "录音分析", "前台事件分析"},
		{"patient_operations", "patient_recording_analysis", "patient_recording_analysis", "客户总监", "客户录音分析"},
		{"patient_operations", "patient_screenshot_analysis", "patient_screenshot_analysis", "客户总监", "客户截图分析"},
		{"content", "insight_extraction", "content_insight", "获客先锋", "内容洞察提取"},
		{"content", "frequent_question_rebuild", "content_insight", "获客先锋", "高频问题重建"},
		{"content", "content_generation", "content_poster", "获客先锋", "内容海报"},
		{"content", "content_style", "content_style_recommend", "获客先锋", "风格推荐"},
		{"emr", "emr_working_draft_generation", "emr_candidate_generation", "听写病历", "病历草稿生成"},
		{"emr", "emr_candidate_generation_v1", "emr_candidate_generation", "听写病历", "病历候选生成"},
	}

	for _, tc := range cases {
		got := costLabelFor(tc.productCode, tc.subject, tc.functionType)
		if got.ProductName != tc.wantProduct || got.FunctionName != tc.wantFunction {
			t.Fatalf("costLabelFor(%q,%q,%q)=(%q,%q), want (%q,%q)",
				tc.productCode, tc.subject, tc.functionType,
				got.ProductName, got.FunctionName, tc.wantProduct, tc.wantFunction)
		}
	}
}

func TestBillingSubjectLabelsAreChinese(t *testing.T) {
	for key, label := range billingSubjectLabels {
		if label == "" || label == key || !containsHan(label) {
			t.Fatalf("billing_subject=%s label=%q is not a Chinese label", key, label)
		}
	}
}

func TestAnalysisFallbackAndCoreNames(t *testing.T) {
	// 未细分的 analysis 用中性兜底名，不再借用「核心」。
	if got := costLabelFor("recording", "", "analysis"); got.FunctionName != "录音分析（未细分）" {
		t.Fatalf("analysis fallback function name = %q, want %q", got.FunctionName, "录音分析（未细分）")
	}
	// 「核心」只留给 doctor_patient_core_v1。
	if got := costLabelFor("emr", "doctor_patient_core_v1", "analysis"); got.ProductName != "听写病历" || got.FunctionName != "医生患者核心分析" {
		t.Fatalf("doctor_patient_core_v1 label = (%q,%q), want (听写病历, 医生患者核心分析)", got.ProductName, got.FunctionName)
	}
	// 赢客专家接待分析的归属元数据能正确落到产品与步骤。
	if got := costLabelFor("deal_expert", "deal_expert_analysis", "deal_expert_analysis"); got.ProductName != "赢客专家" || got.FunctionName != "成交分析" {
		t.Fatalf("deal_expert_analysis label = (%q,%q), want (赢客专家, 成交分析)", got.ProductName, got.FunctionName)
	}
}

func containsHan(value string) bool {
	for _, r := range value {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
