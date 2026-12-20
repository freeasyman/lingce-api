package opsdashboard

import "strings"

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
			FunctionName: baseFunctionName(subject, fn),
		}
	}

	// These subjects are more specific than the gateway product_code. Some
	// callers leave billing_subject empty and only fill function_type, so use
	// the first non-empty key for the product-specific switch.
	key := firstNonEmpty(subject, fn)
	switch key {
	case "transcription":
		return costLabel{"base", "基础能力", "base", subject, "基础转写"}
	case "transcription_cleaning":
		return costLabel{"base", "基础能力", "base", subject, "转写清洗"}
	case "customer_identity_extraction":
		return costLabel{"base", "基础能力", "base", subject, "提取姓名/写入客户表"}
	case "consultant_conversion_analysis_v1":
		return costLabel{"win", "赢客专家", "product", subject, "咨询师成交分析"}
	case "doctor_patient_core_v1":
		return costLabel{"tingxie", "听写病历", "product", subject, "医生沟通核心分析"}
	case "doctor_patient_supporting_details_v1":
		return costLabel{"tingxie", "听写病历", "product", subject, "医生沟通补充分析"}
	case "emr_working_draft_generation":
		return costLabel{"tingxie", "听写病历", "product", subject, "病历草稿生成"}
	case "communication_check":
		return costLabel{"hegui", "合规卫士", "product", subject, "沟通合规检查"}
	case "followup_task_generation":
		return costLabel{"followup", "随访顾问", "product", subject, "随访任务生成"}
	case "patient_recording_analysis":
		return costLabel{"patient_operations", "患者运营", "product", subject, "患者录音分析"}
	case "deal_expert_analysis":
		return costLabel{"win", "赢客专家", "product", subject, "成交分析"}
	case "institution_health_report":
		return costLabel{"health_report", "经营体检", "other", subject, "机构经营体检"}
	}

	// Content-family functions all belong to 获客先锋, but each is a distinct
	// feature. Keep the Chinese feature name explicit.
	if productCode == "content" || strings.HasPrefix(subject, "content") || strings.HasPrefix(fn, "content") || strings.HasPrefix(fn, "ai_visibility") {
		name := contentFunctionName(subject, fn)
		return costLabel{"huoke", "获客先锋", "product", firstNonEmpty(subject, fn, "content"), name}
	}

	if productCode == "compliance" {
		return costLabel{"hegui", "合规卫士", "product", firstNonEmpty(subject, fn, "compliance"), "沟通合规检查"}
	}
	if productCode == "followup" {
		return costLabel{"followup", "随访顾问", "product", firstNonEmpty(subject, fn, "followup"), "随访任务生成"}
	}
	if productCode == "emr" {
		return costLabel{"tingxie", "听写病历", "product", firstNonEmpty(subject, fn, "emr"), "病历相关"}
	}
	if productCode == "patient_operations" {
		return costLabel{"patient_operations", "患者运营", "product", firstNonEmpty(subject, fn, "patient_operations"), "患者录音分析"}
	}
	if productCode == "recording" {
		return costLabel{"recording", "录音分析", "product", firstNonEmpty(subject, fn, "recording"), "录音分析"}
	}

	// Unknown codes stay visibly unclassified rather than being misattributed
	// to a sale product.
	productName := productNames[productCode]
	if productName == "" {
		if functionType == "" && billingSubject == "" {
			return costLabel{"unknown", "未归类", "other", "unknown", "未归类 AI 调用"}
		}
		return costLabel{"unknown", "未归类", "other", firstNonEmpty(subject, fn, "unknown"), "未归类 AI 调用"}
	}
	return costLabel{productCode, productName, "product", firstNonEmpty(subject, fn, "unknown"), "未归类 AI 调用"}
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

func baseFunctionName(subject, fn string) string {
	switch firstNonEmpty(subject, fn, "base") {
	case "transcription":
		return "基础转写"
	case "transcription_cleaning":
		return "转写清洗"
	case "customer_identity_extraction":
		return "提取姓名/写入客户表"
	case "realtime_transcription":
		return "实时转写"
	case "realtime_transcript_correction":
		return "实时转写修正"
	default:
		return "基础能力"
	}
}

func contentFunctionName(subject, fn string) string {
	switch {
	case subject == "insight_extraction" || fn == "content_insight":
		return "内容洞察提取"
	case strings.HasPrefix(subject, "ai_visibility") || strings.HasPrefix(fn, "ai_visibility"):
		return "AI 可见度分析"
	case subject == "content_style" || fn == "content_style":
		return "内容风格"
	case subject == "topic_generation" || fn == "content_topic":
		return "选题生成"
	case subject == "frequent_question_rebuild":
		return "高频问题重建"
	case subject == "layout_extract" || fn == "content_layout_extract":
		return "版式提取"
	case subject == "image_generation" || fn == "image_generation":
		return "图片生成"
	case subject == "content_generation" || strings.HasPrefix(fn, "content_"):
		switch fn {
		case "content_poster":
			return "内容海报"
		case "content_article":
			return "文章生成"
		case "content_moments":
			return "朋友圈文案"
		case "content_topic":
			return "选题生成"
		case "content_article_insert_plan":
			return "文章插图规划"
		case "content_layout_extract":
			return "版式提取"
		case "content_style_recommend":
			return "风格推荐"
		case "chat":
			return "内容对话"
		default:
			return "内容生成"
		}
	default:
		return "内容相关"
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
