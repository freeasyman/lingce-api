package patientops

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/customercontact"
)

// StringList accepts the two shapes returned by vision models: an array of
// strings or a single string. The API exposes one stable array shape.
type StringList []string

func (s *StringList) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) || len(data) == 0 {
		*s = nil
		return nil
	}
	var values []string
	if data[0] == '[' {
		var raw []json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		values = make([]string, 0, len(raw))
		for _, item := range raw {
			var text string
			if err := json.Unmarshal(item, &text); err == nil {
				values = append(values, text)
				continue
			}
			var object map[string]any
			if err := json.Unmarshal(item, &object); err != nil {
				return fmt.Errorf("expected string list item: %w", err)
			}
			for _, key := range []string{"action", "content", "text", "description", "value", "title"} {
				if value, ok := object[key].(string); ok && strings.TrimSpace(value) != "" {
					values = append(values, value)
					break
				}
			}
		}
		*s = values
		return nil
	}
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("expected string or array of strings: %w", err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		*s = nil
	} else {
		*s = []string{value}
	}
	return nil
}

type ScreenshotAnalyzeRequest struct {
	TenantID     int64  `json:"tenant_id"`
	EmployeeID   int64  `json:"employee_id"`
	CustomerID   *int64 `json:"customer_id,omitempty"`
	OriginalName string `json:"original_name"`
	ImageData    string `json:"image_data"`
}

type RecordingAnalyzeRequest struct {
	TenantID                int64  `json:"tenant_id"`
	RecordingID             int64  `json:"recording_id"`
	EncounterID             int64  `json:"encounter_id"`
	EmployeeID              int64  `json:"employee_id"`
	CustomerID              int64  `json:"customer_id"`
	CustomerName            string `json:"customer_name"`
	BusinessScope           string `json:"business_scope,omitempty"`
	RoleCode                string `json:"role_code,omitempty"`
	RecordedAt              string `json:"recorded_at"`
	CleanedTranscript       string `json:"cleaned_transcript"`
	AnalysisPipelineVersion string `json:"analysis_pipeline_version,omitempty"`
	PromptVersion           string `json:"prompt_version,omitempty"`
}

type RecordingAnalyzeResponse struct {
	Code        string `json:"code"`
	Status      string `json:"status"`
	RequestID   string `json:"request_id"`
	TenantID    int64  `json:"tenant_id"`
	RecordingID int64  `json:"recording_id"`
	Inserted    bool   `json:"inserted"`
}

type CreateProspectRequest struct {
	Name     string  `json:"name"`
	Nickname *string `json:"nickname,omitempty"`
	Account  string  `json:"account,omitempty"`
	Platform string  `json:"platform,omitempty"`
}

type ScreenshotAnalysis struct {
	ConversationSummary string     `json:"conversation_summary"`
	ContentScene        string     `json:"content_scene"`
	Platform            string     `json:"platform"`
	Account             string     `json:"account,omitempty"`
	Nickname            string     `json:"nickname"`
	PatientUtterances   StringList `json:"patient_utterances"`
	PatientQuestion     string     `json:"patient_question"`
	Concern             string     `json:"concern"`
	DecisionMaker       string     `json:"decision_maker"`
	RelationshipClues   StringList `json:"relationship_clues"`
	EmployeeCommitments StringList `json:"employee_commitments"`
	StaffAdvice         StringList `json:"staff_advice"`
	StaffRequirements   StringList `json:"staff_requirements"`
	SuggestedActions    StringList `json:"suggested_actions"`
	ProductInterest     StringList `json:"product_interest"`
	SuggestedIcebreaker string     `json:"suggested_icebreaker"`
	SuggestedReply      string     `json:"suggested_reply"`
	NextAction          string     `json:"next_action"`
	NextContactAt       string     `json:"next_contact_at"`
	Evidence            StringList `json:"evidence"`
}

func (a *ScreenshotAnalysis) Normalize() {
	a.Platform = cleanScreenshotIdentityValue(a.Platform)
	a.Account = cleanScreenshotIdentityValue(a.Account)
	a.Nickname = cleanScreenshotIdentityValue(a.Nickname)
	a.PatientUtterances = cleanStringList(a.PatientUtterances)
	a.ProductInterest = cleanStringList(a.ProductInterest)
	a.Evidence = cleanStringList(a.Evidence)
	a.RelationshipClues = cleanStringList(a.RelationshipClues)
	a.EmployeeCommitments = cleanStringList(a.EmployeeCommitments)
	a.StaffAdvice = cleanStringList(a.StaffAdvice)
	a.StaffRequirements = cleanStringList(a.StaffRequirements)
	a.SuggestedActions = cleanStringList(a.SuggestedActions)
}

// hasDeliverableContent 判断一次截图/录音分析是否产出了可交付的内容。
//
// 只有平台/昵称等身份字段不算交付：至少要有沟通概括、患者问题、顾虑、
// 下一步动作、建议回复/破冰、建议动作、员工承诺或证据之一。
func (a ScreenshotAnalysis) hasDeliverableContent() bool {
	for _, value := range []string{
		a.ConversationSummary, a.PatientQuestion, a.Concern,
		a.NextAction, a.SuggestedReply, a.SuggestedIcebreaker,
	} {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return len(a.SuggestedActions) > 0 || len(a.EmployeeCommitments) > 0 ||
		len(a.StaffAdvice) > 0 || len(a.StaffRequirements) > 0 ||
		len(a.Evidence) > 0 || len(a.ProductInterest) > 0 ||
		len(a.RelationshipClues) > 0 || len(a.PatientUtterances) > 0
}

func cleanScreenshotIdentityValue(value string) string {
	value = strings.TrimSpace(value)
	switch strings.ToLower(value) {
	case "未识别", "未知", "无", "暂无", "不适用", "null", "undefined", "unknown", "none", "n/a", "无法判断":
		return ""
	}
	return value
}

func cleanStringList(values StringList) StringList {
	result := make(StringList, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

// Compile-time assertion documents that StringList remains assignable to the
// existing []string call sites through its defined slice type.

type CustomerCandidate struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Nickname string `json:"nickname"`
	Phone    string `json:"phone"`
	Reason   string `json:"reason"`
}

type ScreenshotAnalyzeResponse struct {
	SourceID       int64               `json:"source_id"`
	CustomerID     *int64              `json:"customer_id,omitempty"`
	Analysis       ScreenshotAnalysis  `json:"analysis"`
	Candidates     []CustomerCandidate `json:"candidates"`
	MatchStatus    string              `json:"match_status"`
	AnalysisStatus string              `json:"analysis_status,omitempty"`
	AnalysisError  string              `json:"analysis_error,omitempty"`
	Reused         bool                `json:"reused,omitempty"`
}

type ScreenshotStatusResponse struct {
	CustomerID     *int64              `json:"customer_id,omitempty"`
	SourceID       int64               `json:"source_id"`
	Analysis       *ScreenshotAnalysis `json:"analysis,omitempty"`
	Candidates     []CustomerCandidate `json:"candidates,omitempty"`
	MatchStatus    string              `json:"match_status"`
	AnalysisStatus string              `json:"analysis_status"`
	AnalysisError  string              `json:"analysis_error,omitempty"`
}

type ConversationSourceResponse struct {
	DuplicateLeadCount int                `json:"duplicate_lead_count,omitempty"`
	CustomerName       string             `json:"customer_name,omitempty"`
	CustomerPhone      string             `json:"customer_phone,omitempty"`
	CanMerge           bool               `json:"can_merge"`
	CustomerDeleted    bool               `json:"customer_deleted"`
	ID                 int64              `json:"id"`
	SourceType         string             `json:"source_type"`
	OriginalName       string             `json:"original_name"`
	MediaData          string             `json:"media_data,omitempty"`
	CapturedAt         string             `json:"captured_at"`
	CustomerID         *int64             `json:"customer_id,omitempty"`
	MatchStatus        string             `json:"match_status"`
	Recognition        ScreenshotAnalysis `json:"recognition"`
}

type CustomerEncounterResponse struct {
	ID             int64    `json:"id"`
	PatientName    string   `json:"patient_name,omitempty"`
	ProviderName   string   `json:"provider_name,omitempty"`
	VisitType      string   `json:"visit_type,omitempty"`
	StartedAt      string   `json:"started_at"`
	Status         string   `json:"status"`
	SourceType     string   `json:"source_type"`
	ChiefComplaint string   `json:"chief_complaint,omitempty"`
	Diagnosis      string   `json:"diagnosis,omitempty"`
	TreatmentPlan  string   `json:"treatment_plan,omitempty"`
	Fee            *float64 `json:"fee,omitempty"`
}

type ActionRequest struct {
	SourceID    int64  `json:"source_id"`
	Action      string `json:"action"`
	Content     string `json:"content"`
	RecordType  string `json:"record_type,omitempty"`
	TaskType    string `json:"task_type,omitempty"`
	Goal        string `json:"goal,omitempty"`
	ActionText  string `json:"action_text,omitempty"`
	Script      string `json:"script,omitempty"`
	TaskContent string `json:"task_content,omitempty"`
	DueAt       string `json:"due_at,omitempty"`
}

type GenerateActionRequest struct {
	SourceID       FlexibleInt64 `json:"source_id"`
	Action         string        `json:"action"`
	ProductContext string        `json:"product_context,omitempty"`
}

type FlexibleInt64 int64

func (v *FlexibleInt64) UnmarshalJSON(data []byte) error {
	var n int64
	if err := json.Unmarshal(data, &n); err == nil {
		*v = FlexibleInt64(n)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("source_id must be an integer: %w", err)
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return fmt.Errorf("source_id must be an integer: %w", err)
	}
	*v = FlexibleInt64(parsed)
	return nil
}

type GenerateActionResponse struct {
	Action        string            `json:"action"`
	Content       string            `json:"content"`
	ProductCount  int               `json:"product_count"`
	NextAction    string            `json:"next_action,omitempty"`
	NextContactAt string            `json:"next_contact_at,omitempty"`
	Products      []ProductEvidence `json:"products,omitempty"`
}

type ProductEvidence struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	Aliases      []string `json:"aliases,omitempty"`
	Price        float64  `json:"price,omitempty"`
	Applicable   string   `json:"applicable,omitempty"`
	SellingPoint string   `json:"selling_point,omitempty"`
	UpgradeTo    string   `json:"upgrade_to,omitempty"`
	CombineWith  string   `json:"combine_with,omitempty"`
}

type ActionResponse struct {
	RecordID int64  `json:"record_id,omitempty"`
	DraftID  int64  `json:"draft_id,omitempty"`
	Status   string `json:"status"`
}

type PatientTaskResponse struct {
	ID              int64                     `json:"id"`
	CustomerID      int64                     `json:"customer_id"`
	OwnerID         int64                     `json:"owner_id"`
	CustomerName    string                    `json:"customer_name"`
	CustomerPhone   string                    `json:"customer_phone,omitempty"`
	Contacts        []customercontact.Contact `json:"contacts,omitempty"`
	OwnerName       string                    `json:"owner_name,omitempty"`
	SourceID        *int64                    `json:"source_id,omitempty"`
	TaskType        string                    `json:"task_type"`
	Goal            string                    `json:"goal"`
	Action          string                    `json:"action"`
	Content         string                    `json:"content"`
	Evidence        string                    `json:"evidence,omitempty"`
	Script          string                    `json:"script,omitempty"`
	Driver          string                    `json:"driver,omitempty"`
	PlanName        string                    `json:"plan_name,omitempty"`
	PlanPeriodStart string                    `json:"plan_period_start,omitempty"`
	PlanPeriodEnd   string                    `json:"plan_period_end,omitempty"`
	DueAt           string                    `json:"due_at,omitempty"`
	Status          string                    `json:"status"`
	CreatedAt       string                    `json:"created_at"`
	Result          string                    `json:"result,omitempty"`
	ResultNote      string                    `json:"result_note,omitempty"`
	CompletedAt     string                    `json:"completed_at,omitempty"`
	ParentTaskID    *int64                    `json:"parent_task_id,omitempty"`
	PlanID          *int64                    `json:"plan_id,omitempty"`
	PlanMemberID    *int64                    `json:"plan_member_id,omitempty"`
	TaskSubtype     string                    `json:"task_subtype,omitempty"`
	ProductID       *int64                    `json:"product_id,omitempty"`
	ProductName     string                    `json:"product_name,omitempty"`
	Priority        int                       `json:"priority"`
	MatchScore      *int                      `json:"match_score,omitempty"`
	RiskMedical     string                    `json:"risk_medical,omitempty"`
	RiskCommercial  string                    `json:"risk_commercial,omitempty"`
	NextAction      string                    `json:"next_action,omitempty"`
	NextDueAt       string                    `json:"next_due_at,omitempty"`
	ExpectedResult  string                    `json:"expected_result,omitempty"`
	ResultAmount    *float64                  `json:"result_amount,omitempty"`
	ResultProductID *int64                    `json:"result_product_id,omitempty"`
	AmountSource    string                    `json:"amount_source,omitempty"`
}

type CompletePatientTaskRequest struct {
	Result          string                  `json:"result"`
	Note            string                  `json:"note,omitempty"`
	ResultAmount    *float64                `json:"result_amount,omitempty"`
	ResultProductID *int64                  `json:"result_product_id,omitempty"`
	NextTask        *NextPatientTaskRequest `json:"next_task,omitempty"`
	// ConversionEvent 事实补充推进：booked / arrived / repurchased（可选）。
	ConversionEvent *string `json:"conversion_event,omitempty"`
	// NextFollowUpAt 层1回流：下次跟进时间（可选，空 = 关系告一段落）。
	NextFollowUpAt *string `json:"next_follow_up_at,omitempty"`
}

type UpdatePatientTaskRequest struct {
	Status string `json:"status"`
	DueAt  string `json:"due_at,omitempty"`
}

type NextPatientTaskRequest struct {
	TaskType string `json:"task_type"`
	Goal     string `json:"goal"`
	Action   string `json:"action"`
	Content  string `json:"content"`
	Evidence string `json:"evidence,omitempty"`
	DueAt    string `json:"due_at,omitempty"`
}

type PatientTaskListResponse struct {
	Items    []PatientTaskResponse `json:"items"`
	Total    int64                 `json:"total"`
	Page     int                   `json:"page"`
	PageSize int                   `json:"page_size"`
}

type CustomerTaskSummary struct {
	CustomerID   int64  `json:"customer_id"`
	PendingCount int64  `json:"pending_count"`
	NextAction   string `json:"next_action,omitempty"`
	NextDueAt    string `json:"next_due_at,omitempty"`
}

type OperationRecordResponse struct {
	ID         int64  `json:"id"`
	SourceID   *int64 `json:"source_id,omitempty"`
	ActionType string `json:"action_type"`
	RecordType string `json:"record_type"`
	Content    string `json:"content"`
	Goal       string `json:"goal,omitempty"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
}

type ProductKeywordSuggestRequest struct {
	Name         string `json:"name"`
	Applicable   string `json:"applicable"`
	SellingPoint string `json:"selling_point,omitempty"`
}

type PatientTaskCount struct {
	Total     int `json:"total"`
	Today     int `json:"today"`
	Overdue   int `json:"overdue"`
	Future    int `json:"future"`
	Later     int `json:"later"`
	Unplanned int `json:"unplanned"`
}

type PatientTaskSummary struct {
	Mine PatientTaskCount `json:"mine"`
	/** 我名下还没看过的任务数（菜单角标用）。 */
	MineUnread int64             `json:"mine_unread"`
	Plans      []TaskPlanOption  `json:"plans"`
	Team       *PatientTaskCount `json:"team,omitempty"`
}

type TaskPlanOption struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
}
