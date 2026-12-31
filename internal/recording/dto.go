package recording

import (
	"strings"
	"time"
)

type OwnedAudioIngestRequest struct {
	TenantID          int64
	EmployeeID        int64
	EncounterID       *int64
	CustomerID        *int64
	PatientID         *int64
	FileURL           string
	FileName          string
	MIMEType          string
	DurationSeconds   int
	RecordedAt        *time.Time
	OrderNo           string
	OSSKey            string
	Notes             string
	Source            string
	BusinessScope     string
	Scene             string
	TriggerSource     string
	SkipWorkerEnqueue bool
	EMRInput          *EMRStandardInput
	AnalysisResult    map[string]any
	AnalysisDisplay   map[string]any
}

type EMRStandardInput struct {
	SourceKind     string           `json:"source_kind"`
	SourceID       string           `json:"source_id"`
	TenantID       int64            `json:"tenant_id"`
	EncounterID    *int64           `json:"encounter_id,omitempty"`
	RecordID       *string          `json:"record_id,omitempty"`
	CustomerID     *int64           `json:"customer_id,omitempty"`
	Patient        map[string]any   `json:"patient,omitempty"`
	BatchID        string           `json:"batch_id,omitempty"`
	IdempotencyKey string           `json:"idempotency_key,omitempty"`
	FinalText      string           `json:"final_text,omitempty"`
	CorrectedText  string           `json:"corrected_text,omitempty"`
	Segments       []map[string]any `json:"segments,omitempty"`
	SourceEvidence map[string]any   `json:"source_evidence,omitempty"`
	CompletedAt    time.Time        `json:"completed_at"`
}

func (i *EMRStandardInput) StandardInput() map[string]any {
	if i == nil {
		return nil
	}
	result := map[string]any{
		"source_kind":     strings.TrimSpace(i.SourceKind),
		"source_id":       strings.TrimSpace(i.SourceID),
		"tenant_id":       i.TenantID,
		"idempotency_key": strings.TrimSpace(i.IdempotencyKey),
		"completed_at":    i.CompletedAt,
	}
	if i.EncounterID != nil {
		result["encounter_id"] = *i.EncounterID
	}
	if i.RecordID != nil && strings.TrimSpace(*i.RecordID) != "" {
		result["record_id"] = strings.TrimSpace(*i.RecordID)
	}
	if i.CustomerID != nil {
		result["customer_id"] = *i.CustomerID
	}
	if len(i.Patient) > 0 {
		result["patient"] = i.Patient
	}
	if strings.TrimSpace(i.BatchID) != "" {
		result["batch_id"] = strings.TrimSpace(i.BatchID)
	}
	if strings.TrimSpace(i.FinalText) != "" {
		result["final_text"] = strings.TrimSpace(i.FinalText)
	}
	if strings.TrimSpace(i.CorrectedText) != "" {
		result["corrected_text"] = strings.TrimSpace(i.CorrectedText)
	}
	if len(i.Segments) > 0 {
		result["segments"] = i.Segments
	}
	if len(i.SourceEvidence) > 0 {
		result["source_evidence"] = i.SourceEvidence
	}
	return result
}

func NewEMRStandardInput(sourceKind, sourceID string, tenantID int64, encounterID *int64, recordID *string, customerID *int64, patient map[string]any, batchID, idempotencyKey, finalText, correctedText string, segments []map[string]any, sourceEvidence map[string]any, completedAt time.Time) *EMRStandardInput {
	return &EMRStandardInput{
		SourceKind:     sourceKind,
		SourceID:       sourceID,
		TenantID:       tenantID,
		EncounterID:    encounterID,
		RecordID:       recordID,
		CustomerID:     customerID,
		Patient:        patient,
		BatchID:        batchID,
		IdempotencyKey: idempotencyKey,
		FinalText:      finalText,
		CorrectedText:  correctedText,
		Segments:       segments,
		SourceEvidence: sourceEvidence,
		CompletedAt:    completedAt,
	}
}

// CreateRecordingRequest represents a request to create a medical recording
type CreateRecordingRequest struct {
	TenantID           int64      `json:"tenant_id"`
	EmployeeID         int64      `json:"employee_id"`
	PatientName        string     `json:"patient_name"`
	PatientAge         *int       `json:"patient_age,omitempty"`
	PatientGender      *string    `json:"patient_gender,omitempty"`
	PatientPhone       *string    `json:"patient_phone,omitempty"`
	RecordingURL       string     `json:"recording_url"`
	RecordingFileName  *string    `json:"recording_file_name,omitempty"`
	RecordingMimeType  *string    `json:"recording_mime_type,omitempty"`
	RecordingDuration  *int       `json:"recording_duration,omitempty"`
	RecordingStartedAt *time.Time `json:"recording_started_at,omitempty"`
	RecordingEndedAt   *time.Time `json:"recording_ended_at,omitempty"`
	BusinessScope      *string    `json:"business_scope,omitempty"`
	Scene              *string    `json:"scene,omitempty"`
	Source             *string    `json:"source,omitempty"`
}

// UpdateRecordingRequest represents a request to update a medical recording
type UpdateRecordingRequest struct {
	PatientName       *string          `json:"patient_name,omitempty"`
	PatientAge        *int             `json:"patient_age,omitempty"`
	PatientGender     *string          `json:"patient_gender,omitempty"`
	PatientPhone      *string          `json:"patient_phone,omitempty"`
	CustomerID        *int64           `json:"customer_id,omitempty"`
	TranscriptText    *string          `json:"transcript_text,omitempty"`
	DoctorSummary     *string          `json:"doctor_summary,omitempty"`
	TherapistSummary  *string          `json:"therapist_summary,omitempty"`
	ConsultantSummary *string          `json:"consultant_summary,omitempty"`
	Status            *RecordingStatus `json:"status,omitempty"`
	ProcessingError   *string          `json:"processing_error,omitempty"`
	ProcessedAt       *time.Time       `json:"processed_at,omitempty"`
}

// RecordingResponse represents a medical recording response
type RecordingResponse struct {
	ID                    int64                    `json:"id"`
	TenantID              int64                    `json:"tenant_id"`
	TenantName            string                   `json:"tenant_name,omitempty"`
	EmployeeID            int64                    `json:"employee_id"`
	EmployeeName          string                   `json:"employee_name,omitempty"`
	DepartmentName        string                   `json:"department_name,omitempty"`
	DeviceNo              string                   `json:"device_no,omitempty"`
	CustomerID            *int64                   `json:"customer_id,omitempty"`
	CustomerName          *string                  `json:"customer_name,omitempty"`
	PatientName           string                   `json:"patient_name"`
	PatientAge            *int                     `json:"patient_age,omitempty"`
	PatientGender         *string                  `json:"patient_gender,omitempty"`
	PatientPhone          *string                  `json:"patient_phone,omitempty"`
	RecordingURL          string                   `json:"recording_url"`
	RecordingDuration     *int                     `json:"recording_duration,omitempty"`
	TranscriptText        *string                  `json:"transcript_text,omitempty"`
	DoctorSummary         *string                  `json:"doctor_summary,omitempty"`
	TherapistSummary      *string                  `json:"therapist_summary,omitempty"`
	ConsultantSummary     *string                  `json:"consultant_summary,omitempty"`
	BusinessScope         string                   `json:"business_scope,omitempty"`
	SceneType             *string                  `json:"scene_type,omitempty"`
	VisitOutcome          *string                  `json:"visit_outcome,omitempty"`
	SubjectiveSummary     *string                  `json:"subjective_summary,omitempty"`
	ConversationSummary   *string                  `json:"conversation_summary,omitempty"`
	QualityScore          *float64                 `json:"quality_score,omitempty"`
	SegueScore            *float64                 `json:"segue_score,omitempty"`
	CriticalGap           *bool                    `json:"critical_gap,omitempty"`
	AnalysisResult        map[string]interface{}   `json:"analysis_result,omitempty"`
	AnalysisResults       []map[string]interface{} `json:"analysis_results,omitempty"`
	AnalysisSummary       map[string]interface{}   `json:"analysis_summary,omitempty"`
	AnalysisDisplay       map[string]interface{}   `json:"analysis_display,omitempty"`
	AnalysisStatus        *string                  `json:"analysis_status"`
	Duration              *int                     `json:"duration"`
	SeguePercent          *float64                 `json:"segue_percent"`
	VisitOutcomeStatus    *string                  `json:"visit_outcome_status"`
	DecisionStatus        *string                  `json:"decision_status"`
	SoapSubjectiveSummary *string                  `json:"soap_subjective_summary"`
	RecordedAt            *string                  `json:"recorded_at"`
	ChiefComplaint        *string                  `json:"chief_complaint"`
	Diagnosis             *string                  `json:"diagnosis"`
	CurrentState          *string                  `json:"current_state"`
	ContentSeedsCount     int                      `json:"content_seeds_count"`
	ContentSeedsTypes     []string                 `json:"content_seeds_types"`
	RouteReviewRequired   *bool                    `json:"route_review_required"`
	RouteReviewReason     *string                  `json:"route_review_reason"`
	RouteAutoDecision     *string                  `json:"route_auto_decision"`
	RouteReviewStatus     *string                  `json:"route_review_status"`
	StatusSummary         *string                  `json:"status_summary,omitempty"`
	KeyQuotes             []string                 `json:"key_quotes,omitempty"`
	DealOutcome           map[string]interface{}   `json:"deal_outcome,omitempty"`
	SuggestedTask         map[string]interface{}   `json:"suggested_task,omitempty"`
	ConsultationRecord    map[string]interface{}   `json:"consultation_record,omitempty"`
	Report                *string                  `json:"report,omitempty"`
	CleanedTranscription  []map[string]interface{} `json:"cleaned_transcription,omitempty"`
	TranscriptionSegments []map[string]interface{} `json:"transcription_segments,omitempty"`
	StructuredTranscript  []map[string]interface{} `json:"structured_transcript,omitempty"`
	TimelineTranscript    []map[string]interface{} `json:"timeline_transcript,omitempty"`
	ContentSeeds          []map[string]interface{} `json:"content_seeds,omitempty"`
	RouteReview           map[string]interface{}   `json:"route_review,omitempty"`
	EMRDraft              map[string]interface{}   `json:"emr_draft,omitempty"`
	Status                string                   `json:"status"`
	ProcessingError       *string                  `json:"processing_error,omitempty"`
	RecordingStartedAt    *string                  `json:"recording_started_at,omitempty"`
	RecordingEndedAt      *string                  `json:"recording_ended_at,omitempty"`
	ProcessedAt           *string                  `json:"processed_at,omitempty"`
	CreatedAt             string                   `json:"created_at"`
	UpdatedAt             string                   `json:"updated_at"`
	// 赢客专家读取的成交事实字段：接待引用、人工确认结果、成交与退款金额。
	EncounterID *int64 `json:"encounter_id,omitempty"`
	// DoctorPatientAnalysisStatus 是 emr_doctor_patient_jobs 的最新状态（pending/running/completed/failed）。
	// 新版主链路在分析完成后，由 API 侧异步生成医生-患者沟通分析；该字段供前端区分“尚未生成”与“没有结果”。
	DoctorPatientAnalysisStatus string   `json:"doctor_patient_analysis_status,omitempty"`
	ConfirmedDealStatus         *string  `json:"confirmed_deal_status,omitempty"`
	ConvertedAmount             *float64 `json:"converted_amount,omitempty"`
	RefundAmount                *float64 `json:"refund_amount,omitempty"`
	// HiddenFromInstitution 为 true 时，客户端和机构端不可见；平台运营后台仍可见。
	HiddenFromInstitution       bool    `json:"hidden_from_institution"`
	HiddenFromInstitutionReason *string `json:"hidden_from_institution_reason,omitempty"`
}

// RecordingEMRResponse 是录音详情页读取电子病历草稿时使用的兼容响应。
//
// 机构端现有页面请求 GET /api/v1/recordings/{id}/emr；该接口复用录音详情
// 已经组装好的 EMRDraft，不另建一套电子病历数据来源。
//
// 署名：Codex
// 时间：2026-09-09
type RecordingEMRResponse struct {
	Status      string                 `json:"status"`
	Content     map[string]interface{} `json:"content,omitempty"`
	EMRDraft    map[string]interface{} `json:"emr_draft,omitempty"`
	RecordingID int64                  `json:"recording_id"`
}

type TherapistResetResponse struct {
	RecordingID           int64              `json:"recording_id"`
	DimensionScores       map[string]float64 `json:"dimension_scores"`
	ResetPercent          float64            `json:"reset_percent"`
	CriticalGap           bool               `json:"critical_gap"`
	CriticalMissingItems  []string           `json:"critical_missing_items"`
	CriticalMissingDetail []ResetCodeInfo    `json:"critical_missing_details"`
	Highlights            []string           `json:"highlights"`
	ImprovementPriorities []string           `json:"improvement_priorities"`
	RecommendedActions    []string           `json:"recommended_actions"`
	Items                 []map[string]any   `json:"items"`
}

type ResetCodeInfo struct {
	Code          string `json:"code"`
	Title         string `json:"title"`
	WhyItMatters  string `json:"why_it_matters"`
	RiskIfMissing string `json:"risk_if_missing"`
	CoachAction   string `json:"coach_action"`
	Reason        string `json:"reason,omitempty"`
	Action        string `json:"action,omitempty"`
}

type ResetCodeDictionaryResponse struct {
	Items []ResetCodeInfo `json:"items"`
}

// RecordingListRequest represents a request to list medical recordings
type RecordingListRequest struct {
	TenantID    int64           `json:"tenant_id"`
	TenantIDs   []int64         `json:"tenant_ids,omitempty"`
	RecordingID *int64          `json:"recording_id,omitempty"`
	CustomerID  *int64          `json:"customer_id,omitempty"`
	Scope       *RecordingScope `json:"recording_scope,omitempty"`
	EmployeeID  *int64          `json:"employee_id,omitempty"`
	// DepartmentIDs 用于听写病历「本科室」数据范围：只返回这些科室成员的录音。
	DepartmentIDs       []int64          `json:"department_ids,omitempty"`
	BusinessScope       *string          `json:"business_scope,omitempty"`
	PatientName         *string          `json:"patient_name,omitempty"`
	Status              *RecordingStatus `json:"status,omitempty"`
	Scene               *RecordingScene  `json:"scene,omitempty"`
	Source              *RecordingSource `json:"source,omitempty"`
	SceneType           *string          `json:"scene_type,omitempty"`
	VisitOutcome        *string          `json:"visit_outcome,omitempty"`
	IncludeShort        *bool            `json:"include_short,omitempty"`
	SegueMin            *float64         `json:"segue_min,omitempty"`
	SegueMax            *float64         `json:"segue_max,omitempty"`
	StartDate           *time.Time       `json:"start_date,omitempty"`
	EndDate             *time.Time       `json:"end_date,omitempty"`
	Keyword             *string          `json:"keyword,omitempty"`
	ConfirmedDealStatus *string          `json:"confirmed_deal_status,omitempty"`
	HasTask             *bool            `json:"has_task,omitempty"`
	HasContentSeed      *bool            `json:"has_content_seed,omitempty"`
	CriticalGapOnly     *bool            `json:"critical_gap_only,omitempty"`
	Sort                *string          `json:"sort,omitempty"`
	Page                int              `json:"page"`
	PageSize            int              `json:"page_size"`
}

type SmartBadgeMatchRequest struct {
	TenantID    int64     `json:"tenant_id"`
	EmployeeID  int64     `json:"employee_id"`
	DeviceNo    string    `json:"device_no"`
	Source      string    `json:"source"`
	StartedFrom time.Time `json:"started_from"`
	StoppedTo   time.Time `json:"stopped_to"`
}

type SmartBadgeMatchResponse struct {
	RecordingID int64  `json:"recording_id"`
	EncounterID *int64 `json:"encounter_id,omitempty"`
	RecordID    string `json:"record_id,omitempty"`
}

// Recording Statistics DTOs

// RecordingStatsOverviewResponse represents the overview statistics
type RecordingStatsOverviewResponse struct {
	TotalRecordings     int64   `json:"total_recordings"`
	TotalDuration       int64   `json:"total_duration"` // in seconds
	CompletedRecordings int64   `json:"completed_recordings"`
	PendingRecordings   int64   `json:"pending_recordings"`
	FailedRecordings    int64   `json:"failed_recordings"`
	AvgDuration         float64 `json:"avg_duration"`
	TodayRecordings     int64   `json:"today_recordings"`
}

// RecordingStatsBySceneResponse represents statistics by scene
type RecordingStatsBySceneResponse struct {
	Scene      string  `json:"scene"`
	Count      int64   `json:"count"`
	Duration   int64   `json:"duration"`
	Percentage float64 `json:"percentage"`
}

// RecordingStatsBySourceResponse represents statistics by source
type RecordingStatsBySourceResponse struct {
	Source     string  `json:"source"`
	Count      int64   `json:"count"`
	Duration   int64   `json:"duration"`
	Percentage float64 `json:"percentage"`
}

// RecordingStatsByTenantResponse represents statistics by tenant
type RecordingStatsByTenantResponse struct {
	TenantID   int64  `json:"tenant_id"`
	TenantName string `json:"tenant_name"`
	Count      int64  `json:"count"`
	Duration   int64  `json:"duration"`
}

// DurationDistributionResponse represents duration distribution
type DurationDistributionResponse struct {
	Range      string  `json:"range"` // e.g., "0-5min", "5-10min"
	Count      int64   `json:"count"`
	Percentage float64 `json:"percentage"`
}

// DailyStatsResponse represents daily statistics
type DailyStatsResponse struct {
	Date     string `json:"date"`
	Count    int64  `json:"count"`
	Duration int64  `json:"duration"`
}

// Recording Operations DTOs

// TriggerTranscribeRequest represents the request for triggering transcription
type TriggerTranscribeRequest struct {
	Force bool `json:"force,omitempty"` // Force re-transcribe even if already done
}

// TriggerAnalyzeRequest represents the request for triggering analysis
type TriggerAnalyzeRequest struct {
	Force bool `json:"force,omitempty"` // Force re-analyze even if already done
}

// TriggerCleanRequest represents the request for triggering text cleaning
type TriggerCleanRequest struct {
	Force bool `json:"force,omitempty"` // Force re-clean even if already done
}

// AnalysisFeedbackRequest represents feedback on analysis results
type AnalysisFeedbackRequest struct {
	Rating  int     `json:"rating"` // 1-5
	Comment *string `json:"comment,omitempty"`
}

// BatchTranscribeRequest represents the request for batch transcription
type BatchTranscribeRequest struct {
	RecordingIDs []int64 `json:"recording_ids"`
}

// BatchDeleteRequest represents the request for batch deletion
type BatchDeleteRequest struct {
	RecordingIDs []int64 `json:"recording_ids"`
}

// ConfirmActionRequest represents the request for confirming follow-up action
type ConfirmActionRequest struct {
	Action string  `json:"action"` // e.g., "call", "message", "visit"
	Notes  *string `json:"notes,omitempty"`
}

// GenerateOpeningScriptRequest represents the request for generating opening script
type GenerateOpeningScriptRequest struct {
	Context *string `json:"context,omitempty"`
}

// GenerateOperationsPlanRequest represents the request for generating operations plan
type GenerateOperationsPlanRequest struct {
	Context *string `json:"context,omitempty"`
}

type GenerateFollowUpDraftRequest struct {
	TenantID     *int64   `json:"tenant_id,omitempty"`
	RecordingID  *int64   `json:"recording_id,omitempty"`
	EncounterID  *int64   `json:"encounter_id,omitempty"`
	DoctorName   string   `json:"doctor_name,omitempty"`
	PatientName  string   `json:"patient_name,omitempty"`
	RecordedAt   string   `json:"recorded_at,omitempty"`
	Transcript   string   `json:"transcript"`
	Background   string   `json:"background,omitempty"`
	Instructions []string `json:"instructions,omitempty"`
}

type GenerateFollowUpTaskItem struct {
	Title          string   `json:"title"`
	ContactTime    string   `json:"contact_time"`
	Purpose        string   `json:"purpose"`
	Background     string   `json:"background,omitempty"`
	Script         string   `json:"script"`
	Evidence       string   `json:"evidence,omitempty"`
	ContactMethod  string   `json:"contact_method,omitempty"`
	Executor       string   `json:"executor,omitempty"`
	EditableFields []string `json:"editable_fields,omitempty"`
}

type GenerateFollowUpDraftResponse struct {
	RequestID  string                     `json:"request_id,omitempty"`
	Provider   string                     `json:"provider,omitempty"`
	ModelCode  string                     `json:"model_code,omitempty"`
	PromptCode string                     `json:"prompt_code,omitempty"`
	RawContent string                     `json:"raw_content,omitempty"`
	Tasks      []GenerateFollowUpTaskItem `json:"tasks"`
	Usage      map[string]int             `json:"usage,omitempty"`
	Cost       map[string]any             `json:"cost,omitempty"`
	LatencyMS  int                        `json:"latency_ms,omitempty"`
}

// PlayURLResponse represents the play URL response
type PlayURLResponse struct {
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`
}

type TrialAgreementStatusResponse struct {
	AgreementType    string  `json:"agreement_type"`
	AgreementVersion string  `json:"agreement_version"`
	Accepted         bool    `json:"accepted"`
	AcceptedAt       *string `json:"accepted_at,omitempty"`
}

type AcceptTrialAgreementRequest struct {
	AgreementType    string `json:"agreement_type"`
	AgreementVersion string `json:"agreement_version"`
}

// LearningRecommendationResponse represents learning recommendation
type LearningRecommendationResponse struct {
	Recommendations []RecommendationItem `json:"recommendations"`
}

// RecommendationItem represents a recommendation item
type RecommendationItem struct {
	Title       string `json:"title"`
	Description string `json:"description"`
	Priority    string `json:"priority"` // "high", "medium", "low"
}

// Medical Recording specific DTOs

// QualityControlDashboardResponse represents the quality control dashboard
type QualityControlDashboardResponse struct {
	TotalRecordings  int64        `json:"total_recordings"`
	QualifiedCount   int64        `json:"qualified_count"`
	UnqualifiedCount int64        `json:"unqualified_count"`
	AvgScore         float64      `json:"avg_score"`
	TopIssues        []IssueCount `json:"top_issues"`
}

// IssueCount represents an issue and its count
type IssueCount struct {
	Issue string `json:"issue"`
	Count int64  `json:"count"`
}

// DoctorAbilityRankingResponse represents doctor ability ranking
type DoctorAbilityRankingResponse struct {
	EmployeeID     int64              `json:"employee_id"`
	EmployeeName   string             `json:"employee_name"`
	RecordingCount int64              `json:"recording_count"`
	AvgScore       float64            `json:"avg_score"`
	Rank           int                `json:"rank"`
	StageScores    map[string]float64 `json:"stage_scores,omitempty"`
	SegueAvg       float64            `json:"segue_avg,omitempty"`
	SegueTrend     float64            `json:"segue_trend,omitempty"`
	StrongestDim   string             `json:"strongest_dimension,omitempty"`
	WeakestDim     string             `json:"weakest_dimension,omitempty"`
	AcceptanceRate float64            `json:"patient_acceptance_rate,omitempty"`
	EmotionRate    float64            `json:"emotion_improvement_rate,omitempty"`
	CriticalGaps   int64              `json:"critical_gap_count,omitempty"`
}

// DoctorAbilityDetailResponse represents detailed doctor ability
type DoctorAbilityDetailResponse struct {
	EmployeeID           int64    `json:"employee_id"`
	EmployeeName         string   `json:"employee_name"`
	RecordingCount       int64    `json:"recording_count"`
	TotalDuration        int64    `json:"total_duration"` // in seconds
	CommunicationScore   float64  `json:"communication_score"`
	ProfessionalismScore float64  `json:"professionalism_score"`
	EmpathyScore         float64  `json:"empathy_score"`
	EfficiencyScore      float64  `json:"efficiency_score"`
	RecentTrend          string   `json:"recent_trend"` // "improving", "stable", "declining"
	Strengths            []string `json:"strengths"`
	Weaknesses           []string `json:"weaknesses"`
}

// CommunicationAnalysisResponse represents communication analysis
type CommunicationAnalysisResponse struct {
	TotalRecordings       int64                          `json:"total_recordings"`
	AvgCommunicationScore float64                        `json:"avg_communication_score"`
	TopCommunicators      []DoctorAbilityRankingResponse `json:"top_communicators"`
	CommonIssues          []IssueCount                   `json:"common_issues"`
}

// WeeklyMeetingMaterialResponse represents weekly meeting material
type WeeklyMeetingMaterialResponse struct {
	WeekStart                 string                            `json:"week_start"`
	WeekEnd                   string                            `json:"week_end"`
	RoleCode                  string                            `json:"role_code,omitempty"`
	WeekLabel                 string                            `json:"week_label,omitempty"`
	Highlights                []string                          `json:"highlights"`
	BestPractices             []BestPracticeItem                `json:"best_practices"`
	ImprovementAreas          []string                          `json:"improvement_areas"`
	WeeklyStats               *WeeklyMeetingStats               `json:"weekly_stats,omitempty"`
	BenchmarkStudy            *WeeklyMeetingBenchmarkStudy      `json:"benchmark_study,omitempty"`
	ProblemReview             *WeeklyMeetingProblemReview       `json:"problem_review,omitempty"`
	ActionTracking            []WeeklyMeetingActionTrackingItem `json:"action_tracking,omitempty"`
	ActionTrackingEmptyReason string                            `json:"action_tracking_empty_reason,omitempty"`
	NextFocus                 []string                          `json:"next_focus,omitempty"`
}

type WeeklyMeetingStats struct {
	TotalRecordings    int64                              `json:"total_recordings"`
	PreviousRecordings int64                              `json:"previous_recordings"`
	AvgScore           float64                            `json:"avg_score"`
	PreviousAvgScore   float64                            `json:"previous_avg_score"`
	DealCount          int64                              `json:"deal_count"`
	PreviousDealCount  int64                              `json:"previous_deal_count"`
	WeakestDimension   string                             `json:"weakest_dimension,omitempty"`
	DimensionChanges   []WeeklyMeetingDimensionChangeItem `json:"dimension_changes,omitempty"`
}

type WeeklyMeetingDimensionChangeItem struct {
	Dimension  string  `json:"dimension"`
	Current    float64 `json:"current"`
	Previous   float64 `json:"previous"`
	Delta      float64 `json:"delta"`
	Trend      string  `json:"trend,omitempty"`
	Conclusion string  `json:"conclusion,omitempty"`
}

type WeeklyMeetingBenchmarkStudy struct {
	ClipID             int64    `json:"clip_id"`
	RecordingID        int64    `json:"recording_id"`
	EmployeeID         int64    `json:"employee_id"`
	EmployeeName       string   `json:"employee_name"`
	Dimension          string   `json:"dimension"`
	Score              float64  `json:"score"`
	ScoreText          string   `json:"score_text,omitempty"`
	SceneName          string   `json:"scene_name,omitempty"`
	InsightSummary     string   `json:"insight_summary,omitempty"`
	ClipText           string   `json:"clip_text,omitempty"`
	LearningPoints     []string `json:"learning_points,omitempty"`
	UsedInMeetings     int64    `json:"used_in_meetings,omitempty"`
	AudioStartSeconds  *int     `json:"audio_start_seconds,omitempty"`
	AudioEndSeconds    *int     `json:"audio_end_seconds,omitempty"`
	AlreadyInBenchmark bool     `json:"already_in_benchmark"`
}

type WeeklyMeetingProblemReview struct {
	RecordingID       int64    `json:"recording_id"`
	EmployeeID        int64    `json:"employee_id"`
	EmployeeName      string   `json:"employee_name"`
	SceneName         string   `json:"scene_name,omitempty"`
	SelectionReason   string   `json:"selection_reason,omitempty"`
	OverallScore      float64  `json:"overall_score"`
	OverallScoreText  string   `json:"overall_score_text,omitempty"`
	PrimaryDimension  string   `json:"primary_dimension,omitempty"`
	PrimaryScore      float64  `json:"primary_score,omitempty"`
	PrimaryScoreText  string   `json:"primary_score_text,omitempty"`
	Evidence          []string `json:"evidence,omitempty"`
	Diagnosis         string   `json:"diagnosis,omitempty"`
	CoachingScript    string   `json:"coaching_script,omitempty"`
	GenerationMethod  string   `json:"generation_method,omitempty"`
	GenerationStatus  string   `json:"generation_status,omitempty"`
	FallbackReason    string   `json:"fallback_reason,omitempty"`
	PromptCode        string   `json:"prompt_code,omitempty"`
	ModelCode         string   `json:"model_code,omitempty"`
	LLMRequestID      string   `json:"llm_request_id,omitempty"`
	AudioStartSeconds *int     `json:"audio_start_seconds,omitempty"`
	AudioEndSeconds   *int     `json:"audio_end_seconds,omitempty"`
}

type WeeklyMeetingActionTrackingItem struct {
	Title            string `json:"title"`
	DecisionText     string `json:"decision_text,omitempty"`
	Description      string `json:"description,omitempty"`
	Outcome          string `json:"outcome,omitempty"`
	FollowUpAdvice   string `json:"follow_up_advice,omitempty"`
	Status           string `json:"status,omitempty"`
	StatusLabel      string `json:"status_label,omitempty"`
	OwnerName        string `json:"owner_name,omitempty"`
	DueDate          string `json:"due_date,omitempty"`
	TaskStatus       string `json:"task_status,omitempty"`
	TaskStatusLabel  string `json:"task_status_label,omitempty"`
	Dimension        string `json:"dimension,omitempty"`
	CurrentScoreText string `json:"current_score_text,omitempty"`
	DeltaText        string `json:"delta_text,omitempty"`
}

type MorningMeetingReviewItem struct {
	RecordingID       int64    `json:"recording_id"`
	EmployeeID        int64    `json:"employee_id"`
	EmployeeName      string   `json:"employee_name"`
	RoleCode          string   `json:"role_code"`
	SceneName         string   `json:"scene_name,omitempty"`
	ReviewDate        string   `json:"review_date"`
	MeetingDate       string   `json:"meeting_date"`
	SelectionReason   string   `json:"selection_reason"`
	OverallScore      float64  `json:"overall_score"`
	OverallScoreText  string   `json:"overall_score_text"`
	PrimaryDimension  string   `json:"primary_dimension,omitempty"`
	PrimaryScore      float64  `json:"primary_score,omitempty"`
	PrimaryScoreText  string   `json:"primary_score_text,omitempty"`
	Evidence          []string `json:"evidence,omitempty"`
	Diagnosis         string   `json:"diagnosis,omitempty"`
	CoachingScript    string   `json:"coaching_script,omitempty"`
	GenerationMethod  string   `json:"generation_method,omitempty"`
	GenerationStatus  string   `json:"generation_status,omitempty"`
	FallbackReason    string   `json:"fallback_reason,omitempty"`
	PromptCode        string   `json:"prompt_code,omitempty"`
	ModelCode         string   `json:"model_code,omitempty"`
	LLMRequestID      string   `json:"llm_request_id,omitempty"`
	SourceRecordCount int64    `json:"source_record_count,omitempty"`
	AudioStartSeconds *int     `json:"audio_start_seconds,omitempty"`
	AudioEndSeconds   *int     `json:"audio_end_seconds,omitempty"`
	UsedAt            string   `json:"used_at,omitempty"`
}

type MorningMeetingMaterialResponse struct {
	MeetingDate       string                     `json:"meeting_date"`
	ReviewDate        string                     `json:"review_date"`
	RoleCode          string                     `json:"role_code"`
	SourceRecordCount int64                      `json:"source_record_count,omitempty"`
	UsableRecordCount int64                      `json:"usable_record_count,omitempty"`
	EmptyStateMessage string                     `json:"empty_state_message,omitempty"`
	Highlights        []string                   `json:"highlights,omitempty"`
	BestPractices     []BestPracticeItem         `json:"best_practices,omitempty"`
	ImprovementAreas  []string                   `json:"improvement_areas,omitempty"`
	TodayReview       *MorningMeetingReviewItem  `json:"today_review,omitempty"`
	AttentionItems    []string                   `json:"attention_items,omitempty"`
	PraiseItems       []MorningMeetingPraiseItem `json:"praise_items,omitempty"`
}

type MorningMeetingPraiseItem struct {
	Text  string `json:"text"`
	Quote string `json:"quote,omitempty"`
}

type MarkMorningMeetingUsedRequest struct {
	RoleCode    string `json:"role_code"`
	MeetingDate string `json:"meeting_date"`
}

// BestPracticeItem represents a best practice item
type BestPracticeItem struct {
	RecordingID  int64  `json:"recording_id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	EmployeeName string `json:"employee_name"`
}

// WeeklySummaryResponse represents weekly summary
type WeeklySummaryResponse struct {
	WeekStart                string                         `json:"week_start"`
	WeekEnd                  string                         `json:"week_end"`
	TotalRecordings          int64                          `json:"total_recordings"`
	AvgScore                 float64                        `json:"avg_score"`
	TopPerformers            []DoctorAbilityRankingResponse `json:"top_performers"`
	KeyInsights              []string                       `json:"key_insights"`
	Week                     *WeeklySummaryWeek             `json:"week,omitempty"`
	RecordingCount           int64                          `json:"recording_count,omitempty"`
	RecordingCountPrev       int64                          `json:"recording_count_prev,omitempty"`
	Attention                []WeeklySummaryAttentionItem   `json:"attention,omitempty"`
	Highlights               []WeeklySummaryHighlightItem   `json:"highlights,omitempty"`
	PatientStatus            map[string]int64               `json:"patient_status,omitempty"`
	CoreBlockers             []WeeklySummaryBlockerItem     `json:"core_blockers,omitempty"`
	HighlightCandidatesTotal int64                          `json:"highlight_candidates_total,omitempty"`
	HighlightCandidates      []WeeklySummaryCandidateItem   `json:"highlight_candidates,omitempty"`
}

type WeeklySummaryWeek struct {
	Start  string `json:"start"`
	End    string `json:"end"`
	Offset int    `json:"offset"`
}

type WeeklySummaryAttentionItem struct {
	EmployeeID      *int64    `json:"employee_id,omitempty"`
	EmployeeName    string    `json:"employee_name"`
	Type            string    `json:"type"`
	Dimension       string    `json:"dimension"`
	Trend           []float64 `json:"trend,omitempty"`
	CriticalSummary string    `json:"critical_summary,omitempty"`
	RecordingIDs    []int64   `json:"recording_ids,omitempty"`
}

type WeeklySummaryHighlightItem struct {
	EmployeeID    *int64   `json:"employee_id,omitempty"`
	EmployeeName  string   `json:"employee_name"`
	Type          string   `json:"type"`
	Dimension     string   `json:"dimension"`
	HighlightText string   `json:"highlight_text,omitempty"`
	Value         *float64 `json:"value,omitempty"`
	RecordingIDs  []int64  `json:"recording_ids,omitempty"`
}

type WeeklySummaryBlockerItem struct {
	Blocker string `json:"blocker"`
	Count   int64  `json:"count"`
}

type WeeklySummaryCandidateItem struct {
	RecordingID        int64   `json:"recording_id"`
	RecordedAt         *string `json:"recorded_at,omitempty"`
	EmployeeID         *int64  `json:"employee_id,omitempty"`
	EmployeeName       string  `json:"employee_name"`
	PatientName        *string `json:"patient_name,omitempty"`
	HighlightText      string  `json:"highlight_text"`
	SuggestedDimension *string `json:"suggested_dimension,omitempty"`
}

// TeamTrendsResponse represents team trends
type TeamTrendsResponse struct {
	Period             string                 `json:"period,omitempty"` // "daily", "weekly", "monthly"
	Data               []TrendDataPoint       `json:"data,omitempty"`
	DateFrom           string                 `json:"date_from,omitempty"`
	DateTo             string                 `json:"date_to,omitempty"`
	DimensionTrends    []TeamTrendDimension   `json:"dimension_trends,omitempty"`
	PatientStatusTrend TeamTrendPatientStatus `json:"patient_status_trend,omitempty"`
	CoreBlockers       []TeamTrendBlocker     `json:"core_blockers,omitempty"`
}

type TeamTrendDimension struct {
	Group  string  `json:"group"`
	Label  string  `json:"label"`
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Change float64 `json:"change"`
}

type TeamTrendPatientStatus struct {
	StartAcceptanceRate         float64 `json:"start_acceptance_rate"`
	EndAcceptanceRate           float64 `json:"end_acceptance_rate"`
	StartEmotionImprovementRate float64 `json:"start_emotion_improvement_rate"`
	EndEmotionImprovementRate   float64 `json:"end_emotion_improvement_rate"`
}

type TeamTrendBlocker struct {
	Blocker string `json:"blocker"`
	Count   int64  `json:"count"`
}

type TeamAbilityRadarScore struct {
	Name  string  `json:"name"`
	Score float64 `json:"score"`
}

type TeamAbilityRadar struct {
	Current  []TeamAbilityRadarScore `json:"current"`
	Previous []TeamAbilityRadarScore `json:"previous"`
	Weakest  []string                `json:"weakest"`
}

type TeamAbilityEmployeeMatrixItem struct {
	EmployeeID  int64              `json:"employee_id"`
	Name        string             `json:"name"`
	Overall     float64            `json:"overall"`
	Stages      map[string]float64 `json:"stages"`
	SampleCount int64              `json:"sample_count"`
}

type TeamAbilityGrowthPoint struct {
	Month string  `json:"month"`
	Score float64 `json:"score"`
}

type TeamAbilityHighlights struct {
	FastestGrowth TeamAbilityFastestGrowth `json:"fastest_growth"`
	MostStable    TeamAbilityMostStable    `json:"most_stable"`
}

type TeamAbilityFastestGrowth struct {
	Name   string  `json:"name"`
	Change float64 `json:"change"`
}

type TeamAbilityMostStable struct {
	Name     string  `json:"name"`
	Variance float64 `json:"variance"`
}

type TeamAbilityResponse struct {
	TeamRadar      TeamAbilityRadar                `json:"team_radar"`
	EmployeeMatrix []TeamAbilityEmployeeMatrixItem `json:"employee_matrix"`
	GrowthTrend    []TeamAbilityGrowthPoint        `json:"growth_trend"`
	Highlights     TeamAbilityHighlights           `json:"highlights"`
}

type ManagementEvent struct {
	ID            int64                  `json:"id"`
	TenantID      int64                  `json:"tenant_id"`
	EventDate     string                 `json:"event_date"`
	EventType     string                 `json:"event_type"`
	Title         string                 `json:"title"`
	Description   string                 `json:"description,omitempty"`
	RoleType      string                 `json:"role_type"`
	DimensionCode string                 `json:"dimension_code"`
	Status        string                 `json:"status"`
	Meta          map[string]interface{} `json:"meta,omitempty"`
	CreatedBy     int64                  `json:"created_by"`
	CreatedAt     string                 `json:"created_at"`
	UpdatedAt     string                 `json:"updated_at"`
}

type ManagementEventListResponse struct {
	Items []ManagementEvent `json:"items"`
}

type CreateManagementEventRequest struct {
	EventDate     string                 `json:"event_date"`
	EventType     string                 `json:"event_type"`
	Title         string                 `json:"title"`
	Description   string                 `json:"description"`
	RoleType      string                 `json:"role_type"`
	DimensionCode string                 `json:"dimension_code"`
	Meta          map[string]interface{} `json:"meta"`
}

type ManagementRiskCard struct {
	ID              string   `json:"id"`
	Type            string   `json:"type"`
	Priority        int      `json:"priority"`
	Title           string   `json:"title"`
	Description     string   `json:"description,omitempty"`
	Evidence        []string `json:"evidence,omitempty"`
	RoleCode        string   `json:"role_code,omitempty"`
	EmployeeID      int64    `json:"employee_id,omitempty"`
	EmployeeName    string   `json:"employee_name,omitempty"`
	RecordingID     int64    `json:"recording_id,omitempty"`
	DimensionCode   string   `json:"dimension_code,omitempty"`
	Score           float64  `json:"score,omitempty"`
	Confidence      string   `json:"confidence,omitempty"` // high/medium/low
	SuggestedAction string   `json:"suggested_action,omitempty"`
	SecondaryAction string   `json:"secondary_action,omitempty"`
	TertiaryAction  string   `json:"tertiary_action,omitempty"`
	CreatedAt       string   `json:"created_at,omitempty"`
}

type ManagementRiskSection struct {
	Key   string               `json:"key"`
	Title string               `json:"title"`
	Items []ManagementRiskCard `json:"items"`
}

type ManagementRisksResponse struct {
	Period   string                  `json:"period"`
	Sections []ManagementRiskSection `json:"sections"`
}

type MarkManagementRiskHandledRequest struct {
	RiskID string `json:"risk_id"`
}

type BenchmarkClip struct {
	ID               int64    `json:"id"`
	TenantID         int64    `json:"tenant_id"`
	RecordingID      int64    `json:"recording_id"`
	EmployeeID       int64    `json:"employee_id"`
	EmployeeName     string   `json:"employee_name"`
	RoleCode         string   `json:"role_code"`
	Dimension        string   `json:"dimension"`
	Score            float64  `json:"score"`
	ClipText         string   `json:"clip_text"`
	ContextText      string   `json:"context_text,omitempty"`
	UseWhen          string   `json:"use_when,omitempty"`
	AIComment        string   `json:"ai_comment,omitempty"`
	LearningPoints   []string `json:"learning_points,omitempty"`
	Source           string   `json:"source"`
	Status           string   `json:"status"`
	Confidence       string   `json:"confidence,omitempty"`
	RecordedAt       string   `json:"recorded_at,omitempty"`
	SceneType        string   `json:"scene_type,omitempty"`
	AudioStartSecond *int     `json:"audio_start_seconds,omitempty"`
	AudioEndSecond   *int     `json:"audio_end_seconds,omitempty"`
	UsedInMeetings   int      `json:"used_in_meetings"`
	AcceptedAt       *string  `json:"accepted_at,omitempty"`
	RejectedAt       *string  `json:"rejected_at,omitempty"`
	CreatedAt        string   `json:"created_at"`
	UpdatedAt        string   `json:"updated_at"`
}

type BenchmarkClipListResponse struct {
	Items    []BenchmarkClip `json:"items"`
	Total    int64           `json:"total"`
	Page     int             `json:"page"`
	PageSize int             `json:"page_size"`
}

type CreateManualBenchmarkClipRequest struct {
	RoleCode   string  `json:"role_code"`
	Dimension  string  `json:"dimension"`
	Score      float64 `json:"score"`
	ClipText   string  `json:"clip_text"`
	Confidence string  `json:"confidence"`
}

type UpdateBenchmarkClipStatusRequest struct {
	AIComment      string   `json:"ai_comment"`
	LearningPoints []string `json:"learning_points"`
}

type MarkBenchmarkMeetingUsedRequest struct {
	RecordingID int64  `json:"recording_id"`
	RoleCode    string `json:"role_code"`
	MeetingType string `json:"meeting_type"`
}

type PushBenchmarkClipRequest struct {
	TargetEmployeeIDs []int64 `json:"target_employee_ids"`
	Note              string  `json:"note"`
}

type BenchmarkClipPushRecord struct {
	ID                 int64   `json:"id"`
	BenchmarkClipID    int64   `json:"benchmark_clip_id"`
	TargetEmployeeID   int64   `json:"target_employee_id"`
	TargetEmployeeName string  `json:"target_employee_name"`
	Note               string  `json:"note,omitempty"`
	Status             string  `json:"status"`
	PushedBy           int64   `json:"pushed_by"`
	PushedAt           string  `json:"pushed_at"`
	AcknowledgedAt     *string `json:"acknowledged_at,omitempty"`
	CreatedAt          string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
}

type BenchmarkClipPushStatistics struct {
	TotalPushed       int64   `json:"total_pushed"`
	AcknowledgedCount int64   `json:"acknowledged_count"`
	LearningRate      float64 `json:"learning_rate"`
}

type EmployeeLearningTask struct {
	PushID             int64    `json:"id"`
	ClipID             int64    `json:"clip_id"`
	Dimension          string   `json:"dimension"`
	Score              float64  `json:"score"`
	RoleCode           string   `json:"role_code"`
	EmployeeName       string   `json:"employee_name"`
	ClipText           string   `json:"clip_text"`
	AIComment          string   `json:"ai_comment"`
	LearningPoints     []string `json:"learning_points"`
	PushedByName       string   `json:"pushed_by_name"`
	Note               string   `json:"note"`
	PushedAt           string   `json:"pushed_at"`
	Status             string   `json:"status"`
	AcknowledgedAt     *string  `json:"acknowledged_at,omitempty"`
	BenchmarkClipID    int64    `json:"benchmark_clip_id,omitempty"`
	TargetEmployeeID   int64    `json:"target_employee_id,omitempty"`
	TargetEmployeeName string   `json:"target_employee_name,omitempty"`
}

type EmployeeLearningTaskListResponse struct {
	Items    []EmployeeLearningTask `json:"items"`
	Total    int64                  `json:"total"`
	Page     int                    `json:"page"`
	PageSize int                    `json:"page_size"`
}

// TrendDataPoint represents a data point in trend
type TrendDataPoint struct {
	Date           string  `json:"date"`
	AvgScore       float64 `json:"avg_score"`
	RecordingCount int64   `json:"recording_count"`
}

// AddBestPracticeRequest represents the request for adding best practice
type AddBestPracticeRequest struct {
	Title       string   `json:"title"`
	Description *string  `json:"description,omitempty"`
	Category    *string  `json:"category,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// FollowUpGenerationModeResponse represents follow-up task generation mode
type FollowUpGenerationModeResponse struct {
	TenantID  int64      `json:"tenant_id"`
	Mode      string     `json:"mode"` // "auto", "manual", "hybrid"
	AutoRules JSONObject `json:"auto_rules,omitempty"`
}

// UpdateFollowUpGenerationModeRequest represents the request for updating generation mode
type UpdateFollowUpGenerationModeRequest struct {
	Mode      string     `json:"mode"`
	AutoRules JSONObject `json:"auto_rules,omitempty"`
}

// ConfirmFollowUpTasksRequest represents the request for confirming follow-up tasks
type ConfirmFollowUpTasksRequest struct {
	TaskIDs []int64 `json:"task_ids"`
}

// InstitutionRuleConfigListRequest represents the request for listing rule configs
type InstitutionRuleConfigListRequest struct {
	RuleType *string `json:"rule_type,omitempty"`
	IsActive *bool   `json:"is_active,omitempty"`
	Page     int     `json:"page"`
	PageSize int     `json:"page_size"`
}

// CreateInstitutionRuleConfigRequest represents the request for creating rule config
type CreateInstitutionRuleConfigRequest struct {
	RuleType   string     `json:"rule_type"`
	RuleConfig JSONObject `json:"rule_config"`
	IsActive   bool       `json:"is_active"`
}

// UpdateInstitutionRuleConfigRequest represents the request for updating rule config
type UpdateInstitutionRuleConfigRequest struct {
	RuleConfig *JSONObject `json:"rule_config,omitempty"`
	IsActive   *bool       `json:"is_active,omitempty"`
}

// RecordingAnalysisSettingsResponse represents recording analysis settings
type RecordingAnalysisSettingsResponse struct {
	TenantID           int64      `json:"tenant_id"`
	EnableAutoAnalysis bool       `json:"enable_auto_analysis"`
	AnalysisPrompts    []string   `json:"analysis_prompts"`
	QualityThresholds  JSONObject `json:"quality_thresholds"`
}

// Recording Task DTOs

// TaskStatsDayCount 工作台“近 7 天复诊”单日计数。
type TaskStatsDayCount struct {
	Date  string `json:"date"`
	Count int64  `json:"count"`
}

// RecordingTaskStatsResponse represents task statistics
type RecordingTaskStatsResponse struct {
	PendingTasks            int64               `json:"pending_tasks,omitempty"`
	AssignedTasks           int64               `json:"assigned_tasks,omitempty"`
	TotalTasks              int64               `json:"total_tasks"`
	ExecutorUnassignedTasks int64               `json:"executor_unassigned_tasks"`
	ExecutorAssignedTasks   int64               `json:"executor_assigned_tasks"`
	CompletedTasks          int64               `json:"completed_tasks"`
	CancelledTasks          int64               `json:"cancelled_tasks"`
	ReturnedTasks           int64               `json:"returned_tasks"`
	OverdueTasks            int64               `json:"overdue_tasks"`
	ConnectedTasks          int64               `json:"connected_tasks"`
	HelpNeededTasks         int64               `json:"help_needed_tasks"`
	EscalatedTasks          int64               `json:"escalated_tasks"`
	PendingEscalations      int64               `json:"pending_escalations"`
	CompletionRate          float64             `json:"completion_rate"`
	ContactableTasks        int64               `json:"contactable_tasks"`
	ConnectionRate          float64             `json:"connection_rate"`
	HelpRate                float64             `json:"help_rate"`
	EscalationResolveRate   float64             `json:"escalation_resolve_rate"`
	PatientReplyRate        float64             `json:"patient_reply_rate"`
	RevisitAttendanceRate   float64             `json:"revisit_attendance_rate"`
	IssueResolutionRate     float64             `json:"issue_resolution_rate"`
	ByTaskCategory          map[string]int64    `json:"by_task_category,omitempty"`
	AnonymousTasks          int64               `json:"anonymous_tasks"`
	ByPriority              map[string]int64    `json:"by_priority,omitempty"`
	ByRecordingRole         map[string]int64    `json:"by_recording_role,omitempty"`
	UpcomingRevisitTasks    int64               `json:"upcoming_revisit_tasks,omitempty"`
	UpcomingRevisitByDay    []TaskStatsDayCount `json:"upcoming_revisit_by_day,omitempty"`
	ExpectedRevisitTasks    int64               `json:"expected_revisit_tasks,omitempty"`
	AttendedRevisitTasks    int64               `json:"attended_revisit_tasks,omitempty"`
	// 工作台口径：待执行任务数、其中逾期数，以及按执行人的分布。
	// 之前这些数字是前端把全部待办翻页拉回来自己数的。
	OpenTasks        int64           `json:"open_tasks"`
	OpenUnreadTasks  int64           `json:"open_unread_tasks"`
	OpenOverdueTasks int64           `json:"open_overdue_tasks"`
	ByExecutor       []ExecutorStats `json:"by_executor,omitempty"`
}

// ExecutorStats 是按执行人聚合的待执行任务分布（employee_id=0 表示未指定执行人）。
type ExecutorStats struct {
	EmployeeID int64  `json:"employee_id"`
	Name       string `json:"name"`
	Pending    int64  `json:"pending"`
	Overdue    int64  `json:"overdue"`
}

// DailyBriefingResponse represents daily briefing
type DailyBriefingResponse struct {
	Date              string `json:"date"`
	TodayTasks        int64  `json:"today_tasks"`
	CompletedTasks    int64  `json:"completed_tasks"`
	PendingTasks      int64  `json:"pending_tasks,omitempty"`
	ToExecuteTasks    int64  `json:"to_execute_tasks"`
	HighPriorityTasks int64  `json:"high_priority_tasks"`
	Summary           string `json:"summary"`
}

// TaskListRequest represents the request for listing tasks
type TaskListRequest struct {
	TenantID  *int64  `json:"tenant_id,omitempty"`
	TenantIDs []int64 `json:"tenant_ids,omitempty"`
	// ViewerEmployeeID 用于随访数据可见范围过滤；为空表示沿用原有租户级查询。
	// 署名：Codex
	// 时间：2026-09-11
	ViewerEmployeeID *int64      `json:"viewer_employee_id,omitempty"`
	RecordingID      *int64      `json:"recording_id,omitempty"`
	CustomerID       *int64      `json:"customer_id,omitempty"`
	AssignedTo       *int64      `json:"assigned_to,omitempty"`
	AssignmentStatus *string     `json:"assignment_status,omitempty"`
	ExecutionStatus  *string     `json:"execution_status,omitempty"`
	IsOverdue        *bool       `json:"is_overdue,omitempty"`
	Status           *TaskStatus `json:"status,omitempty"`
	TaskType         *TaskType   `json:"task_type,omitempty"`
	Keyword          *string     `json:"keyword,omitempty"`
	DepartmentID     *int64      `json:"department_id,omitempty"`
	DoctorName       *string     `json:"doctor_name,omitempty"`
	HasTargetDate    bool        `json:"has_target_date,omitempty"`
	Priority         *string     `json:"priority,omitempty"`
	DueBucket        *string     `json:"due_bucket,omitempty"`
	Sort             *string     `json:"sort,omitempty"`
	StartDate        *time.Time  `json:"start_date,omitempty"`
	EndDate          *time.Time  `json:"end_date,omitempty"`
	Page             int         `json:"page"`
	PageSize         int         `json:"page_size"`
}

// TaskResponse represents a task response
type TaskResponse struct {
	ID                    int64    `json:"id"`
	TenantID              int64    `json:"tenant_id"`
	RecordingID           int64    `json:"recording_id"`
	TaskType              string   `json:"task_type"`
	Title                 string   `json:"title"`
	Description           *string  `json:"description,omitempty"`
	CustomerName          *string  `json:"customer_name,omitempty"`
	RecordingCustomerName *string  `json:"recording_customer_name,omitempty"`
	CustomerPhone         *string  `json:"customer_phone,omitempty"`
	Priority              *string  `json:"priority,omitempty"`
	Script                *string  `json:"script,omitempty"`
	ContactReason         *string  `json:"contact_reason,omitempty"`
	Background            *string  `json:"background,omitempty"`
	Evidence              *string  `json:"evidence,omitempty"`
	ContactMethod         *string  `json:"contact_method,omitempty"`
	DoctorName            *string  `json:"doctor_name,omitempty"`
	TaskCategory          *string  `json:"task_category,omitempty"`
	AnonymousPatient      bool     `json:"anonymous_patient"`
	PatientAge            *int     `json:"patient_age,omitempty"`
	PatientGender         *string  `json:"patient_gender,omitempty"`
	PhoneScript           *string  `json:"phone_script,omitempty"`
	WechatContent         *string  `json:"wechat_content,omitempty"`
	ExecutionResult       *string  `json:"execution_result,omitempty"`
	ExecutionDifficulty   *string  `json:"execution_difficulty,omitempty"`
	DoctorEscalation      *string  `json:"doctor_escalation,omitempty"`
	EscalationStatus      *string  `json:"escalation_status,omitempty"`
	EscalationResolution  *string  `json:"escalation_resolution,omitempty"`
	NextContactAt         *string  `json:"next_contact_at,omitempty"`
	TimeBasis             *string  `json:"time_basis,omitempty"`
	DepartmentName        *string  `json:"department_name,omitempty"`
	QuestionFocus         *string  `json:"question_focus,omitempty"`
	EscalationHint        *string  `json:"escalation_hint,omitempty"`
	RiskLevel             *string  `json:"risk_level,omitempty"`
	RiskNotes             *string  `json:"risk_notes,omitempty"`
	ComplianceNotes       *string  `json:"compliance_notes,omitempty"`
	PatientReplied        *bool    `json:"patient_replied,omitempty"`
	RevisitAttended       *bool    `json:"revisit_attended,omitempty"`
	IssueResolved         *bool    `json:"issue_resolved,omitempty"`
	PatientUnderstanding  *string  `json:"patient_understanding,omitempty"`
	SourceType            *string  `json:"source_type,omitempty"`
	SourceTypeLabel       *string  `json:"source_type_label,omitempty"`
	SourceDetail          *string  `json:"source_detail,omitempty"`
	SourceDetailLabel     *string  `json:"source_detail_label,omitempty"`
	AssignedTo            *int64   `json:"assigned_to,omitempty"`
	AssignedToName        *string  `json:"assigned_to_name,omitempty"`
	AssignedBy            *int64   `json:"assigned_by,omitempty"`
	AssignmentStatus      *string  `json:"assignment_status,omitempty"`
	ExecutionStatus       *string  `json:"execution_status,omitempty"`
	IsOverdue             bool     `json:"is_overdue"`
	RecordingRoleCategory *string  `json:"recording_role_category,omitempty"`
	RecordingRoleLabel    *string  `json:"recording_role_label,omitempty"`
	RecordingOwnerName    *string  `json:"recording_owner_name,omitempty"`
	Status                string   `json:"status,omitempty"`
	DueDate               *string  `json:"due_date,omitempty"`
	DueAt                 *string  `json:"due_at,omitempty"`
	CompletedAt           *string  `json:"completed_at,omitempty"`
	CompletedBy           *int64   `json:"completed_by,omitempty"`
	CancelledAt           *string  `json:"cancelled_at,omitempty"`
	CancelReason          *string  `json:"cancel_reason,omitempty"`
	ReturnedAt            *string  `json:"returned_at,omitempty"`
	ReturnedBy            *int64   `json:"returned_by,omitempty"`
	ReturnReason          *string  `json:"return_reason,omitempty"`
	VisitAt               *string  `json:"visit_at,omitempty"`
	TargetDate            *string  `json:"target_date,omitempty"`
	Diagnosis             *string  `json:"diagnosis,omitempty"`
	TreatmentSummary      *string  `json:"treatment_summary,omitempty"`
	DoctorOrders          *string  `json:"doctor_orders,omitempty"`
	Medications           *string  `json:"medications,omitempty"`
	DoctorEmployeeID      *int64   `json:"doctor_employee_id,omitempty"`
	LastContactRound      int      `json:"last_contact_round"`
	LastEscalationRound   int      `json:"last_escalation_round"`
	ReopenedFromRound     *int     `json:"reopened_from_round,omitempty"`
	IntentCode            *string  `json:"intent_code,omitempty"`
	SignalSubset          []string `json:"signal_subset,omitempty"`
	// 候选信号 / 情况（本任务提出，含审核状态），执行页历史用。
	Candidates  []SignalCandidateItem `json:"candidates,omitempty"`
	Contacts    []TaskContact         `json:"contacts,omitempty"`
	Escalations []TaskEscalation      `json:"escalations,omitempty"`
	CreatedAt   string                `json:"created_at"`
	UpdatedAt   string                `json:"updated_at"`
}

// BatchAssignTasksRequest represents the request for batch assigning tasks
type BatchAssignTasksRequest struct {
	TaskIDs    []int64 `json:"task_ids"`
	AssignedTo int64   `json:"assigned_to"`
}

// CompleteTaskRequest represents the request for completing a task
type CompleteTaskRequest struct {
	Notes                *string    `json:"notes,omitempty"`
	ExecutionResult      *string    `json:"execution_result,omitempty"`
	ExecutionDifficulty  *string    `json:"execution_difficulty,omitempty"`
	DoctorEscalation     *string    `json:"doctor_escalation,omitempty"`
	NextContactAt        *time.Time `json:"next_contact_at,omitempty"`
	TimeBasis            *string    `json:"time_basis,omitempty"`
	PatientReplied       *bool      `json:"patient_replied,omitempty"`
	RevisitAttended      *bool      `json:"revisit_attended,omitempty"`
	IssueResolved        *bool      `json:"issue_resolved,omitempty"`
	PatientUnderstanding *string    `json:"patient_understanding,omitempty"`
	// 随访闭环（定稿清单 v1）：一次主选择 + 每次联系一条记录 + 红黄升级。
	Label        *string  `json:"label,omitempty"`
	Signals      []string `json:"signals,omitempty"`
	IssueTags    []string `json:"issue_tags,omitempty"`
	KeyFacts     *string  `json:"key_facts,omitempty"`
	Reason       *string  `json:"reason,omitempty"`
	Note         *string  `json:"note,omitempty"`
	Severity     *string  `json:"severity,omitempty"`
	IssueSummary *string  `json:"issue_summary,omitempty"`
	// 意图 / 结果 / 原因枚举（字典校验；结果必须属于任务意图，outcome 由结果枚举决定）。
	ResultCode *string `json:"result_code,omitempty"`
	ReasonCode *string `json:"reason_code,omitempty"`
	// 候选信号：执行页「+ 新信号」加的字典外名称（默认红级，进本机构候选池，医生/管理确认后转正）。
	CandidateSignals []string `json:"candidate_signals,omitempty"`
	// 候选沟通情况：执行页「+ 新情况」加的字典外名称（进本机构候选池，医生/管理确认后转正）。
	CandidateSituations []string `json:"candidate_situations,omitempty"`
}

// CancelTaskRequest represents the request for cancelling a task
type CancelTaskRequest struct {
	Reason string `json:"reason"`
}

// ReturnTaskRequest represents the request for returning an unsuitable task.
// 退回必须提供原因，原因会保存到任务字段并写入统一任务留痕。
// 署名：Codex
// 时间：2026-09-12
type ReturnTaskRequest struct {
	Reason string `json:"reason"`
}

type CompletePatientRequest struct {
	Name   string  `json:"name"`
	Phone  string  `json:"phone"`
	Age    *int    `json:"age,omitempty"`
	Gender *string `json:"gender,omitempty"`
}

// EmployeePartnershipListRequest represents the request for listing partnerships
type EmployeePartnershipListRequest struct {
	EmployeeID   *int64  `json:"employee_id,omitempty"`
	PartnerID    *int64  `json:"partner_id,omitempty"`
	Relationship *string `json:"relationship,omitempty"`
	Page         int     `json:"page"`
	PageSize     int     `json:"page_size"`
}

// CreateEmployeePartnershipRequest represents the request for creating partnership
type CreateEmployeePartnershipRequest struct {
	EmployeeID   int64  `json:"employee_id"`
	PartnerID    int64  `json:"partner_id"`
	Relationship string `json:"relationship"`
}

// Recording Dashboard DTOs

// DailyReportResponse represents daily report
type DailyReportResponse struct {
	Date            string                         `json:"date"`
	TotalRecordings int64                          `json:"total_recordings"`
	TotalDuration   int64                          `json:"total_duration"`
	AvgScore        float64                        `json:"avg_score"`
	TopPerformers   []DoctorAbilityRankingResponse `json:"top_performers"`
	KeyMetrics      JSONObject                     `json:"key_metrics"`
	Revenue         *DashboardRevenue              `json:"revenue,omitempty"`
	Pipeline        *DashboardPipeline             `json:"pipeline,omitempty"`
	EmployeeRanking []DashboardEmployeeRankingItem `json:"employee_ranking,omitempty"`
	AmountTrend     []DashboardAmountTrendItem     `json:"amount_trend,omitempty"`
	Insight         *string                        `json:"insight,omitempty"`
}

// DiagnosisResponse represents diagnosis
type DiagnosisResponse struct {
	OverallHealth   string                          `json:"overall_health"` // "excellent", "good", "fair", "poor"
	Issues          []IssueCount                    `json:"issues"`
	Recommendations []string                        `json:"recommendations"`
	Trends          []TrendDataPoint                `json:"trends"`
	DataQuality     *DashboardDataQuality           `json:"data_quality,omitempty"`
	Funnel          []DashboardFunnelStage          `json:"funnel,omitempty"`
	ConcernDist     []DashboardConcernDistribution  `json:"concern_distribution,omitempty"`
	EmployeeDetails []DashboardEmployeeDiagnosisRow `json:"employee_diagnosis,omitempty"`
}

// UpdateTargetRequest represents the request for updating target
type UpdateTargetRequest struct {
	Month                string   `json:"month"` // YYYY-MM
	Target               float64  `json:"target"`
	TenantID             *int64   `json:"tenant_id,omitempty"`
	MonthlyRevenueTarget *float64 `json:"monthly_revenue_target,omitempty"`
}

// FunnelDetailResponse represents funnel detail
type FunnelDetailResponse struct {
	Stage      string  `json:"stage"`
	Count      int64   `json:"count"`
	Percentage float64 `json:"percentage"`
	DropRate   float64 `json:"drop_rate"`
}

type DashboardRevenue struct {
	TotalAmount     float64  `json:"total_amount"`
	DealCount       int64    `json:"deal_count"`
	DealRate        float64  `json:"deal_rate"`
	AvgDealAmount   float64  `json:"avg_deal_amount"`
	ConfirmedCount  int64    `json:"confirmed_count"`
	TotalRecordings int64    `json:"total_recordings"`
	ActiveEmployees int64    `json:"active_employees"`
	Target          *float64 `json:"target,omitempty"`
	TargetProgress  *float64 `json:"target_progress,omitempty"`
	MomAmount       *float64 `json:"mom_amount,omitempty"`
	MomDealRate     *float64 `json:"mom_deal_rate,omitempty"`
	MomAvgAmount    *float64 `json:"mom_avg_amount,omitempty"`
}

type DashboardPipeline struct {
	FollowingCount         int64    `json:"following_count"`
	Active7DCount          int64    `json:"active_7d_count"`
	OverdueCount           int64    `json:"overdue_count"`
	AvgDealAmount          float64  `json:"avg_deal_amount"`
	HistoricalRecoveryRate *float64 `json:"historical_recovery_rate,omitempty"`
}

type DashboardEmployeeRankingItem struct {
	EmployeeID         int64    `json:"employee_id"`
	Name               string   `json:"name"`
	DealAmount         float64  `json:"deal_amount"`
	DealRate           float64  `json:"deal_rate"`
	Consultations      int64    `json:"consultations"`
	AvgDealAmount      float64  `json:"avg_deal_amount"`
	FollowingCount     int64    `json:"following_count"`
	OverdueCount       int64    `json:"overdue_count"`
	AbilityScore       *float64 `json:"ability_score,omitempty"`
	AbilitySampleCount int64    `json:"ability_sample_count"`
}

type DashboardAmountTrendItem struct {
	Date     string  `json:"date"`
	Amount   float64 `json:"amount"`
	DealRate float64 `json:"deal_rate"`
}

type DashboardDataQuality struct {
	RecordingCount      int64   `json:"recording_count"`
	AnalysisSuccessRate float64 `json:"analysis_success_rate"`
}

type DashboardFunnelStage struct {
	Key    string   `json:"key"`
	Label  string   `json:"label"`
	Count  int64    `json:"count"`
	Amount *float64 `json:"amount,omitempty"`
	Rate   *float64 `json:"rate,omitempty"`
}

type DashboardConcernDistribution struct {
	Reason     string  `json:"reason"`
	Label      string  `json:"label"`
	Count      int64   `json:"count"`
	Percentage float64 `json:"percentage"`
}

type DashboardEmployeeDiagnosisRow struct {
	EmployeeID     int64   `json:"employee_id"`
	Name           string  `json:"name"`
	Consultations  int64   `json:"consultations"`
	DealCount      int64   `json:"deal_count"`
	DealRate       float64 `json:"deal_rate"`
	DealAmount     float64 `json:"deal_amount"`
	AvgDealAmount  float64 `json:"avg_deal_amount"`
	FollowingCount int64   `json:"following_count"`
	OverdueCount   int64   `json:"overdue_count"`
}

type DashboardFunnelDetailByEmployee struct {
	EmployeeID   int64  `json:"employee_id"`
	Name         string `json:"name"`
	Count        int64  `json:"count"`
	OverdueCount int64  `json:"overdue_count"`
}

type DashboardFunnelDetailResponse struct {
	StageKey   string                            `json:"stage_key"`
	StageLabel string                            `json:"stage_label"`
	TotalCount int64                             `json:"total_count"`
	ByEmployee []DashboardFunnelDetailByEmployee `json:"by_employee"`
}

// Recording Prompt DTOs

// RecordingPromptListRequest represents the request for listing prompts
type RecordingPromptListRequest struct {
	Code     *string `json:"code,omitempty"`
	Name     *string `json:"name,omitempty"`
	IsActive *bool   `json:"is_active,omitempty"`
	Page     int     `json:"page"`
	PageSize int     `json:"page_size"`
}

// Front-desk Analysis DTOs

// ShiftAnalysisCreateReq represents a request to create a shift analysis
type ShiftAnalysisCreateReq struct {
	RecordingID               int64                  `json:"recording_id"`
	EmployeeID                int64                  `json:"employee_id"`
	ShiftDate                 string                 `json:"shift_date"`
	ShiftType                 string                 `json:"shift_type"`
	RecordingDurationSeconds  int                    `json:"recording_duration_seconds"`
	EstimatedInteractionCount int                    `json:"estimated_interaction_count"`
	EstimatedAppointmentCount int                    `json:"estimated_appointment_count"`
	EstimatedWalkinCount      int                    `json:"estimated_walkin_count"`
	AnalysisJSON              map[string]interface{} `json:"analysis_json"`
	Transcript                *string                `json:"transcript"`
}

// ShiftAnalysisDTO represents a shift analysis
type ShiftAnalysisDTO struct {
	ID                        int64                  `json:"id"`
	TenantID                  int64                  `json:"tenant_id"`
	RecordingID               int64                  `json:"recording_id"`
	EmployeeID                int64                  `json:"employee_id"`
	ShiftDate                 string                 `json:"shift_date"`
	ShiftType                 string                 `json:"shift_type"`
	RecordingDurationSeconds  int                    `json:"recording_duration_seconds"`
	EstimatedInteractionCount int                    `json:"estimated_interaction_count"`
	EstimatedAppointmentCount int                    `json:"estimated_appointment_count"`
	EstimatedWalkinCount      int                    `json:"estimated_walkin_count"`
	AnalysisJSON              map[string]interface{} `json:"analysis_json"`
	CreatedAt                 string                 `json:"created_at"`
}

// DailyReportDTO represents a daily report
type DailyReportDTO struct {
	ID                         int64                  `json:"id"`
	TenantID                   int64                  `json:"tenant_id"`
	ReportDate                 string                 `json:"report_date"`
	TotalEstimatedInteractions int                    `json:"total_estimated_interactions"`
	EstimatedAppointmentCount  int                    `json:"estimated_appointment_count"`
	EstimatedWalkinCount       int                    `json:"estimated_walkin_count"`
	EstimatedWalkinCaptureRate float64                `json:"estimated_walkin_capture_rate"`
	TopQuestions               map[string]interface{} `json:"top_questions"`
	CompetitorMentions         map[string]interface{} `json:"competitor_mentions"`
	DoctorInquiries            map[string]interface{} `json:"doctor_inquiries"`
	ChannelFeedback            map[string]interface{} `json:"channel_feedback"`
	LostReasons                map[string]interface{} `json:"lost_reasons"`
	RiskEventCount             int                    `json:"risk_event_count"`
	TestimonialMaterials       map[string]interface{} `json:"testimonial_materials"`
	CreatedAt                  string                 `json:"created_at"`
}

// KnowledgeBaseDTO represents a knowledge base
type KnowledgeBaseDTO struct {
	ID        int64                  `json:"id"`
	TenantID  int64                  `json:"tenant_id"`
	KBType    string                 `json:"kb_type"`
	Content   map[string]interface{} `json:"content"`
	Version   int                    `json:"version"`
	Status    string                 `json:"status"`
	UpdatedAt string                 `json:"updated_at"`
	CreatedAt string                 `json:"created_at"`
}

// CreateRecordingPromptRequest represents the request for creating prompt
type CreateRecordingPromptRequest struct {
	Code         string     `json:"code"`
	Name         string     `json:"name"`
	Description  *string    `json:"description,omitempty"`
	Category     *string    `json:"category,omitempty"`
	SystemPrompt string     `json:"system_prompt"`
	PromptText   string     `json:"prompt_text"`
	OutputSchema JSONObject `json:"output_schema,omitempty"`
	Version      *string    `json:"version,omitempty"`
	Variables    []string   `json:"variables,omitempty"`
	IsActive     bool       `json:"is_active"`
}

// UpdateRecordingPromptRequest represents the request for updating prompt
type UpdateRecordingPromptRequest struct {
	Name         *string    `json:"name,omitempty"`
	Description  *string    `json:"description,omitempty"`
	Category     *string    `json:"category,omitempty"`
	SystemPrompt *string    `json:"system_prompt,omitempty"`
	PromptText   *string    `json:"prompt_text,omitempty"`
	OutputSchema JSONObject `json:"output_schema,omitempty"`
	Version      *string    `json:"version,omitempty"`
	Variables    []string   `json:"variables,omitempty"`
	IsActive     *bool      `json:"is_active,omitempty"`
}

// TestPromptRequest represents the request for testing prompt
type TestPromptRequest struct {
	Variables JSONObject `json:"variables"`
}

// TestPromptResponse represents the response for testing prompt
type TestPromptResponse struct {
	RenderedPrompt string `json:"rendered_prompt"`
	TestResult     string `json:"test_result"`
}

// RecordingPromptTenantConfigListRequest represents the request for listing tenant configs
type RecordingPromptTenantConfigListRequest struct {
	PromptCode *string `json:"prompt_code,omitempty"`
	IsActive   *bool   `json:"is_active,omitempty"`
	Page       int     `json:"page"`
	PageSize   int     `json:"page_size"`
}

// CreateRecordingPromptTenantConfigRequest represents the request for creating tenant config
type CreateRecordingPromptTenantConfigRequest struct {
	PromptCode string `json:"prompt_code"`
	PromptText string `json:"prompt_text"`
	IsActive   bool   `json:"is_active"`
}

// UpdateRecordingPromptTenantConfigRequest represents the request for updating tenant config
type UpdateRecordingPromptTenantConfigRequest struct {
	PromptText *string `json:"prompt_text,omitempty"`
	IsActive   *bool   `json:"is_active,omitempty"`
}

// ===== Lingce Sales DTOs =====

// CreateLingceSalesProspectRequest represents request to create a prospect
type CreateLingceSalesProspectRequest struct {
	InstitutionName  string     `json:"institution_name"`
	InstitutionType  string     `json:"institution_type"`
	InstitutionScale string     `json:"institution_scale"`
	Region           string     `json:"region"`
	ContactName      string     `json:"contact_name"`
	ContactRole      string     `json:"contact_role"`
	ContactPhone     string     `json:"contact_phone"`
	ContactWechat    string     `json:"contact_wechat,omitempty"`
	DecisionStage    string     `json:"decision_stage"`
	DealProbability  string     `json:"deal_probability"`
	Source           string     `json:"source,omitempty"`
	AssignedTo       *int64     `json:"assigned_to,omitempty"`
	NextFollowUpAt   *time.Time `json:"next_follow_up_at,omitempty"`
	Notes            string     `json:"notes,omitempty"`
}

// UpdateLingceSalesProspectRequest represents request to update a prospect
type UpdateLingceSalesProspectRequest struct {
	InstitutionName    *string    `json:"institution_name,omitempty"`
	InstitutionType    *string    `json:"institution_type,omitempty"`
	InstitutionScale   *string    `json:"institution_scale,omitempty"`
	Region             *string    `json:"region,omitempty"`
	ContactName        *string    `json:"contact_name,omitempty"`
	ContactRole        *string    `json:"contact_role,omitempty"`
	ContactPhone       *string    `json:"contact_phone,omitempty"`
	ContactWechat      *string    `json:"contact_wechat,omitempty"`
	DecisionStage      *string    `json:"decision_stage,omitempty"`
	DealProbability    *string    `json:"deal_probability,omitempty"`
	BudgetSignal       *string    `json:"budget_signal,omitempty"`
	InternalSupporters *string    `json:"internal_supporters,omitempty"`
	InternalBlockers   *string    `json:"internal_blockers,omitempty"`
	AssignedTo         *int64     `json:"assigned_to,omitempty"`
	NextAction         *string    `json:"next_action,omitempty"`
	NextFollowUpAt     *time.Time `json:"next_follow_up_at,omitempty"`
	Status             *string    `json:"status,omitempty"`
	LostReason         *string    `json:"lost_reason,omitempty"`
	Notes              *string    `json:"notes,omitempty"`
}

// LingceSalesProspectResponse represents prospect response
type LingceSalesProspectResponse struct {
	ID                 int64      `json:"id"`
	TenantID           int64      `json:"tenant_id"`
	InstitutionName    string     `json:"institution_name"`
	InstitutionType    string     `json:"institution_type"`
	InstitutionScale   string     `json:"institution_scale"`
	Region             string     `json:"region"`
	ContactName        string     `json:"contact_name"`
	ContactRole        string     `json:"contact_role"`
	ContactPhone       string     `json:"contact_phone"`
	ContactWechat      string     `json:"contact_wechat,omitempty"`
	PainPoints         JSONObject `json:"pain_points,omitempty"`
	DecisionStage      string     `json:"decision_stage"`
	DealProbability    string     `json:"deal_probability"`
	BudgetSignal       string     `json:"budget_signal,omitempty"`
	CompetitorMentions JSONObject `json:"competitor_mentions,omitempty"`
	DecisionChain      JSONObject `json:"decision_chain,omitempty"`
	InternalSupporters string     `json:"internal_supporters,omitempty"`
	InternalBlockers   string     `json:"internal_blockers,omitempty"`
	Source             string     `json:"source"`
	AssignedTo         *int64     `json:"assigned_to,omitempty"`
	NextAction         string     `json:"next_action,omitempty"`
	NextFollowUpAt     *string    `json:"next_follow_up_at,omitempty"`
	Status             string     `json:"status"`
	WonAt              *string    `json:"won_at,omitempty"`
	LostReason         string     `json:"lost_reason,omitempty"`
	Notes              string     `json:"notes,omitempty"`
	CreatedAt          string     `json:"created_at"`
	UpdatedAt          string     `json:"updated_at"`
}

// LingceSalesProspectListRequest represents request to list prospects
type LingceSalesProspectListRequest struct {
	TenantID        int64   `json:"tenant_id"`
	DecisionStage   *string `json:"decision_stage,omitempty"`
	DealProbability *string `json:"deal_probability,omitempty"`
	AssignedTo      *int64  `json:"assigned_to,omitempty"`
	Status          *string `json:"status,omitempty"`
	Page            int     `json:"page"`
	PageSize        int     `json:"page_size"`
}

// ConfirmStageChangeRequest represents request to confirm a stage change
type ConfirmStageChangeRequest struct {
	ToStage string `json:"to_stage"`
	Reason  string `json:"reason,omitempty"`
}

// LingceSalesStageChangeResponse represents stage change response
type LingceSalesStageChangeResponse struct {
	ID          int64  `json:"id"`
	ProspectID  int64  `json:"prospect_id"`
	RecordingID *int64 `json:"recording_id,omitempty"`
	FromStage   string `json:"from_stage"`
	ToStage     string `json:"to_stage"`
	ChangeType  string `json:"change_type"`
	Reason      string `json:"reason,omitempty"`
	ChangedBy   *int64 `json:"changed_by,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// AssociateRecordingToProspectRequest represents request to associate a recording to a prospect
type AssociateRecordingToProspectRequest struct {
	ProspectID          int64  `json:"prospect_id"`
	ConversationType    string `json:"conversation_type"`
	ConversationPurpose string `json:"conversation_purpose"`
}
