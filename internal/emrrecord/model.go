package emrrecord

import (
	"time"

	"github.com/freeasyman/lingce-api/internal/emrquality"
)

type Record struct {
	ID                string         `json:"id"`
	TenantID          int64          `json:"tenant_id"`
	EncounterID       int64          `json:"encounter_id"`
	PatientID         *int64         `json:"patient_id,omitempty"`
	PatientSnapshot   map[string]any `json:"patient_snapshot"`
	TemplateVersionID string         `json:"template_version_id"`
	DocumentType      string         `json:"document_type"`
	VisitType         string         `json:"visit_type"`
	DepartmentID      *int64         `json:"department_id,omitempty"`
	DoctorID          int64          `json:"doctor_id"`
	SpecialtyModule   *string        `json:"specialty_module,omitempty"`
	TemplateCode      string         `json:"template_code,omitempty"`
	StartedAt         time.Time      `json:"started_at"`
	EndedAt           *time.Time     `json:"ended_at,omitempty"`
	// RecordingDurationSeconds 是关联录音的时长（秒），列表展示「接诊时长」用；无关联录音为 0。
	RecordingDurationSeconds int            `json:"recording_duration_seconds"`
	EncounterContext         map[string]any `json:"encounter_context"`
	SourceReferences         map[string]any `json:"source_references"`
	WorkingContent           map[string]any `json:"working_content"`
	WorkingDigest            string         `json:"working_digest"`
	CurrentSnapshotID        *string        `json:"current_snapshot_id,omitempty"`
	Status                   string         `json:"status"`
	RevisionNo               int            `json:"revision_no"`
	ConfirmedBy              *int64         `json:"confirmed_by,omitempty"`
	ConfirmedAt              *time.Time     `json:"confirmed_at,omitempty"`
	ConfirmedSnapshotID      *string        `json:"confirmed_snapshot_id,omitempty"`
	ArchivedSnapshotID       *string        `json:"archived_snapshot_id,omitempty"`
	SubmittedAt              *time.Time     `json:"submitted_at,omitempty"`
	ArchivedAt               *time.Time     `json:"archived_at,omitempty"`
	VoidedAt                 *time.Time     `json:"voided_at,omitempty"`
	CreatedBy                int64          `json:"created_by"`
	CreatedAt                time.Time      `json:"created_at"`
	LastSavedAt              time.Time      `json:"last_saved_at"`
	UpdatedAt                time.Time      `json:"updated_at"`
	CurrentScoreStatus       string         `json:"current_score_status,omitempty"`
	CurrentTotalScore        *int           `json:"current_total_score,omitempty"`
	CurrentGrade             string         `json:"current_grade,omitempty"`
	CurrentScoreVersion      string         `json:"current_score_version,omitempty"`
	CurrentQualityRunID      *string        `json:"current_quality_run_id,omitempty"`
	// QualityStatus 是最近一次提交/归档级质检的状态：checked 或 skipped_*。
	// 与 CurrentScoreStatus 分开维护：评分投影描述分数，质检状态描述「有没有质检」。
	QualityStatus       string     `json:"quality_status,omitempty"`
	QualityStatusReason string     `json:"quality_status_reason,omitempty"`
	QualityStatusAt     *time.Time `json:"quality_status_at,omitempty"`
	// GenerationStatus 是最近一次 AI 生成结果：合格 / 需补全 / 生成失败。
	// 与 status（草稿/需补全/已完成…）分开：status 描述流转阶段，本字段只描述生成质量。
	GenerationStatus        string            `json:"generation_status,omitempty"`
	GenerationIssues        []GenerationIssue `json:"generation_issues,omitempty"`
	GenerationFailureReason string            `json:"generation_failure_reason,omitempty"`
	GenerationStatusAt      *time.Time        `json:"generation_status_at,omitempty"`
	// RelatedOrders 仅详情接口填充：按 encounter 聚合 HIS 处方/检验/检查/治疗/收费/文书（只读）。
	RelatedOrders *RelatedOrders `json:"related_orders,omitempty"`
}

type Snapshot struct {
	ID                string         `json:"id"`
	RecordID          string         `json:"record_id"`
	EncounterID       int64          `json:"encounter_id"`
	RevisionNo        int            `json:"revision_no"`
	SnapshotNo        int            `json:"snapshot_no"`
	TemplateVersionID string         `json:"template_version_id"`
	PatientSnapshot   map[string]any `json:"patient_snapshot"`
	DocumentContext   map[string]any `json:"document_context"`
	Content           map[string]any `json:"content"`
	ContentDigest     string         `json:"content_digest"`
	FormedBy          int64          `json:"formed_by"`
	FormedAt          time.Time      `json:"formed_at"`
	ScoreStatus       string         `json:"score_status,omitempty"`
	TotalScore        *int           `json:"total_score,omitempty"`
	Grade             string         `json:"grade,omitempty"`
	ScoreVersion      string         `json:"score_version,omitempty"`
	QualityRunID      *string        `json:"quality_run_id,omitempty"`
}

type GenerateRequest struct {
	GenerationKey string         `json:"generation_key"`
	Input         map[string]any `json:"input"`
	SourceKind    string         `json:"source_kind,omitempty"`
	SourceID      string         `json:"source_id,omitempty"`
	PromptCode    string         `json:"prompt_code,omitempty"`
}

type CreateRequest struct {
	EncounterID       int64          `json:"encounter_id"`
	PatientID         *int64         `json:"patient_id,omitempty"`
	PatientSnapshot   map[string]any `json:"patient_snapshot"`
	TemplateVersionID string         `json:"template_version_id"`
	DocumentType      string         `json:"document_type"`
	VisitType         string         `json:"visit_type"`
	DepartmentID      *int64         `json:"department_id,omitempty"`
	DoctorID          *int64         `json:"doctor_id,omitempty"`
	SpecialtyModule   *string        `json:"specialty_module,omitempty"`
	StartedAt         *time.Time     `json:"started_at,omitempty"`
	EndedAt           *time.Time     `json:"ended_at,omitempty"`
	EncounterContext  map[string]any `json:"encounter_context"`
	SourceReferences  map[string]any `json:"source_references"`
	Content           map[string]any `json:"content"`
	StandardInput     map[string]any `json:"standard_input,omitempty"`
}

type ContentRequest struct {
	Content         map[string]any `json:"content"`
	PatientSnapshot map[string]any `json:"patient_snapshot,omitempty"`
}

type ActionRequest struct {
	Content          map[string]any `json:"content,omitempty"`
	PatientSnapshot  map[string]any `json:"patient_snapshot,omitempty"`
	Note             string         `json:"note,omitempty"`
	AllowNonBlocking bool           `json:"allow_non_blocking,omitempty"`
	QualityRunID     string         `json:"quality_run_id,omitempty"`
	ProgramOnly      bool           `json:"program_only,omitempty"`
}

type WriteOutcome struct {
	Record         *Record
	Snapshot       *Snapshot
	BeforeContent  map[string]any
	BeforeStatus   string
	AfterStatus    string
	BeforeSnapshot *string
	BeforePatient  map[string]any
	QualityReport  *emrquality.Report `json:"-"`
	// QualityStatus 是质检被降级（额度不足/暂停/到期）时的状态；与 QualityReport 互斥，
	// 二者都通过自定义 MarshalJSON 输出到响应的 quality 字段。
	QualityStatus *QualityDegradation `json:"-"`
}

type GeneratedWorkingDraftRequest struct {
	EncounterID      int64
	CustomerID       *int64
	PatientSnapshot  map[string]any
	TemplateID       string
	DocumentType     string
	VisitType        string
	DepartmentID     *int64
	DoctorID         int64
	StartedAt        time.Time
	EndedAt          *time.Time
	EncounterContext map[string]any
	SourceReferences map[string]any
	Content          map[string]any
	// GenerationStatus/Issues/FailureReason 记录本次 AI 生成的分级校验结果；
	// 空状态表示调用方不是 AI 生成链路。
	GenerationStatus        string
	GenerationIssues        []GenerationIssue
	GenerationFailureReason string
	CreatedBy               int64
}

type GeneratedWorkingDraftOutcome struct {
	Record       *Record
	Created      bool
	BeforeStatus string
	AfterStatus  string
	// ContentPreserved 表示本次 AI 结果不合格/失败，但病历已有正文，因此没有
	// 覆盖正文，只更新了生成状态与问题清单。此时也不应再触发草稿扣量。
	ContentPreserved bool
}
