package institutionreport

import "time"

// Status 报告状态。
const (
	StatusDraft          = "draft"
	StatusGenerating     = "generating"
	StatusAwaitingReview = "awaiting_review"
	StatusApproved       = "approved"
	StatusRendered       = "rendered"
	StatusFailed         = "failed"
	StatusRejected       = "rejected"
)

// 章节顺序（生成与渲染共用）。
var Chapters = []string{
	"basics",
	"finding_1", "finding_2", "finding_3", "finding_4", "finding_5",
	"case_1", "case_2",
	"insight_review", "compliance_review", "followup_review",
	"holes", "products", "closing",
}

// Report 报告主表。
type Report struct {
	ID                 int64      `json:"id"`
	TenantID           int64      `json:"tenant_id"`
	PeriodFrom         time.Time  `json:"period_from"`
	PeriodTo           time.Time  `json:"period_to"`
	Status             string     `json:"status"`
	PromptVersion      string     `json:"prompt_version"`
	TemplateVersion    string     `json:"template_version"`
	ModelCode          string     `json:"model_code"`
	Content            string     `json:"content,omitempty"`
	QA                 string     `json:"qa,omitempty"`
	DataSnapshot       string     `json:"data_snapshot,omitempty"`
	Cover              string     `json:"cover,omitempty"`
	Version            int        `json:"version"`
	SelectedInsights   string     `json:"selected_insights,omitempty"`
	SelectedCompliance string     `json:"selected_compliance,omitempty"`
	SelectedFollowup   string     `json:"selected_followup,omitempty"`
	AdvisorEmployee    *int64     `json:"advisor_employee_id,omitempty"`
	GeneratedBy        *int64     `json:"generated_by,omitempty"`
	ReviewedBy         *int64     `json:"reviewed_by,omitempty"`
	ReviewedAt         *time.Time `json:"reviewed_at,omitempty"`
	DocumentID         *int64     `json:"document_id,omitempty"`
	ErrorMessage       string     `json:"error_message,omitempty"`
	TraceID            string     `json:"trace_id,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// CreateInput 创建报告入参。
type CreateInput struct {
	TenantID          int64  `json:"tenant_id"`
	PeriodFrom        string `json:"period_from"`
	PeriodTo          string `json:"period_to"`
	AdvisorEmployeeID *int64 `json:"advisor_employee_id"`
	GeneratedBy       *int64 `json:"-"`
	TemplateVersion   string `json:"template_version"`
}
