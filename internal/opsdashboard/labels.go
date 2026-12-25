package opsdashboard

import "strings"

// functionTypeLabels 是 costLabelFor 使用的 function_type 中文名字典。
// 与 web packages/api-core/src/llm-labels.ts 保持同名同义。
// 注意：不同步骤不要复用「录音分析」；产品维度 recording 仍叫「录音分析」。
var functionTypeLabels = map[string]string{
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

// billingSubjectLabels 是 billing_subject / 动作 key 的中文名字典。
var billingSubjectLabels = map[string]string{
	"p_frontdesk_event_analyze":            "前台事件分析",
	"p_frontdesk_event_segment":            "前台事件分段",
	"p_frontdesk_required_actions":         "前台必要行动",
	"p_frontdesk_summary":                  "前台总结",
	"ai_assistant":                         "AI 助手",
	"ai_assistant_compare":                 "AI 助手对比",
	"ai_visibility_analyze":                "AI 可见度分析",
	"ai_visibility_answer":                 "AI 可见度回答",
	"ai_visibility_gap":                    "AI 可见度缺口诊断",
	"ai_visibility_search":                 "AI 可见度搜索",
	"benchmark_review":                     "标杆点评",
	"communication_check":                  "沟通合规检查",
	"consultant_conversion_analysis_v1":    "咨询师成交转化分析",
	"content_generation":                   "内容生成",
	"content_rewrite":                      "内容改写",
	"content_style":                        "内容风格",
	"customer_identity_extraction":         "客户身份提取",
	"deal_expert_analysis":                 "成交分析",
	"doctor_conversion_analysis_v1":        "医生成交转化分析",
	"doctor_patient_analysis_v1":           "医生我与患者分析",
	"doctor_patient_core_v1":               "医生患者核心分析",
	"doctor_patient_supporting_details_v1": "医生患者补充分析",
	"emr_candidate_generation_v1":          "病历候选生成",
	"emr_incremental_draft":                "病历增量草稿",
	"emr_quality":                          "病历质控",
	"emr_score_evaluation":                 "病历评分",
	"emr_working_draft_generation":         "病历草稿生成",
	"followup_draft_generation":            "随访草稿生成",
	"followup_task_generation":             "随访任务生成",
	"frequent_question_rebuild":            "高频问题重建",
	"frequent_question_topic_generation":   "高频问题选题生成",
	"image_generation":                     "图片生成",
	"insight_extraction":                   "内容洞察提取",
	"layout_extract":                       "版式提取",
	"patient_action_generation":            "客户动作生成",
	"patient_ops_plan_content":             "客户经营计划",
	"patient_product_keywords":             "客户产品关键词",
	"patient_recording_analysis":           "客户录音分析",
	"patient_screenshot_analysis":          "客户截图分析",
	"realtime_transcript_correction":       "实时转写纠正",
	"recording_analysis":                   "录音通用分析",
	"recording_analysis_compliance":        "录音合规分析",
	"therapist_conversion_analysis_v1":     "治疗师成交转化分析",
	"topic_generation":                     "选题生成",
	"transcription":                        "录音转写",
	"transcription_cleaning":               "转写清洗",
}

// multiActionFunctionTypes 会被多种业务动作复用，此时 billing_subject 更精确；
// 其余 function_type 本身已经足够精确，优先展示 function_type 的中文名。
var multiActionFunctionTypes = map[string]struct{}{
	"ai_assistant":             {},
	"analysis":                 {},
	"chat":                     {},
	"content_generation":       {},
	"content_insight":          {},
	"content_topic":            {},
	"emr_candidate_generation": {},
	"search":                   {},
	"task_script_generation":   {},
}

// specificProducts 是少量必须按动作/function_type 归入特定产品的 key。
var specificProducts = map[string]costLabel{
	"consultant_conversion_analysis_v1":    {"win", "赢客专家", "product", "", ""},
	"doctor_patient_core_v1":               {"tingxie", "听写病历", "product", "", ""},
	"doctor_patient_supporting_details_v1": {"tingxie", "听写病历", "product", "", ""},
	"emr_working_draft_generation":         {"tingxie", "听写病历", "product", "", ""},
	"communication_check":                  {"hegui", "合规卫士", "product", "", ""},
	"followup_task_generation":             {"suifang", "随访顾问", "product", "", ""},
	"patient_recording_analysis":           {"patient_operations", "客户总监", "product", "", ""},
	"patient_screenshot_analysis":          {"patient_operations", "客户总监", "product", "", ""},
	"patient_action_generation":            {"patient_operations", "客户总监", "product", "", ""},
	"patient_ops_plan_content":             {"patient_operations", "客户总监", "product", "", ""},
	"patient_product_keywords":             {"patient_operations", "客户总监", "product", "", ""},
	"deal_expert_analysis":                 {"win", "赢客专家", "product", "", ""},
	"institution_health_report":            {"health_report", "经营体检", "product", "", ""},
}

// costLabelFor maps gateway_call_records dimensions to the customer-facing
// product/feature dictionary. The gateway code is an internal code; the UI must
// show the Chinese business label. Keep this function as the single reviewable
// dictionary for product/function naming.
func costLabelFor(productCode, billingSubject, functionType string) costLabel {
	productCode = strings.ToLower(strings.TrimSpace(productCode))
	subject := strings.ToLower(strings.TrimSpace(billingSubject))
	fn := strings.ToLower(strings.TrimSpace(functionType))

	// Infrastructure capabilities belong to no customer product.
	if isBaseCapability(subject, fn) {
		return costLabel{
			ProductCode:  "base",
			ProductName:  "基础能力",
			Category:     "base",
			FunctionKey:  firstNonEmpty(subject, fn, "base"),
			FunctionName: functionNameFor(subject, fn),
		}
	}

	key := firstNonEmpty(subject, fn)
	if product, ok := specificProducts[key]; ok {
		product.FunctionKey = firstNonEmpty(subject, fn, "unknown")
		product.FunctionName = functionNameFor(subject, fn)
		return product
	}

	// Content-family functions all belong to 获客先锋, but each is a distinct
	// feature. Keep the Chinese feature name explicit.
	if productCode == "content" || strings.HasPrefix(subject, "content") || strings.HasPrefix(fn, "content") || strings.HasPrefix(fn, "ai_visibility") {
		return costLabel{"huoke", "获客先锋", "product", firstNonEmpty(subject, fn, "content"), functionNameFor(subject, fn)}
	}

	if productCode == "compliance" {
		return costLabel{"hegui", "合规卫士", "product", firstNonEmpty(subject, fn, "compliance"), functionNameFor(subject, fn)}
	}
	if productCode == "followup" {
		return costLabel{"suifang", "随访顾问", "product", firstNonEmpty(subject, fn, "followup"), functionNameFor(subject, fn)}
	}
	if productCode == "emr" {
		return costLabel{"tingxie", "听写病历", "product", firstNonEmpty(subject, fn, "emr"), functionNameFor(subject, fn)}
	}
	if productCode == "patient_operations" {
		return costLabel{"patient_operations", "客户总监", "product", firstNonEmpty(subject, fn, "patient_operations"), functionNameFor(subject, fn)}
	}
	if productCode == "recording" {
		return costLabel{"recording", "录音分析", "product", firstNonEmpty(subject, fn, "recording"), functionNameFor(subject, fn)}
	}

	// Unknown codes stay visibly unclassified rather than being misattributed
	// to a sale product.
	productName := productNames[productCode]
	if productName == "" {
		return costLabel{"unknown", "未归类", "other", firstNonEmpty(subject, fn, "unknown"), functionNameFor(subject, fn)}
	}
	return costLabel{productCode, productName, "product", firstNonEmpty(subject, fn, "unknown"), functionNameFor(subject, fn)}
}

func isBaseCapability(subject, fn string) bool {
	switch subject {
	case "transcription", "transcription_cleaning", "customer_identity_extraction":
		return true
	}
	switch fn {
	case "transcription", "transcription_cleaning", "realtime_transcription",
		"realtime_transcript_correction", "customer_identity_extraction":
		return true
	}
	return false
}

// functionNameFor 选一次调用最精确的展示名：function_type 不是多动作复用的
// 容器时优先 function_type；否则优先 billing_subject，缺失时再回退。
func functionNameFor(subject, fn string) string {
	if fn != "" {
		if _, multi := multiActionFunctionTypes[fn]; !multi {
			if label := functionTypeLabels[fn]; label != "" {
				return label
			}
		}
	}
	if subject != "" {
		if label := billingSubjectLabels[subject]; label != "" {
			return label
		}
		if label := functionTypeLabels[subject]; label != "" {
			return label
		}
	}
	if label := functionTypeLabels[fn]; label != "" {
		return label
	}
	if subject == "" && fn == "" {
		return "未归类 AI 调用"
	}
	return "其他 AI 调用"
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
