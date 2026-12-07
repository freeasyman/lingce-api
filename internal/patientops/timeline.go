package patientops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// CustomerTimelineEvent 是客户详情页使用的统一历程事件。
// 只暴露聚合所需的最小字段；不同业务的原始数据保留在各自系统。
type CustomerTimelineEvent struct {
	ID                 string              `json:"id"`
	EventType          string              `json:"event_type"`
	Scene              string              `json:"scene"`
	OccurredAt         string              `json:"occurred_at"`
	Title              string              `json:"title"`
	Summary            string              `json:"summary"`
	Source             string              `json:"source"`
	Sensitivity        string              `json:"sensitivity"`
	Actor              string              `json:"actor,omitempty"`
	HasDiagnosis       bool                `json:"has_diagnosis,omitempty"`
	ConsultantInsights *ConsultantInsights `json:"consultant_insights,omitempty"`
}

// ConsultantInsights 咨询师接待的结构化运营信息，前端按行排版，不拼进摘要。
type ConsultantInsights struct {
	IntentProject string `json:"intent_project,omitempty"`
	DealStatus    string `json:"deal_status,omitempty"`
	Concern       string `json:"concern,omitempty"`
	NextAction    string `json:"next_action,omitempty"`
}

type CustomerTimelineResponse struct {
	Items    []CustomerTimelineEvent `json:"items"`
	Partial  bool                    `json:"partial"`
	Warnings []string                `json:"warnings,omitempty"`
}

// CustomerTimeline 聚合客户总监自有数据、录音、就诊元数据、随访任务和赢客专家接待。
//
// 聚合原则（2026-11-13 定稿）：
//   - 只聚合业务元数据，不聚合诊断、病历正文、处方、检验检查、订单、收费/金额；
//   - HIS 只调用 /his/patients/{id}/visits，不调用返回全量患者详情的 overview；
//   - 电子病历只调用 /customers/{id}/emr-record-status，不调用返回病历正文的 emr-records；
//   - 敏感内容留在源业务，不进入客户总监，因此不靠“先聚合再按权限过滤”兜底。
//
// 不直接跨域读表：外部数据通过同一服务器的 JWT 业务接口读取，目标接口继续做租户/权限校验。
func (h *Handler) CustomerTimeline(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.TenantID == nil || *claims.TenantID <= 0 {
		httputil.WriteUnauthorized(w, "invalid token")
		return
	}
	customerID, err := parseInt64Path(r, "id")
	if err != nil || customerID <= 0 {
		httputil.WriteBadRequest(w, "invalid customer id")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	result := CustomerTimelineResponse{Items: []CustomerTimelineEvent{}}
	appendEvent := func(items ...CustomerTimelineEvent) {
		result.Items = append(result.Items, items...)
	}
	addWarning := func(source string, err error) {
		result.Partial = true
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s暂时不可用", source))
	}

	// 客户总监自有数据。
	if sources, err := h.service.ListCustomerSources(ctx, *claims.TenantID, customerID); err != nil {
		addWarning("客户沟通来源", err)
	} else {
		for _, source := range sources {
			summary := source.Recognition.ConversationSummary
			if strings.TrimSpace(summary) == "" {
				summary = source.Recognition.PatientQuestion
			}
			scene := "沟通"
			if source.SourceType == "audio" || source.SourceType == "recording" {
				scene = "咨询"
			}
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("source-%d", source.ID), EventType: "source." + source.SourceType,
				Scene: scene, OccurredAt: source.CapturedAt,
				Title: firstNonEmpty(source.OriginalName, "沟通记录"), Summary: summary,
				Source: "客户总监", Sensitivity: "L4",
			})
		}
	}
	if records, err := h.service.ListOperationRecords(ctx, *claims.TenantID, customerID); err != nil {
		addWarning("客户操作记录", err)
	} else {
		for _, record := range records {
			sensitivity := "L4"
			title := firstNonEmpty(record.ActionType, "员工处理")
			if record.RecordType == "insight" {
				sensitivity = "L2"
				title = "智能判断 · 待确认"
			}
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("record-%d", record.ID), EventType: "record." + record.RecordType,
				Scene: "跟进", OccurredAt: record.CreatedAt, Title: title,
				Summary: firstNonEmpty(record.Content, record.Goal), Source: "客户总监", Sensitivity: sensitivity,
			})
		}
	}
	if tasks, err := h.service.ListCustomerTasks(ctx, *claims.TenantID, customerID); err != nil {
		addWarning("客户待办", err)
	} else {
		for _, task := range tasks {
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("task-%d", task.ID), EventType: "task." + task.TaskType,
				Scene: "待办", OccurredAt: firstNonEmpty(task.DueAt, task.CreatedAt),
				Title: firstNonEmpty(task.Goal, task.Action, "客户待办"), Summary: task.Content,
				Source: "客户总监", Sensitivity: "L1", Actor: task.OwnerName,
			})
		}
	}

	token := r.Header.Get("Authorization")
	base := requestBaseURL(r)

	// 就诊事件合并：HIS encounter 是主事件，EMR 只补“病历状态”。
	// 挂号、排队、订单、处方、检验检查、收费金额都不进入客户历程。
	visitEvents := map[string]CustomerTimelineEvent{}
	if items, err := fetchTimelineItems(ctx, base+"/api/v1/his/patients/"+fmt.Sprint(customerID)+"/visits", token); err == nil {
		for _, item := range items {
			encounterID := asString(item["encounter_id"])
			if encounterID == "" || encounterID == "0" {
				continue
			}
			occurred := firstNonEmpty(asString(item["started_at"]), asString(item["visit_date"]))
			statusText := visitStatusLabel(asString(item["status"]))
			if statusText == "" {
				statusText = "已记录一次就诊"
			}
			visitEvents[encounterID] = CustomerTimelineEvent{
				ID: fmt.Sprintf("visit-his-%s", encounterID), EventType: "visit",
				Scene: "就诊", OccurredAt: occurred,
				Title:   visitTypeLabel(asString(item["visit_type"])),
				Summary: visitMetaSummary(asString(item["department_name"]), asString(item["doctor_name"])) + " · " + statusText,
				Source:  "就诊记录", Sensitivity: "L2",
				Actor: asString(item["doctor_name"]),
			}
		}
	} // 电子病历只补充病历状态与就诊元数据，不展示诊断、主诉、医嘱或正文。
	// 状态与科室/医生属于流程元数据，不是医疗内容，所有角色可见。
	if items, err := fetchTimelineItems(ctx, base+"/api/v1/customers/"+fmt.Sprint(customerID)+"/emr-record-status", token); err == nil {
		for _, item := range items {
			encounterID := asString(item["encounter_id"])
			if encounterID == "" || encounterID == "0" {
				encounterID = "emr-" + asString(item["id"])
			}
			statusText := emrStatusLabel(asString(item["status"]))
			department := asString(item["department_name"])
			doctor := asString(item["doctor_name"])
			if existing, ok := visitEvents[encounterID]; ok {
				if department != "" && !strings.Contains(existing.Summary, "科室：") {
					existing.Summary = "科室：" + department + " · " + existing.Summary
				}
				if doctor != "" && !strings.Contains(existing.Summary, "接诊：") {
					existing.Summary = "接诊：" + doctor + " · " + existing.Summary
				}
				if !strings.Contains(existing.Summary, statusText) {
					existing.Summary = existing.Summary + " · " + statusText
				}
				if existing.Actor == "" {
					existing.Actor = doctor
				}
				if asBool(item["has_diagnosis"]) {
					existing.HasDiagnosis = true
				}
				visitEvents[encounterID] = existing
				continue
			}
			occurred := firstNonEmpty(asString(item["started_at"]), asString(item["created_at"]))
			visitEvents[encounterID] = CustomerTimelineEvent{
				ID: fmt.Sprintf("visit-emr-%s", asString(item["id"])), EventType: "visit",
				Scene: "就诊", OccurredAt: occurred,
				Title:   visitTypeLabel(asString(item["visit_type"])),
				Summary: visitMetaSummary(department, doctor) + " · " + statusText,
				Source:  "病历记录", Sensitivity: "L2",
				Actor: doctor,
			}
		}
	}
	for _, event := range visitEvents {
		appendEvent(event)
	}

	// 已有客户来源里如果已经存在同一条录音，不再重复展示录音业务事件。
	sourceRecordingIDs := map[string]bool{}
	for _, source := range result.Items {
		if strings.HasPrefix(source.Title, "录音 #") {
			sourceRecordingIDs[strings.TrimPrefix(source.Title, "录音 #")] = true
		}
	}

	recordingEventIDs := map[string]bool{}
	consultantInsights := map[string]map[string]string{}
	if rows, err := h.service.pool.Query(ctx, `
		SELECT r.id::text,
		       COALESCE(NULLIF(TRIM(r.analysis_result->'persuasive'->>'intent_project'),''), NULLIF(TRIM(r.analysis_result->'raw'->'consultant_conversion_analysis_v1'->'persuasive'->>'intent_project'),''), ''),
		       COALESCE(NULLIF(TRIM(r.analysis_result->'persuasive'->>'deal_status'),''), NULLIF(TRIM(r.analysis_result->'raw'->'consultant_conversion_analysis_v1'->'persuasive'->>'deal_status'),''), ''),
		       COALESCE(NULLIF(TRIM(r.analysis_result->'persuasive'->>'real_concern'),''), NULLIF(TRIM(r.analysis_result->'raw'->'consultant_conversion_analysis_v1'->'persuasive'->>'real_concern'),''), ''),
		       COALESCE(NULLIF(TRIM(r.analysis_result->'persuasive'->>'next_action'),''), NULLIF(TRIM(r.analysis_result->'raw'->'consultant_conversion_analysis_v1'->'persuasive'->>'next_action'),''), '')
		FROM recordings r
		WHERE r.tenant_id=$1 AND r.customer_id=$2 AND LOWER(COALESCE(r.business_scope,''))='consultant'
		ORDER BY COALESCE(r.recorded_at, r.created_at) DESC, r.id DESC
		LIMIT 100`, *claims.TenantID, customerID); err == nil {
		for rows.Next() {
			var id, project, dealStatus, concern, nextAction string
			if err := rows.Scan(&id, &project, &dealStatus, &concern, &nextAction); err == nil {
				consultantInsights[id] = map[string]string{"intent_project": project, "deal_status": dealStatus, "real_concern": concern, "next_action": nextAction}
			}
		}
		rows.Close()
	}
	// 录音：客户维度的咨询/就诊录音。
	if items, err := fetchTimelineItems(ctx, base+"/api/v1/recordings?customer_id="+fmt.Sprint(customerID)+"&include_short=1&page_size=100", token); err != nil {
		addWarning("录音", err)
	} else {
		for _, item := range items {
			recordingID := asString(item["id"])
			if sourceRecordingIDs[recordingID] {
				continue
			}
			occurred := firstNonEmpty(asString(item["recorded_at"]), asString(item["created_at"]))
			duration := asInt(item["duration"])
			if duration == 0 {
				duration = asInt(item["recording_duration"])
			}
			// 录音过短也要出现在历程中：至少说明为什么这条录音没有形成有效沟通。
			if duration > 0 && duration < 60 {
				shortScene := "咨询"
				if strings.EqualFold(asString(item["business_scope"]), "doctor") {
					shortScene = "就诊"
				}
				appendEvent(CustomerTimelineEvent{
					ID: fmt.Sprintf("recording-%s", recordingID), EventType: "recording.visit",
					Scene: shortScene, OccurredAt: occurred, Title: "记录过短",
					Summary: fmt.Sprintf("本次沟通仅 %d 秒，信息不足，未形成有效咨询", duration),
					Source:  recordingSourceLabel(asString(item["business_scope"])), Sensitivity: "L2", Actor: firstNonEmpty(asString(item["employee_name"]), "待补充"),
				})
				recordingEventIDs[recordingID] = true
				continue
			}
			isDoctor := strings.EqualFold(asString(item["business_scope"]), "doctor")
			if isDoctor && len(visitEvents) > 0 {
				// 已经有 HIS/EMR 就诊事件时，医生录音只作为就诊证据，不再单独生成一条就诊。
				continue
			}
			scene := "咨询"
			title := "咨询接待"
			actorLabel := "咨询师"
			if isDoctor {
				scene = "就诊"
				title = "医生沟通"
				actorLabel = "接诊"
			}
			// 只展示就诊过程元信息：谁接待、是否完成、录音是否归档。
			// 不展示转写、诊断、主诉等医疗内容。
			actor := firstNonEmpty(asString(item["employee_name"]), "待补充")
			department := strings.TrimSpace(asString(item["department_name"]))
			sensitivity := "L2"
			if !isDoctor {
				sensitivity = "L4"
			}
			if department != "" {
				summary := fmt.Sprintf("%s：%s（%s） · 录音已归档", actorLabel, actor, department)
				if text := formatRecordingDuration(duration); text != "" {
					summary += " · 时长 " + text
				}
				if strings.EqualFold(asString(item["status"]), "completed") {
					summary += " · 已完成"
				}
				appendEvent(CustomerTimelineEvent{
					ID: fmt.Sprintf("recording-%s", recordingID), EventType: "recording.visit",
					Scene: scene, OccurredAt: occurred, Title: title,
					Summary: summary, Source: recordingSourceLabel(asString(item["business_scope"])), Sensitivity: sensitivity, Actor: actor,
					ConsultantInsights: toConsultantInsights(consultantInsights[recordingID]),
				})
				recordingEventIDs[recordingID] = true
				continue
			}
			summary := fmt.Sprintf("%s：%s · 录音已归档", actorLabel, actor)
			if text := formatRecordingDuration(duration); text != "" {
				summary += " · 时长 " + text
			}
			if strings.EqualFold(asString(item["status"]), "completed") {
				summary += " · 已完成"
			}
			recordingEventIDs[recordingID] = true
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("recording-%s", recordingID), EventType: "recording.visit",
				Scene: scene, OccurredAt: occurred, Title: title,
				Summary: summary, Source: recordingSourceLabel(asString(item["business_scope"])), Sensitivity: sensitivity, Actor: actor,
				ConsultantInsights: toConsultantInsights(consultantInsights[recordingID]),
			})
		}
	}

	// 随访任务：L1/L2，内容涉及医疗时按 L2 标注。
	if items, err := fetchTimelineItems(ctx, base+"/api/v1/recording-tasks?customer_id="+fmt.Sprint(customerID)+"&page_size=100", token); err != nil {
		addWarning("随访", err)
	} else {
		for _, item := range items {
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("followup-%s", asString(item["id"])), EventType: "followup.task",
				Scene: "随访", OccurredAt: firstNonEmpty(asString(item["due_at"]), asString(item["created_at"])),
				Title: firstNonEmpty(asString(item["title"]), "随访任务"), Summary: "随访任务已安排",
				Source: "随访顾问", Sensitivity: "L2", Actor: asString(item["assigned_to_name"]),
			})
		}
	}

	// 赢客专家接待：L4；成交金额不在摘要中展示，避免把 L3 混入 L4 时间线。
	if items, err := fetchTimelineItems(ctx, base+"/api/v1/deal-expert/encounters?customer_id="+fmt.Sprint(customerID)+"&page_size=100", token); err != nil {
		addWarning("赢客专家", err)
	} else {
		for _, item := range items {
			dealID := asString(item["id"])
			if recordingEventIDs[dealID] {
				continue
			}
			summary := "已记录一次咨询"
			appendEvent(CustomerTimelineEvent{
				ID: fmt.Sprintf("deal-%s", dealID), EventType: "deal.encounter",
				Scene: "咨询", OccurredAt: asString(item["recorded_at"]), Title: "咨询接待",
				Summary: summary, Source: "赢客专家", Sensitivity: "L4", Actor: asString(item["employee_name"]),
			})
		}
	}

	sort.SliceStable(result.Items, func(i, j int) bool {
		left, leftErr := time.Parse(time.RFC3339, result.Items[i].OccurredAt)
		right, rightErr := time.Parse(time.RFC3339, result.Items[j].OccurredAt)
		if leftErr == nil && rightErr == nil {
			return left.After(right)
		}
		return result.Items[i].OccurredAt > result.Items[j].OccurredAt
	})
	if len(result.Items) > 200 {
		result.Items = result.Items[:200]
	}
	httputil.WriteSuccess(w, result)
}

func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (h *Handler) employeeRole(ctx context.Context, tenantID, employeeID int64) string {
	var role string
	_ = h.service.pool.QueryRow(ctx, `SELECT COALESCE(role,'') FROM employees WHERE id=$1 AND tenant_id=$2`, employeeID, tenantID).Scan(&role)
	return strings.ToLower(strings.TrimSpace(role))
}

func canViewMedical(role string) bool {
	switch role {
	case "admin", "doctor", "operating_manager", "manager", "compliance", "管理员", "医生", "主管", "院长", "合规":
		return true
	default:
		return false
	}
}

func fetchTimelineItems(ctx context.Context, url, token string) ([]map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", token)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("upstream status %d", resp.StatusCode)
	}
	var payload struct {
		Items []map[string]any `json:"items"`
		Data  struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Items != nil {
		return payload.Items, nil
	}
	return payload.Data.Items, nil
}

func formatRecordingDuration(seconds int) string {
	if seconds <= 0 {
		return ""
	}
	minutes := seconds / 60
	remainder := seconds % 60
	if minutes == 0 {
		return fmt.Sprintf("%d 秒", remainder)
	}
	if remainder == 0 {
		return fmt.Sprintf("%d 分钟", minutes)
	}
	return fmt.Sprintf("%d 分 %d 秒", minutes, remainder)
}

func toConsultantInsights(ins map[string]string) *ConsultantInsights {
	if ins == nil {
		return nil
	}
	result := &ConsultantInsights{
		IntentProject: ins["intent_project"],
		DealStatus:    ins["deal_status"],
		Concern:       ins["real_concern"],
		NextAction:    ins["next_action"],
	}
	if result.IntentProject == "" && result.DealStatus == "" && result.Concern == "" && result.NextAction == "" {
		return nil
	}
	return result
}

func recordingSourceLabel(scope string) string {
	if strings.EqualFold(strings.TrimSpace(scope), "doctor") {
		return "医生接诊录音"
	}
	return "咨询录音"
}

func visitMetaSummary(department, doctor string) string {
	parts := make([]string, 0, 2)
	if department != "" {
		parts = append(parts, "科室："+department)
	} else {
		parts = append(parts, "未挂科")
	}
	if doctor != "" {
		parts = append(parts, "接诊："+doctor)
	} else {
		parts = append(parts, "接诊医生待补充")
	}
	return strings.Join(parts, " · ")
}

func visitTypeLabel(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "first_visit", "initial":
		return "初诊"
	case "return_visit", "revisit":
		return "复诊"
	case "follow_up", "followup", "随访":
		return "随访"
	case "初诊":
		return "初诊"
	case "复诊":
		return "复诊"
	default:
		return "诊疗"
	}
}

func visitStatusLabel(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "completed", "visited", "finished", "done":
		return "已完成"
	case "in_progress", "processing":
		return "进行中"
	case "new", "registered", "pending", "scheduled":
		return "待就诊"
	case "cancelled", "canceled":
		return "已取消"
	case "no_show", "noshow":
		return "未到诊"
	default:
		return ""
	}
}

func emrStatusLabel(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "archived", "已归档":
		return "病历已归档"
	case "draft", "草稿":
		return "病历草稿"
	case "confirmed", "已确认":
		return "病历已确认"
	default:
		return "病历已记录"
	}
}

func asBool(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true") || v == "1"
	default:
		return false
	}
}

func asInt(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case json.Number:
		n, _ := typed.Int64()
		return int(n)
	case string:
		var n int
		_, _ = fmt.Sscan(typed, &n)
		return n
	default:
		return 0
	}
}

func asString(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return fmt.Sprintf("%.0f", typed)
	default:
		return ""
	}
}

func parseInt64Path(r *http.Request, key string) (int64, error) {
	raw := strings.TrimSpace(r.PathValue(key))
	var value int64
	if _, err := fmt.Sscan(raw, &value); err != nil {
		return 0, err
	}
	return value, nil
}
