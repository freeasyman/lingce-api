package emrrecord

// 医生我与患者分析 / 沟通复盘（SEGUE）产品侧生成。
//
// 迁移来源：lingce-worker internal/analysis/conversion_parallel.go 的 doctor_patient
// 管线（doctor_patient_core_v1 + doctor_patient_supporting_details_v1），以及它的
// 落库副作用（recordings.analysis_result / recording_analysis_results /
// recording_segue_scores）。提示词原样从 recording_analysis_prompts 读取，包含
// 机构覆盖（recording_analysis_tenant_configs），代码不重写提示词内容。
//
// 计费：本文件只做“听写病历已购/有效”的闸门检查，绝不产生新的扣量。一次接诊的
// 唯一扣量点仍是 EMR 草稿生成入口的 emr.visit（1 人次）。分析被 emr.visit 包含，
// 因此当该接诊的草稿扣量已落账时，本文件用 emr.quality（免费动作）复查开通+有效期；
// 否则用 emr.visit 做完整闸门检查。详细取舍见 /tmp/doctor-patient-to-tingxie.md。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
)

const (
	doctorPatientCorePromptCode       = "doctor_patient_core_v1"
	doctorPatientSupportingPromptCode = "doctor_patient_supporting_details_v1"
	doctorPatientPipelineCode         = "doctor_patient"
	doctorPatientPipelineVersion      = "v1"
	doctorPatientBundleVersion        = "doctor_patient_analysis_v1"
	billingGateActionQuality          = "emr.quality"
)

const doctorPatientAntiSchemaEchoInstruction = "【禁止回显 Schema】你上一次输出的是 JSON Schema 本身，而不是分析结果。请重新输出：顶层必须直接是业务字段（doctor_patient_view、management_signals、scene_type、scene_type_label、scene_reason、customer、customer_context_tags、quality_review、work_record、pool_reason），每个字段都填入这通录音的真实内容；严禁输出 type、required、properties、$defs、items、enum 等 schema 关键字作为输出内容。"

// doctorPatientLLM 是本模块依赖的最小模型调用能力；生产为 *llmgateway.Client。
type doctorPatientLLM interface {
	TextInference(ctx context.Context, req llmgateway.TextInferenceRequest) (*llmgateway.TextInferenceResponse, error)
}

// doctorPatientGateError 标记闸门拒绝，任务调度据此不把业务未开通/到期当作可重试故障。
type doctorPatientGateError struct {
	err error
}

func (e *doctorPatientGateError) Error() string {
	if e == nil || e.err == nil {
		return "doctor patient gate rejected"
	}
	return e.err.Error()
}

func (e *doctorPatientGateError) Unwrap() error { return e.err }

var errDoctorPatientAnalysisInProgress = errors.New("doctor patient analysis already running for recording")

// errDoctorPatientRecordingNotFound 用于任务层区分“录音已删除/不存在”的永久错误，
// 不再做无意义的模型重试。
var errDoctorPatientRecordingNotFound = errors.New("doctor patient recording not found")

// DoctorPatientAnalysisOutcome 是单次产品侧分析的结果摘要，供任务日志/运维入口使用。
type DoctorPatientAnalysisOutcome struct {
	RecordingID      int64    `json:"recording_id"`
	Status           string   `json:"status"` // completed | skipped | in_progress
	CoreReused       bool     `json:"core_reused"`
	SupportingReused bool     `json:"supporting_reused"`
	SupportingStatus string   `json:"supporting_status"`
	PromptCodes      []string `json:"prompt_codes"`
	ModelCode        string   `json:"model_code,omitempty"`
}

type doctorPatientRecording struct {
	ID                   int64
	TenantID             int64
	EmployeeID           int64
	CustomerID           int64
	Duration             int64
	ResolvedPipelineCode string
	Transcript           string
	AnalysisResult       map[string]any
}

type doctorPatientPrompt struct {
	Code           string
	SystemPrompt   string
	UserTemplate   string
	OutputSchema   string
	Temperature    float64
	MaxTokens      int
	TimeoutSeconds int
}

type doctorPatientModelConfig struct {
	FunctionType string
	Provider     string
	ModelCode    string
}

type doctorPatientPromptResult struct {
	PromptCode string
	Parsed     map[string]any
	RawContent string
	RequestID  string
	ModelCode  string
	TokensUsed int
	Cost       float64
}

func (h *InternalHandler) doctorPatientLLMClient() doctorPatientLLM {
	if h == nil {
		return nil
	}
	if h.doctorPatientLLM != nil {
		return h.doctorPatientLLM
	}
	if h.llm != nil {
		return h.llm
	}
	return nil
}

// RunDoctorPatientAnalysis 是产品侧生成入口：检查门禁、读取录音与提示词、调用模型、
// 合并并写入 recordings.analysis_result / recording_analysis_results /
// recording_segue_scores。force=false 时对已完成结果幂等跳过；force=true 用于运营重算。
//
// 本函数绝不调用 billing.Service.Deduct：听写病历的 emr.visit 已覆盖本分析。
func (h *InternalHandler) RunDoctorPatientAnalysis(ctx context.Context, tenantID, recordingID int64, force bool) (*DoctorPatientAnalysisOutcome, error) {
	if h == nil || h.pool == nil {
		return nil, fmt.Errorf("doctor patient analysis: database pool is not configured")
	}
	if tenantID <= 0 || recordingID <= 0 {
		return nil, fmt.Errorf("doctor patient analysis: tenant_id 和 recording_id 必须为正数")
	}
	client := h.doctorPatientLLMClient()
	if client == nil {
		return nil, fmt.Errorf("doctor patient analysis: LLM client is not configured")
	}

	// 同一录音同一时刻只允许一个分析实例（跨进程也生效）。任务表本身也会用
	// FOR UPDATE SKIP LOCKED 防并发；这里为手动重算/同步入口补一层数据库锁。
	release, locked, err := h.acquireDoctorPatientLock(ctx, recordingID)
	if err != nil {
		return nil, fmt.Errorf("doctor patient analysis: acquire lock: %w", err)
	}
	if !locked {
		return &DoctorPatientAnalysisOutcome{RecordingID: recordingID, Status: "in_progress"}, errDoctorPatientAnalysisInProgress
	}
	defer release()

	rec, err := h.loadDoctorPatientRecording(ctx, tenantID, recordingID)
	if err != nil {
		return nil, err
	}
	// 本迁移只负责 doctor_patient 路由；若录音明确路由到 doctor/其他管线，
	// 不自动改写其分析（运营显式 force 可以重算）。
	if !force && rec.ResolvedPipelineCode != "" && rec.ResolvedPipelineCode != doctorPatientPipelineCode {
		return &DoctorPatientAnalysisOutcome{RecordingID: recordingID, Status: "skipped"}, nil
	}
	if !force && doctorPatientResultComplete(rec.AnalysisResult) {
		return &DoctorPatientAnalysisOutcome{RecordingID: recordingID, Status: "skipped"}, nil
	}
	if strings.TrimSpace(rec.Transcript) == "" {
		return nil, fmt.Errorf("doctor patient analysis: recording %d has no transcript", recordingID)
	}

	// 门禁在模型调用之前；未开通/过期/额度不足直接返回，不进入任何 LLM 调用。
	if err := h.checkDoctorPatientGate(ctx, tenantID, recordingID); err != nil {
		return nil, err
	}

	corePrompt, err := h.loadDoctorPatientPrompt(ctx, tenantID, doctorPatientCorePromptCode)
	if err != nil {
		return nil, fmt.Errorf("doctor patient analysis: load core prompt: %w", err)
	}
	if corePrompt == nil {
		return nil, fmt.Errorf("doctor patient analysis: 没有可用的提示词 %s", doctorPatientCorePromptCode)
	}
	supportingPrompt, err := h.loadDoctorPatientPrompt(ctx, tenantID, doctorPatientSupportingPromptCode)
	if err != nil {
		return nil, fmt.Errorf("doctor patient analysis: load supporting prompt: %w", err)
	}
	modelCfg, err := h.loadDoctorPatientModelConfig(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("doctor patient analysis: load model config: %w", err)
	}

	catalog := h.loadDoctorPatientProductCatalog(ctx, rec.TenantID)
	doctorName := h.loadDoctorPatientDisplayName(ctx, rec)
	baseVars := h.doctorPatientTemplateVars(rec, catalog, doctorName)
	outcome := &DoctorPatientAnalysisOutcome{
		RecordingID:      recordingID,
		Status:           "completed",
		ModelCode:        modelCfg.ModelCode,
		SupportingStatus: "completed",
	}

	// --- Core 步骤：复用已落库的 active 结果，避免支持步失败重试时重复调用 core。---
	coreParsed, coreReused, coreResult, err := h.loadOrRunDoctorPatientCore(ctx, rec, modelCfg, corePrompt, baseVars, force)
	if err != nil {
		return nil, err
	}
	if coreReused {
		outcome.CoreReused = true
	}
	if coreResult != nil {
		outcome.PromptCodes = append(outcome.PromptCodes, doctorPatientCorePromptCode)
	}
	coreAggregate := buildDoctorPatientAggregate(rec, rec.Transcript, coreParsed, doctorPatientCorePromptCode)
	normalizeDoctorPatientQualityReview(coreAggregate)
	if err := applyDoctorPatientContentSeedQualityGate(coreAggregate); err != nil {
		return nil, err
	}
	// 标注中间态：支持步可以失败重试，页面此时仍能读到 core 的三栏/维度。
	coreAggregate["doctor_patient_core_status"] = "completed"
	coreAggregate["doctor_patient_analysis"] = doctorPatientMarker("core_only", "completed", "")
	if err := h.saveDoctorPatientAggregate(ctx, tenantID, recordingID, coreAggregate); err != nil {
		return nil, err
	}

	// --- Supporting 步骤。缺失提示词时与旧管线一致：保留 core 聚合。---
	supportingParsed := map[string]any(nil)
	supportingReused := false
	supportingStatus := "missing_prompt"
	if supportingPrompt != nil {
		supportingParsed, supportingReused, _, err = h.loadOrRunDoctorPatientSupporting(ctx, rec, modelCfg, supportingPrompt, baseVars, coreAggregate, force)
		if err != nil {
			// 保留 core 结果，任务层会把本次失败当作可重试错误；下一次重试会复用 core。
			return nil, fmt.Errorf("doctor patient analysis: supporting details failed: %w", err)
		}
		supportingStatus = "completed"
	}
	outcome.SupportingStatus = supportingStatus
	if supportingPrompt != nil && !supportingReused {
		outcome.PromptCodes = append(outcome.PromptCodes, doctorPatientSupportingPromptCode)
	}
	if supportingReused {
		outcome.SupportingReused = true
	}

	finalAggregate := doctorPatientCloneMap(coreAggregate)
	if len(supportingParsed) > 0 {
		supportingAggregate := buildDoctorPatientAggregate(rec, rec.Transcript, supportingParsed, doctorPatientSupportingPromptCode)
		applyDoctorPatientContentSeedQualityGate(supportingAggregate)
		mergeDoctorPatientAggregate(finalAggregate, supportingAggregate)
		normalizeDoctorPatientQualityReview(finalAggregate)
	}
	finalAggregate["doctor_patient_core_status"] = "completed"
	finalAggregate["doctor_patient_supporting_status"] = supportingStatus
	finalAggregate["doctor_patient_analysis"] = doctorPatientMarker("completed", "completed", supportingStatus)
	applyDoctorPatientSegueProjection(finalAggregate)

	if err := h.saveDoctorPatientAggregate(ctx, tenantID, recordingID, finalAggregate); err != nil {
		return nil, err
	}
	// 与 Worker 旧管线一致：两步式结果完成后停用旧的单提示词结果，避免消费方
	// 同时读到 doctor_patient_analysis_v1 与新两步结果。
	if _, err := h.pool.Exec(ctx, `
		UPDATE recording_analysis_results
		SET is_active = false
		WHERE recording_id = $1 AND prompt_code = 'doctor_patient_analysis_v1' AND is_active = true
	`, recordingID); err != nil {
		slog.Warn("doctor patient analysis: deactivate legacy prompt result failed", "recording_id", recordingID, "error", err)
	}
	if err := h.upsertDoctorPatientSegueScore(ctx, tenantID, rec, finalAggregate); err != nil {
		return nil, fmt.Errorf("doctor patient analysis: upsert segue score: %w", err)
	}
	return outcome, nil
}

func doctorPatientMarker(status, coreStatus, supportingStatus string) map[string]any {
	return map[string]any{
		"source":            "lingce-api",
		"status":            status,
		"core_status":       coreStatus,
		"supporting_status": supportingStatus,
		"bundle_version":    doctorPatientBundleVersion,
		"generated_at":      time.Now().UTC().Format(time.RFC3339),
	}
}

// doctorPatientResultComplete 判断已有结果是否已覆盖页面所需的“我与患者”三栏和
// SEGUE 明细。没有产品侧标记的历史结果（Worker 旧管线）也按字段兼容判断，避免对
// 已生成的历史录音重复调用模型。
func doctorPatientResultComplete(ar map[string]any) bool {
	if len(ar) == 0 {
		return false
	}
	if marker := doctorPatientMap(ar["doctor_patient_analysis"]); len(marker) > 0 {
		status := strings.TrimSpace(doctorPatientString(marker["status"]))
		if status == "core_only" || status == "in_progress" {
			return false
		}
		if status == "completed" {
			return true
		}
	}
	view := doctorPatientMap(ar["doctor_patient_view"])
	if len(view) == 0 {
		return false
	}
	withPatient := doctorPatientMap(view["with_patient"])
	hasColumn := false
	for _, key := range []string{"patient_column", "doctor_column", "relationship_column"} {
		if len(doctorPatientMap(withPatient[key])) > 0 {
			hasColumn = true
			break
		}
	}
	if !hasColumn {
		return false
	}
	quality := doctorPatientMap(ar["quality_review"])
	return len(doctorPatientItems(quality)) > 0 || len(doctorPatientMapSlice(quality["dimensions"])) > 0
}

func doctorPatientItems(quality map[string]any) []map[string]any {
	if len(quality) == 0 {
		return nil
	}
	return doctorPatientMapSlice(quality["items"])
}

func (h *InternalHandler) acquireDoctorPatientLock(ctx context.Context, recordingID int64) (func(), bool, error) {
	if h == nil || h.pool == nil {
		return func() {}, true, nil
	}
	conn, err := h.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, int32(20261227), int32(recordingID)).Scan(&locked); err != nil {
		conn.Release()
		return nil, false, err
	}
	if !locked {
		conn.Release()
		return nil, false, nil
	}
	release := func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = conn.Exec(unlockCtx, `SELECT pg_advisory_unlock($1, $2)`, int32(20261227), int32(recordingID))
		conn.Release()
	}
	return release, true, nil
}

func (h *InternalHandler) loadDoctorPatientRecording(ctx context.Context, tenantID, recordingID int64) (*doctorPatientRecording, error) {
	var (
		rec            doctorPatientRecording
		transcript     string
		cleaned        string
		analysisResult string
	)
	err := h.pool.QueryRow(ctx, `
		SELECT id, tenant_id, COALESCE(employee_id, 0), COALESCE(customer_id, 0),
		       COALESCE(duration, 0), COALESCE(resolved_pipeline_code, ''),
		       COALESCE(transcription_text, ''),
		       COALESCE(cleaned_transcription::text, ''),
		       COALESCE(analysis_result::text, '{}')
		FROM recordings
		WHERE id = $1 AND tenant_id = $2
	`, recordingID, tenantID).Scan(
		&rec.ID, &rec.TenantID, &rec.EmployeeID, &rec.CustomerID,
		&rec.Duration, &rec.ResolvedPipelineCode, &transcript, &cleaned, &analysisResult,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("doctor patient analysis: %w: recording %d not found for tenant %d", errDoctorPatientRecordingNotFound, recordingID, tenantID)
	}
	if err != nil {
		return nil, fmt.Errorf("doctor patient analysis: load recording: %w", err)
	}
	rec.Transcript = doctorPatientSourceText(cleaned, transcript)
	if strings.TrimSpace(analysisResult) != "" {
		_ = json.Unmarshal([]byte(analysisResult), &rec.AnalysisResult)
	}
	if rec.AnalysisResult == nil {
		rec.AnalysisResult = map[string]any{}
	}
	return &rec, nil
}

// doctorPatientSourceText 与 Worker analysis.BuildExecutionContext 对齐：
// 优先 cleaned_transcription 里的文本，取不到再退回原始 transcription_text。
func doctorPatientSourceText(cleanedRaw, transcriptRaw string) string {
	cleanedRaw = strings.TrimSpace(cleanedRaw)
	transcriptRaw = strings.TrimSpace(transcriptRaw)
	if cleanedRaw != "" {
		if text := doctorPatientExtractJSONText(cleanedRaw); text != "" {
			return text
		}
		return cleanedRaw
	}
	return transcriptRaw
}

func doctorPatientExtractJSONText(raw string) string {
	var parsed any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return ""
	}
	return doctorPatientFlattenText(parsed)
}

func doctorPatientFlattenText(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if text, ok := v["text"].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
		for _, key := range []string{"items", "segments", "dialogue", "content"} {
			if nested, ok := v[key]; ok {
				if out := doctorPatientFlattenText(nested); out != "" {
					return out
				}
			}
		}
	case []any:
		lines := make([]string, 0, len(v))
		roleLabels := map[string]string{"doctor": "医生", "patient": "患者", "customer": "客户", "consultant": "咨询师"}
		for _, item := range v {
			switch row := item.(type) {
			case string:
				if text := strings.TrimSpace(row); text != "" {
					lines = append(lines, text)
				}
			case map[string]any:
				text := strings.TrimSpace(doctorPatientString(row["text"]))
				if text == "" {
					text = strings.TrimSpace(doctorPatientString(row["content"]))
				}
				if text == "" {
					continue
				}
				role := strings.ToLower(strings.TrimSpace(doctorPatientString(row["role"])))
				if label := roleLabels[role]; label != "" {
					text = label + "：" + text
				}
				lines = append(lines, text)
			}
		}
		return strings.Join(lines, "\n")
	}
	return ""
}

func (h *InternalHandler) loadDoctorPatientPrompt(ctx context.Context, tenantID int64, code string) (*doctorPatientPrompt, error) {
	var (
		prompt                                   doctorPatientPrompt
		systemPrompt, userTemplate, outputSchema *string
	)
	err := h.pool.QueryRow(ctx, `
		SELECT code, system_prompt, user_prompt_template, output_schema::text
		FROM recording_analysis_prompts
		WHERE code = $1 AND is_active = true
		ORDER BY id DESC
		LIMIT 1
	`, code).Scan(&prompt.Code, &systemPrompt, &userTemplate, &outputSchema)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if systemPrompt != nil {
		prompt.SystemPrompt = *systemPrompt
	}
	if userTemplate != nil {
		prompt.UserTemplate = *userTemplate
	}
	if outputSchema != nil {
		prompt.OutputSchema = strings.TrimSpace(*outputSchema)
	}

	// 机构覆盖与 Worker loadPrompt 一致：非空字段覆盖，additional_instructions 追加到系统提示。
	var overrideSystem, overrideUser, overrideSchema, additional *string
	err = h.pool.QueryRow(ctx, `
		SELECT custom_system_prompt, custom_user_prompt_template, custom_output_schema, additional_instructions
		FROM recording_analysis_tenant_configs
		WHERE tenant_id = $1 AND prompt_code = $2 AND is_enabled = true
		ORDER BY priority DESC NULLS LAST, id DESC
		LIMIT 1
	`, tenantID, code).Scan(&overrideSystem, &overrideUser, &overrideSchema, &additional)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("load tenant prompt override %s: %w", code, err)
	}
	if err == nil {
		if overrideSystem != nil && strings.TrimSpace(*overrideSystem) != "" {
			prompt.SystemPrompt = strings.TrimSpace(*overrideSystem)
		}
		if overrideUser != nil && strings.TrimSpace(*overrideUser) != "" {
			prompt.UserTemplate = strings.TrimSpace(*overrideUser)
		}
		if overrideSchema != nil && strings.TrimSpace(*overrideSchema) != "" {
			prompt.OutputSchema = strings.TrimSpace(*overrideSchema)
		}
		if additional != nil && strings.TrimSpace(*additional) != "" {
			prompt.SystemPrompt = strings.TrimSpace(prompt.SystemPrompt + "\n\n" + *additional)
		}
	}

	// 与 Worker dRunPrompt 的默认值/最小值保持一致，避免模型输出被截断。
	prompt.Temperature = 0.7
	prompt.MaxTokens = 4000
	prompt.TimeoutSeconds = 120
	switch code {
	case doctorPatientCorePromptCode:
		if prompt.MaxTokens < 6000 {
			prompt.MaxTokens = 6000
		}
		if prompt.TimeoutSeconds < 180 {
			prompt.TimeoutSeconds = 180
		}
	case doctorPatientSupportingPromptCode:
		if prompt.MaxTokens < 7000 {
			prompt.MaxTokens = 7000
		}
		if prompt.TimeoutSeconds < 240 {
			prompt.TimeoutSeconds = 240
		}
	}
	return &prompt, nil
}

func (h *InternalHandler) loadDoctorPatientModelConfig(ctx context.Context, tenantID int64) (*doctorPatientModelConfig, error) {
	for _, functionType := range []string{"analysis", "emr_candidate_generation"} {
		cfg := &doctorPatientModelConfig{}
		err := h.pool.QueryRow(ctx, `
			SELECT COALESCE(function_type, ''), COALESCE(provider, ''), COALESCE(model_code, '')
			FROM llm_model_configs
			WHERE deleted_at IS NULL
			  AND COALESCE(is_active, true) = true
			  AND function_type = $2
			  AND tenant_id IN ($1, 0)
			ORDER BY CASE WHEN tenant_id = $1 THEN 0 ELSE 1 END,
			         CASE WHEN COALESCE(is_default, false) THEN 0 ELSE 1 END,
			         updated_at DESC, id DESC
			LIMIT 1
		`, tenantID, functionType).Scan(&cfg.FunctionType, &cfg.Provider, &cfg.ModelCode)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(cfg.Provider) == "" || strings.TrimSpace(cfg.ModelCode) == "" {
			continue
		}
		return cfg, nil
	}
	return nil, fmt.Errorf("没有可用的医生我与患者分析模型配置（analysis / emr_candidate_generation）")
}

func (h *InternalHandler) doctorPatientTemplateVars(rec *doctorPatientRecording, catalog, doctorName string) map[string]string {
	transcript := strings.TrimSpace(rec.Transcript)
	return map[string]string{
		"transcript":          transcript,
		"transcription":       transcript,
		"transcription_text":  transcript,
		"cleaned_text":        transcript,
		"product_catalog":     catalog,
		"role":                "医生",
		"role_label":          "医生",
		"role_code":           "doctor",
		"doctor_display_name": doctorName,
		"recording_id":        strconv.FormatInt(rec.ID, 10),
		"tenant_id":           strconv.FormatInt(rec.TenantID, 10),
		"duration_seconds":    strconv.FormatInt(rec.Duration, 10),
		"work_record_label":   "电子病案",
		"quality_framework":   "SEGUE质检",
	}
}

func (h *InternalHandler) loadDoctorPatientProductCatalog(ctx context.Context, tenantID int64) string {
	rows, err := h.pool.Query(ctx, `
		SELECT id, COALESCE(name, ''), COALESCE(aliases, '[]'::jsonb), COALESCE(price, 0),
		       COALESCE(applicable, ''), COALESCE(selling_point, ''),
		       COALESCE(upgrade_to, ''), COALESCE(combine_with, '')
		FROM products
		WHERE tenant_id = $1 AND status = 'active' AND is_template = false
		ORDER BY id
		LIMIT 200
	`, tenantID)
	if err != nil {
		slog.Warn("doctor patient analysis: load product catalog failed, continuing without catalog", "tenant_id", tenantID, "error", err)
		return doctorPatientEmptyProductCatalog()
	}
	defer rows.Close()
	lines := make([]string, 0, 32)
	for rows.Next() {
		var (
			id                                               int64
			name                                             string
			aliasesRaw                                       []byte
			price                                            float64
			applicable, sellingPoint, upgradeTo, combineWith string
		)
		if err := rows.Scan(&id, &name, &aliasesRaw, &price, &applicable, &sellingPoint, &upgradeTo, &combineWith); err != nil {
			slog.Warn("doctor patient analysis: scan product catalog failed, continuing", "tenant_id", tenantID, "error", err)
			return doctorPatientEmptyProductCatalog()
		}
		aliases := []string{}
		_ = json.Unmarshal(aliasesRaw, &aliases)
		fields := []string{
			fmt.Sprintf("id=%d", id),
			fmt.Sprintf("名称=%s", strings.TrimSpace(name)),
			fmt.Sprintf("价格=%.2f", price),
		}
		if value := strings.TrimSpace(strings.Join(aliases, " / ")); value != "" {
			fields = append(fields, "别名="+value)
		}
		if value := strings.TrimSpace(applicable); value != "" {
			fields = append(fields, "适用="+value)
		}
		if value := strings.TrimSpace(sellingPoint); value != "" {
			fields = append(fields, "卖点="+value)
		}
		if value := strings.TrimSpace(upgradeTo); value != "" {
			fields = append(fields, "升级="+value)
		}
		if value := strings.TrimSpace(combineWith); value != "" {
			fields = append(fields, "联合="+value)
		}
		lines = append(lines, "- "+strings.Join(fields, "；"))
	}
	if err := rows.Err(); err != nil {
		slog.Warn("doctor patient analysis: iterate product catalog failed, continuing", "tenant_id", tenantID, "error", err)
	}
	if len(lines) == 0 {
		return doctorPatientEmptyProductCatalog()
	}
	return strings.Join(lines, "\n")
}

func doctorPatientEmptyProductCatalog() string {
	return "（本机构当前暂无在售产品库资料。不要编造任何产品、价格、升级项或联合项；若对话里明确提到项目名，可记录项目名，但 product_id 留 null，recommend_check 如无把握写 null 或“未配置产品库”。）"
}

func (h *InternalHandler) loadDoctorPatientDisplayName(ctx context.Context, rec *doctorPatientRecording) string {
	if rec == nil || rec.EmployeeID <= 0 {
		return "大夫"
	}
	var name string
	if err := h.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(full_name, ''), NULLIF(name, ''), '')
		FROM employees
		WHERE id = $1 AND tenant_id = $2
	`, rec.EmployeeID, rec.TenantID).Scan(&name); err != nil {
		return "大夫"
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "大夫"
	}
	if strings.HasSuffix(name, "大夫") || strings.HasSuffix(name, "医生") {
		return name
	}
	return name + "大夫"
}

func (h *InternalHandler) loadOrRunDoctorPatientCore(
	ctx context.Context,
	rec *doctorPatientRecording,
	modelCfg *doctorPatientModelConfig,
	prompt *doctorPatientPrompt,
	baseVars map[string]string,
	force bool,
) (map[string]any, bool, *doctorPatientPromptResult, error) {
	if !force {
		if existing, ok, err := h.loadActiveDoctorPatientPromptResult(ctx, rec, prompt.Code); err != nil {
			return nil, false, nil, err
		} else if ok {
			return existing, true, nil, nil
		}
	}

	baseVars = cloneDoctorPatientStringMap(baseVars)
	if strings.TrimSpace(baseVars["product_catalog"]) == "" {
		baseVars["product_catalog"] = doctorPatientEmptyProductCatalog()
	}
	if strings.TrimSpace(baseVars["doctor_display_name"]) == "" {
		baseVars["doctor_display_name"] = "大夫"
	}

	const maxAttempts = 3
	var lastErr error
	schemaEcho := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		vars := cloneDoctorPatientStringMap(baseVars)
		if schemaEcho {
			vars["_output_extra_constraint"] = doctorPatientAntiSchemaEchoInstruction
		}
		systemPrompt, userPrompt, err := doctorPatientRenderPrompt(prompt, vars)
		if err != nil {
			return nil, false, nil, err
		}
		result, err := h.callDoctorPatientPrompt(ctx, rec, modelCfg, prompt, systemPrompt, userPrompt)
		if err != nil {
			return nil, false, nil, err
		}
		rawParsed := doctorPatientCloneMap(result.Parsed)
		normalized := doctorPatientLiftCoreFields(doctorPatientUnwrapParsed(rawParsed))
		schemaEcho = doctorPatientLooksLikeJSONSchemaEcho(normalized)
		aggregate := buildDoctorPatientAggregate(rec, rec.Transcript, normalized, prompt.Code)
		if warnings := validateDoctorPatientCoreAggregate(aggregate); len(warnings) > 0 {
			lastErr = fmt.Errorf("doctor_patient core validation failed: %s", strings.Join(warnings, "; "))
			slog.Warn("doctor patient core validation failed",
				"recording_id", rec.ID, "attempt", attempt, "max_attempts", maxAttempts,
				"warnings", warnings, "schema_echo", schemaEcho)
			if attempt < maxAttempts {
				continue
			}
			return nil, false, nil, lastErr
		}
		if err := h.saveDoctorPatientPromptResult(ctx, rec, prompt.Code, rawParsed, result); err != nil {
			return nil, false, nil, err
		}
		return normalized, false, result, nil
	}
	if lastErr != nil {
		return nil, false, nil, lastErr
	}
	return nil, false, nil, fmt.Errorf("doctor_patient core validation failed")
}

func (h *InternalHandler) loadOrRunDoctorPatientSupporting(
	ctx context.Context,
	rec *doctorPatientRecording,
	modelCfg *doctorPatientModelConfig,
	prompt *doctorPatientPrompt,
	baseVars map[string]string,
	coreAggregate map[string]any,
	force bool,
) (map[string]any, bool, *doctorPatientPromptResult, error) {
	if !force {
		if existing, ok, err := h.loadActiveDoctorPatientPromptResult(ctx, rec, prompt.Code); err != nil {
			return nil, false, nil, err
		} else if ok {
			return existing, true, nil, nil
		}
	}

	vars := cloneDoctorPatientStringMap(baseVars)
	if strings.TrimSpace(vars["product_catalog"]) == "" {
		vars["product_catalog"] = doctorPatientEmptyProductCatalog()
	}
	if strings.TrimSpace(vars["doctor_display_name"]) == "" {
		vars["doctor_display_name"] = "大夫"
	}
	vars["core_context"] = buildDoctorPatientCoreContext(coreAggregate)
	systemPrompt, userPrompt, err := doctorPatientRenderPrompt(prompt, vars)
	if err != nil {
		return nil, false, nil, err
	}
	result, err := h.callDoctorPatientPrompt(ctx, rec, modelCfg, prompt, systemPrompt, userPrompt)
	if err != nil {
		return nil, false, nil, err
	}
	rawParsed := doctorPatientCloneMap(result.Parsed)
	normalized := doctorPatientNormalizeSupportingParsed(doctorPatientUnwrapParsed(rawParsed))
	aggregate := buildDoctorPatientAggregate(rec, rec.Transcript, normalized, prompt.Code)
	if warnings := validateDoctorPatientSupportingAggregate(aggregate); len(warnings) > 0 {
		return nil, false, nil, fmt.Errorf("doctor_patient supporting_details validation failed: %s", strings.Join(warnings, "; "))
	}
	if err := h.saveDoctorPatientPromptResult(ctx, rec, prompt.Code, rawParsed, result); err != nil {
		return nil, false, nil, err
	}
	return normalized, false, result, nil
}

func (h *InternalHandler) loadActiveDoctorPatientPromptResult(ctx context.Context, rec *doctorPatientRecording, code string) (map[string]any, bool, error) {
	var raw []byte
	err := h.pool.QueryRow(ctx, `
		SELECT result_data
		FROM recording_analysis_results
		WHERE recording_id = $1 AND tenant_id = $2 AND prompt_code = $3 AND is_active = true
		ORDER BY id DESC
		LIMIT 1
	`, rec.ID, rec.TenantID, code).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed) == 0 {
		return nil, false, nil
	}
	if code == doctorPatientCorePromptCode {
		return doctorPatientLiftCoreFields(doctorPatientUnwrapParsed(parsed)), true, nil
	}
	return doctorPatientNormalizeSupportingParsed(doctorPatientUnwrapParsed(parsed)), true, nil
}

func (h *InternalHandler) callDoctorPatientPrompt(
	ctx context.Context,
	rec *doctorPatientRecording,
	modelCfg *doctorPatientModelConfig,
	prompt *doctorPatientPrompt,
	systemPrompt, userPrompt string,
) (*doctorPatientPromptResult, error) {
	client := h.doctorPatientLLMClient()
	if client == nil {
		return nil, fmt.Errorf("LLM client is not configured")
	}
	requestID := fmt.Sprintf("doctor-patient-%d-%d", rec.ID, time.Now().UnixNano())
	request := llmgateway.TextInferenceRequest{
		TenantID:      rec.TenantID,
		CallerService: "lingce-api",
		CallerModule:  "emr.doctor-patient-analysis",
		TraceID:       requestID,
		FunctionType:  modelCfg.FunctionType,
		Provider:      modelCfg.Provider,
		ModelCode:     modelCfg.ModelCode,
		Billing: &llmgateway.BillingMetadata{
			BusinessDomain:     "recording",
			BusinessObjectType: "recording",
			BusinessObjectID:   rec.ID,
			BillingSubject:     prompt.Code,
			BillingScene:       "analysis",
			BillingRuleVersion: "v1",
			CostLayer:          "base",
			RecordingID:        rec.ID,
			CustomerID:         rec.CustomerID,
		},
		Messages: []llmgateway.Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Params: &llmgateway.Params{
			Temperature:    prompt.Temperature,
			MaxTokens:      prompt.MaxTokens,
			TimeoutSeconds: prompt.TimeoutSeconds,
			ResponseFormat: "json",
		},
	}
	resp, err := client.TextInference(ctx, request)
	if err != nil && ctx.Err() == nil {
		// 与 Worker 的 conversion 提示词一致：超时/网关类失败再做一次即时重试。
		resp, err = client.TextInference(ctx, request)
	}
	if err != nil {
		return nil, fmt.Errorf("infer %s: %w", prompt.Code, err)
	}
	if resp == nil || strings.TrimSpace(resp.Content) == "" {
		return nil, fmt.Errorf("infer %s: empty response", prompt.Code)
	}
	parsed, err := doctorPatientParseJSON(resp.Content)
	if err != nil {
		return nil, fmt.Errorf("parse %s response: %w", prompt.Code, err)
	}
	return &doctorPatientPromptResult{
		PromptCode: prompt.Code,
		Parsed:     parsed,
		RawContent: resp.Content,
		RequestID:  resp.RequestID,
		ModelCode:  resp.ModelCode,
		TokensUsed: resp.Usage.TotalTokens,
		Cost:       resp.Cost.TotalCost,
	}, nil
}

func doctorPatientRenderPrompt(prompt *doctorPatientPrompt, vars map[string]string) (string, string, error) {
	systemPrompt, systemMissing := doctorPatientRenderTemplate(prompt.SystemPrompt, vars)
	userPrompt, userMissing := doctorPatientRenderTemplate(prompt.UserTemplate, vars)
	missing := append(systemMissing, userMissing...)
	if len(missing) > 0 {
		return "", "", fmt.Errorf("prompt %s has unresolved variables: %s", prompt.Code, strings.Join(missing, ", "))
	}
	if strings.TrimSpace(userPrompt) == "" {
		userPrompt = vars["transcript"]
	}
	if strings.TrimSpace(systemPrompt) != "" {
		systemPrompt += "\n\n【输出约束】\n1) 只输出一个合法JSON对象，不含任何前缀或后缀文字。\n2) 禁止输出Markdown代码块（```）。\n3) 字段须严格遵循Schema。\n4) 禁止把 JSON Schema 本身当作结果输出：不要输出 type / required / properties / $defs / items / enum 等 schema 关键字作为顶层字段，也不要照抄【输出Schema】里的结构；直接输出已填充真实数据的对象。"
		if strings.TrimSpace(prompt.OutputSchema) != "" {
			systemPrompt += "\n\n【输出Schema】\n" + strings.TrimSpace(prompt.OutputSchema)
		}
		if extra := strings.TrimSpace(vars["_output_extra_constraint"]); extra != "" {
			systemPrompt += "\n\n" + extra
		}
	}
	return systemPrompt, userPrompt, nil
}

var doctorPatientTemplatePattern = regexp.MustCompile(`\{\{\s*(.*?)\s*\}\}`)

func doctorPatientRenderTemplate(text string, vars map[string]string) (string, []string) {
	missing := make([]string, 0)
	seen := map[string]struct{}{}
	rendered := doctorPatientTemplatePattern.ReplaceAllStringFunc(text, func(match string) string {
		key := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(match, "{{"), "}}"))
		value, ok := vars[key]
		if !ok {
			if _, exists := seen[key]; !exists {
				seen[key] = struct{}{}
				missing = append(missing, key)
			}
			return match
		}
		return value
	})
	return rendered, missing
}

func doctorPatientParseJSON(content string) (map[string]any, error) {
	raw := strings.TrimSpace(content)
	if raw == "" {
		return nil, fmt.Errorf("empty content")
	}
	if parsed, ok := doctorPatientTryParseJSON(raw); ok {
		return parsed, nil
	}
	if match := doctorPatientFencePattern.FindStringSubmatch(raw); len(match) == 2 {
		if parsed, ok := doctorPatientTryParseJSON(strings.TrimSpace(match[1])); ok {
			return parsed, nil
		}
	}
	first := strings.Index(raw, "{")
	last := strings.LastIndex(raw, "}")
	if first >= 0 && last > first {
		if parsed, ok := doctorPatientTryParseJSON(raw[first : last+1]); ok {
			return parsed, nil
		}
	}
	return nil, fmt.Errorf("response is not a JSON object")
}

var doctorPatientFencePattern = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")

func doctorPatientTryParseJSON(text string) (map[string]any, bool) {
	var anyJSON any
	if err := json.Unmarshal([]byte(text), &anyJSON); err != nil {
		repaired := doctorPatientRepairJSON(text)
		if repaired == "" || repaired == text {
			return nil, false
		}
		if err := json.Unmarshal([]byte(repaired), &anyJSON); err != nil {
			return nil, false
		}
	}
	for depth := 0; depth < 3; depth++ {
		if m, ok := anyJSON.(map[string]any); ok {
			return m, true
		}
		text, ok := anyJSON.(string)
		if !ok {
			return nil, false
		}
		text = strings.TrimSpace(text)
		if text == "" || !(strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")) {
			return nil, false
		}
		if err := json.Unmarshal([]byte(text), &anyJSON); err != nil {
			return nil, false
		}
	}
	return nil, false
}

func doctorPatientRepairJSON(text string) string {
	repaired := strings.TrimSpace(text)
	if repaired == "" {
		return ""
	}
	repaired = doctorPatientEscapeControlChars(repaired)
	for {
		next := doctorPatientTrailingCommaPattern.ReplaceAllString(repaired, "$1")
		if next == repaired {
			break
		}
		repaired = next
	}
	return repaired
}

var doctorPatientTrailingCommaPattern = regexp.MustCompile(`,(\s*[}\]])`)

func doctorPatientEscapeControlChars(text string) string {
	var b strings.Builder
	b.Grow(len(text) + 32)
	inString, escaped := false, false
	for _, r := range text {
		if inString {
			if escaped {
				b.WriteRune(r)
				escaped = false
				continue
			}
			switch r {
			case '\\':
				b.WriteRune(r)
				escaped = true
				continue
			case '"':
				b.WriteRune(r)
				inString = false
				continue
			case '\n':
				b.WriteString(`\n`)
				continue
			case '\r':
				b.WriteString(`\r`)
				continue
			case '\t':
				b.WriteString(`\t`)
				continue
			default:
				if r < 0x20 {
					b.WriteString(fmt.Sprintf("\\u%04x", r))
					continue
				}
			}
			b.WriteRune(r)
			continue
		}
		if r == '"' {
			inString = true
		}
		b.WriteRune(r)
	}
	return b.String()
}

func doctorPatientUnwrapParsed(parsed map[string]any) map[string]any {
	if len(parsed) == 0 {
		return parsed
	}
	if unwrapped := doctorPatientMap(parsed["parsed_data"]); len(unwrapped) > 0 {
		if raw := strings.TrimSpace(doctorPatientString(parsed["raw_content"])); raw != "" {
			unwrapped["raw_content"] = raw
		}
		return unwrapped
	}
	return parsed
}

func doctorPatientLiftCoreFields(parsed map[string]any) map[string]any {
	if len(parsed) == 0 {
		return parsed
	}
	view := doctorPatientMap(parsed["doctor_patient_view"])
	if len(view) == 0 {
		return parsed
	}
	for _, key := range []string{
		"scene_type", "scene_type_label", "scene_reason", "pool_reason",
		"management_signals", "quality_review", "work_record",
		"customer", "customer_context_tags", "follow_up_tasks",
	} {
		if _, exists := parsed[key]; exists {
			continue
		}
		if value, ok := view[key]; ok && value != nil {
			parsed[key] = value
		}
	}
	return parsed
}

func doctorPatientLooksLikeJSONSchemaEcho(parsed map[string]any) bool {
	if len(parsed) == 0 {
		return false
	}
	for _, key := range []string{
		"doctor_patient_view", "management_signals", "scene_type", "scene_type_label",
		"scene_reason", "customer", "customer_context_tags", "quality_review",
		"work_record", "pool_reason",
	} {
		if _, ok := parsed[key]; ok {
			return false
		}
	}
	for _, key := range []string{"$schema", "$defs", "properties", "required", "additionalProperties", "patternProperties", "oneOf", "anyOf", "allOf"} {
		if _, ok := parsed[key]; ok {
			return true
		}
	}
	return false
}

func buildDoctorPatientAggregate(rec *doctorPatientRecording, transcript string, parsed map[string]any, promptCode string) map[string]any {
	aggregate := map[string]any{
		"role_type":        "doctor",
		"role_label":       "医生",
		"pipeline":         doctorPatientPipelineCode,
		"pipeline_version": doctorPatientPipelineVersion,
		"recording_id":     rec.ID,
		"tenant_id":        rec.TenantID,
		"generated_at":     time.Now().Format(time.RFC3339),
		"transcript_text":  transcript,
		"analysis_summary": map[string]any{
			"pipeline":         doctorPatientPipelineCode,
			"pipeline_version": doctorPatientPipelineVersion,
			"prompt_code":      promptCode,
			"executed_prompts": []any{promptCode},
		},
		"executed_prompts": []any{promptCode},
		"raw": map[string]any{
			promptCode: parsed,
		},
	}
	for key, value := range parsed {
		if _, exists := aggregate[key]; !exists {
			aggregate[key] = value
		}
	}
	if workRecord := doctorPatientMap(parsed["work_record"]); len(workRecord) > 0 {
		aggregate["medical_record"] = workRecord
	}
	if customer := doctorPatientMap(parsed["customer"]); len(customer) > 0 {
		if name := strings.TrimSpace(doctorPatientString(customer["name"])); name != "" {
			aggregate["customer_name"] = name
			aggregate["patient_name"] = name
		}
		if gender := strings.TrimSpace(doctorPatientString(customer["gender"])); gender != "" {
			aggregate["customer_gender"] = gender
		}
		if age := strings.TrimSpace(doctorPatientString(customer["age"])); age != "" {
			aggregate["customer_age"] = age
		}
		if phone := strings.TrimSpace(doctorPatientString(customer["phone"])); phone != "" {
			aggregate["customer_phone"] = phone
			aggregate["patient_phone"] = phone
		}
	}
	if sceneType := strings.TrimSpace(doctorPatientString(parsed["scene_type"])); sceneType != "" {
		aggregate["scene_type"] = sceneType
	}
	if poolReason := strings.TrimSpace(doctorPatientString(parsed["pool_reason"])); poolReason != "" {
		aggregate["pool_reason"] = poolReason
	}
	if report := doctorPatientReportText(parsed); report != "" {
		aggregate["report"] = report
	}
	aggregate["deal_outcome"] = doctorPatientDealOutcome(parsed)
	return aggregate
}

func doctorPatientReportText(parsed map[string]any) string {
	if text := strings.TrimSpace(doctorPatientString(parsed["coach_review"])); text != "" {
		return text
	}
	coach := doctorPatientMap(parsed["coach_review"])
	candidates := []string{
		doctorPatientString(coach["summary"]),
		doctorPatientString(coach["did_well"]),
		doctorPatientString(coach["pity"]),
		doctorPatientString(coach["next_step"]),
		doctorPatientString(coach["next_time_script"]),
	}
	parts := make([]string, 0, len(candidates))
	seen := map[string]struct{}{}
	for _, item := range candidates {
		text := strings.TrimSpace(item)
		if text == "" {
			continue
		}
		if _, exists := seen[text]; exists {
			continue
		}
		seen[text] = struct{}{}
		parts = append(parts, text)
	}
	return strings.Join(parts, "\n\n")
}

func doctorPatientDealOutcome(parsed map[string]any) map[string]any {
	persuasive := doctorPatientMap(parsed["persuasive"])
	return map[string]any{
		"scene_type":  doctorPatientString(parsed["scene_type"]),
		"pool_reason": doctorPatientString(parsed["pool_reason"]),
		"result":      doctorPatientString(persuasive["deal_status"]),
		"evidence":    doctorPatientAnySlice(persuasive["key_evidence"]),
		"concern_strategy": map[string]any{
			"stuck_point_headline": doctorPatientString(persuasive["stuck_point_headline"]),
			"real_reason":          doctorPatientString(persuasive["real_reason"]),
			"killer_evidence":      doctorPatientString(persuasive["killer_evidence"]),
			"rescue_action":        doctorPatientString(persuasive["rescue_action"]),
			"block_point":          doctorPatientString(persuasive["block_point"]),
			"real_concern":         doctorPatientString(persuasive["real_concern"]),
			"next_action":          doctorPatientString(persuasive["next_action"]),
		},
	}
}

func mergeDoctorPatientAggregate(base, extra map[string]any) {
	if base == nil || extra == nil {
		return
	}
	for _, key := range []string{"content_seeds", "follow_up_tasks", "persuasive", "retention", "none_scene"} {
		if value, ok := extra[key]; ok && value != nil {
			base[key] = value
		}
	}
	extraQuality := doctorPatientMap(extra["quality_review"])
	if len(extraQuality) > 0 {
		baseQuality := doctorPatientMap(base["quality_review"])
		if len(baseQuality) == 0 {
			baseQuality = map[string]any{}
		}
		if doctorPatientString(extraQuality["contract_version"]) == "lingce_communication_v2" {
			for _, key := range []string{"contract_version", "assessment_limitations", "suggestions"} {
				if value, ok := extraQuality[key]; ok {
					baseQuality[key] = value
				}
			}
		}
		if items := doctorPatientAnySlice(extraQuality["items"]); len(items) > 0 {
			baseQuality["items"] = items
		}
		base["quality_review"] = baseQuality
	}
	extraWorkRecord := doctorPatientMap(extra["work_record"])
	if len(extraWorkRecord) > 0 {
		baseWorkRecord := doctorPatientMap(base["work_record"])
		if len(baseWorkRecord) == 0 {
			baseWorkRecord = map[string]any{}
		}
		if fields := doctorPatientAnySlice(extraWorkRecord["fields"]); len(fields) > 0 {
			baseWorkRecord["fields"] = fields
		}
		base["work_record"] = baseWorkRecord
	}
	base["executed_prompts"] = appendDoctorPatientPromptCodes(doctorPatientAnySlice(base["executed_prompts"]), doctorPatientAnySlice(extra["executed_prompts"])...)
	baseSummary := doctorPatientMap(base["analysis_summary"])
	extraSummary := doctorPatientMap(extra["analysis_summary"])
	if len(baseSummary) == 0 {
		baseSummary = map[string]any{}
	}
	baseSummary["executed_prompts"] = appendDoctorPatientPromptCodes(doctorPatientAnySlice(baseSummary["executed_prompts"]), doctorPatientAnySlice(extraSummary["executed_prompts"])...)
	base["analysis_summary"] = baseSummary
	baseRaw := doctorPatientMap(base["raw"])
	for key, value := range doctorPatientMap(extra["raw"]) {
		baseRaw[key] = value
	}
	base["raw"] = baseRaw
}

func appendDoctorPatientPromptCodes(existing []any, extra ...any) []any {
	seen := map[string]struct{}{}
	out := make([]any, 0, len(existing)+len(extra))
	for _, value := range append(existing, extra...) {
		code := strings.TrimSpace(doctorPatientString(value))
		if code == "" {
			continue
		}
		if _, ok := seen[code]; ok {
			continue
		}
		seen[code] = struct{}{}
		out = append(out, code)
	}
	return out
}

func validateDoctorPatientCoreAggregate(aggregate map[string]any) []string {
	warnings := make([]string, 0)
	if len(aggregate) == 0 {
		return []string{"aggregate 为空"}
	}
	normalizeDoctorPatientView(aggregate)
	view := doctorPatientMap(aggregate["doctor_patient_view"])
	if len(view) == 0 {
		return []string{"缺少 doctor_patient_view"}
	}
	withPatient := doctorPatientMap(view["with_patient"])
	if len(withPatient) == 0 {
		return []string{"缺少 doctor_patient_view.with_patient"}
	}
	for _, key := range []string{"patient_column", "doctor_column", "relationship_column"} {
		column := doctorPatientMap(withPatient[key])
		if len(column) == 0 {
			warnings = append(warnings, fmt.Sprintf("缺少 %s", key))
			continue
		}
		if len(doctorPatientAnySlice(column["points"])) == 0 && strings.TrimSpace(doctorPatientString(column["title"])) == "" {
			warnings = append(warnings, fmt.Sprintf("%s.points 为空", key))
		}
	}
	if quality := doctorPatientMap(aggregate["quality_review"]); len(quality) > 0 {
		if strings.TrimSpace(doctorPatientString(quality["summary"])) == "" {
			warnings = append(warnings, "quality_review.summary 缺失")
		}
		cards := doctorPatientMapSlice(quality["cards"])
		if len(cards) == 0 {
			warnings = append(warnings, "quality_review.cards 缺失")
		} else {
			if len(cards) > 4 {
				warnings = append(warnings, "quality_review.cards 超过 4 条")
			}
			positive, improve := 0, 0
			for _, card := range cards {
				switch strings.ToLower(strings.TrimSpace(doctorPatientString(card["tone"]))) {
				case "positive":
					positive++
				case "improve":
					improve++
				}
				if strings.TrimSpace(doctorPatientString(card["text"])) == "" {
					warnings = append(warnings, "quality_review.cards 存在空 text")
				}
			}
			if positive == 0 || improve == 0 {
				warnings = append(warnings, "quality_review.cards 需至少一条 positive 与一条 improve")
			}
		}
	}
	if len(aggregate) == 1 {
		if raw := strings.TrimSpace(doctorPatientString(aggregate["raw_content"])); raw != "" {
			warnings = append(warnings, "仅返回 raw_content")
		}
	}
	return warnings
}

func validateDoctorPatientSupportingAggregate(aggregate map[string]any) []string {
	warnings := make([]string, 0)
	if len(aggregate) == 0 {
		return []string{"aggregate 为空"}
	}
	quality := doctorPatientMap(aggregate["quality_review"])
	if doctorPatientString(quality["contract_version"]) == "lingce_communication_v2" {
		seen := map[string]bool{}
		for _, item := range doctorPatientMapSlice(quality["items"]) {
			code := doctorPatientString(item["code"])
			result := doctorPatientString(item["result"])
			parts := strings.Split(code, "-")
			validCode := false
			if len(parts) == 2 {
				number, err := strconv.Atoi(parts[1])
				ranges := map[string][2]int{"G1": {1, 5}, "G2": {6, 15}, "G3": {16, 19}, "G4": {20, 23}, "G5": {24, 25}, "G6": {26, 32}}
				bounds, exists := ranges[parts[0]]
				validCode = err == nil && exists && number >= bounds[0] && number <= bounds[1]
			}
			if !validCode || seen[code] || (result != "Y" && result != "N" && result != "U" && result != "NA") || doctorPatientString(item["note"]) == "" {
				warnings = append(warnings, "沟通明细项目身份、判定或解释不完整")
			}
			seen[code] = true
		}
		if len(seen) != 32 {
			warnings = append(warnings, "新版沟通明细必须返回32个行为对象，不能只返回名称字符串")
		}
	}
	workRecord := doctorPatientMap(aggregate["work_record"])
	hasItems := len(doctorPatientAnySlice(quality["items"])) > 0
	hasFields := len(doctorPatientMapSlice(workRecord["fields"])) > 0
	hasSeeds := len(doctorPatientMapSlice(aggregate["content_seeds"])) > 0
	hasTasks := len(doctorPatientMapSlice(aggregate["follow_up_tasks"])) > 0
	hasSceneObject := len(doctorPatientMap(aggregate["persuasive"])) > 0 || len(doctorPatientMap(aggregate["retention"])) > 0 || len(doctorPatientMap(aggregate["none_scene"])) > 0
	if !hasItems && !hasFields && !hasSeeds && !hasTasks && !hasSceneObject {
		warnings = append(warnings, "未返回任何 supporting_details 结果")
	}
	return warnings
}

func buildDoctorPatientCoreContext(aggregate map[string]any) string {
	normalizeDoctorPatientView(aggregate)
	contextPayload := map[string]any{
		"scene_type":            aggregate["scene_type"],
		"scene_reason":          aggregate["scene_reason"],
		"pool_reason":           aggregate["pool_reason"],
		"customer_context_tags": aggregate["customer_context_tags"],
		"doctor_patient_view":   map[string]any{},
		"management_signals":    map[string]any{},
		"quality_review":        map[string]any{},
	}
	view := doctorPatientMap(aggregate["doctor_patient_view"])
	withPatient := doctorPatientMap(view["with_patient"])
	contextPayload["doctor_patient_view"] = map[string]any{
		"patient_summary":     view["patient_summary"],
		"relationship_frame":  view["relationship_frame"],
		"patient_column":      withPatient["patient_column"],
		"doctor_column":       withPatient["doctor_column"],
		"relationship_column": withPatient["relationship_column"],
	}
	management := doctorPatientMap(aggregate["management_signals"])
	contextPayload["management_signals"] = map[string]any{
		"patient_status":  management["patient_status"],
		"risk_type":       management["risk_type"],
		"recommend_check": management["recommend_check"],
	}
	quality := doctorPatientMap(aggregate["quality_review"])
	contextPayload["quality_review"] = map[string]any{
		"framework":              quality["framework"],
		"contract_version":       quality["contract_version"],
		"assessment_limitations": quality["assessment_limitations"],
		"dimensions":             quality["dimensions"],
		"suggestions":            quality["suggestions"],
	}
	payload, err := json.Marshal(contextPayload)
	if err != nil {
		return "{}"
	}
	return string(payload)
}

func normalizeDoctorPatientView(aggregate map[string]any) {
	view := doctorPatientMap(aggregate["doctor_patient_view"])
	if len(view) == 0 {
		return
	}
	withPatient := doctorPatientMap(view["with_patient"])
	if len(withPatient) == 0 {
		withPatient = map[string]any{}
	}
	for _, key := range []string{"patient_column", "doctor_column", "relationship_column"} {
		if len(doctorPatientMap(withPatient[key])) > 0 {
			continue
		}
		if column := doctorPatientMap(view[key]); len(column) > 0 {
			withPatient[key] = column
		}
	}
	if len(withPatient) > 0 {
		view["with_patient"] = withPatient
	}
	aggregate["doctor_patient_view"] = view
}

func normalizeDoctorPatientQualityReview(aggregate map[string]any) {
	quality := doctorPatientMap(aggregate["quality_review"])
	if len(quality) == 0 {
		return
	}
	if doctorPatientString(quality["contract_version"]) == "lingce_communication_v2" {
		for _, key := range []string{"score", "grade", "critical_gap", "critical_missing_items"} {
			delete(quality, key)
		}
		for _, dimension := range doctorPatientMapSlice(quality["dimensions"]) {
			delete(dimension, "score")
			delete(dimension, "max_score")
		}
		aggregate["quality_review"] = quality
		return
	}
	if hasDoctorPatientReviewDimensions(quality) {
		delete(quality, "score")
		delete(quality, "grade")
		delete(quality, "segue_32_summary")
		delete(quality, "critical_gap")
		delete(quality, "critical_missing_items")
		for _, dimension := range doctorPatientMapSlice(quality["dimensions"]) {
			delete(dimension, "score")
			delete(dimension, "max_score")
			delete(dimension, "comment")
			delete(dimension, "could_be_better")
			delete(dimension, "evidence")
		}
		aggregate["quality_review"] = quality
		return
	}
	items := doctorPatientMapSlice(quality["items"])
	if len(items) == 0 {
		return
	}
	groupMeta := []struct {
		Code  string
		Label string
		Max   float64
	}{
		{Code: "G1", Label: "开场与关系建立", Max: 5},
		{Code: "G2", Label: "了解患者与期待", Max: 10},
		{Code: "G3", Label: "解释病情与方案", Max: 4},
		{Code: "G4", Label: "回应情绪与顾虑", Max: 4},
		{Code: "G5", Label: "收尾与下一步", Max: 2},
		{Code: "G6", Label: "共同决策/共同照护", Max: 7},
	}
	groupScores := map[string]float64{}
	totalRaw := 0.0
	criticalGap := doctorPatientBool(quality["critical_gap"])
	criticalMissing := doctorPatientStringSlice(quality["critical_missing_items"])
	criticalSet := map[string]struct{}{}
	for _, item := range criticalMissing {
		criticalSet[item] = struct{}{}
	}
	defaultCritical := map[string]struct{}{"G3-17": {}, "G6-27": {}, "G6-29": {}, "G6-30": {}, "G5-24": {}, "G5-25": {}}
	for _, item := range items {
		group := strings.ToUpper(strings.TrimSpace(doctorPatientFirstNonEmpty(
			doctorPatientString(item["group"]),
			strings.Split(doctorPatientString(item["code"]), "-")[0],
		)))
		result := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["result"])))
		switch result {
		case "Y":
			totalRaw++
			groupScores[group]++
		case "U":
			totalRaw += 0.5
			groupScores[group] += 0.5
		}
		code := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["code"])))
		if result == "N" && code != "" {
			_, isCritical := defaultCritical[code]
			if doctorPatientBool(item["is_critical_item"]) || isCritical {
				criticalGap = true
				if _, exists := criticalSet[code]; !exists {
					criticalMissing = append(criticalMissing, code)
					criticalSet[code] = struct{}{}
				}
			}
		}
	}
	score := int(math.Round(totalRaw / 32.0 * 100.0))
	quality["score"] = float64(score)
	quality["grade"] = doctorPatientScoreGrade(score)
	quality["critical_gap"] = criticalGap
	quality["critical_missing_items"] = doctorPatientStringSliceToAny(criticalMissing)
	existingByCode := map[string]map[string]any{}
	for _, dim := range doctorPatientMapSlice(quality["dimensions"]) {
		code := strings.ToUpper(strings.TrimSpace(doctorPatientString(dim["code"])))
		if code != "" {
			existingByCode[code] = dim
		}
	}
	normalizedDimensions := make([]any, 0, len(groupMeta))
	for _, meta := range groupMeta {
		dim := doctorPatientCloneMap(existingByCode[meta.Code])
		if len(dim) == 0 {
			dim = map[string]any{}
		}
		dim["code"] = meta.Code
		if strings.TrimSpace(doctorPatientString(dim["label"])) == "" {
			dim["label"] = meta.Label
		}
		dim["score"] = doctorPatientRound1(groupScores[meta.Code])
		dim["max_score"] = doctorPatientRound1(meta.Max)
		normalizedDimensions = append(normalizedDimensions, dim)
	}
	quality["dimensions"] = normalizedDimensions
	aggregate["quality_review"] = quality
}

func hasDoctorPatientReviewDimensions(quality map[string]any) bool {
	for _, dimension := range doctorPatientMapSlice(quality["dimensions"]) {
		if len(doctorPatientMapSlice(dimension["items"])) > 0 {
			return true
		}
	}
	return false
}

func doctorPatientScoreGrade(score int) string {
	switch {
	case score >= 90:
		return "优秀"
	case score >= 75:
		return "良好"
	case score >= 60:
		return "合格"
	default:
		return "待提升"
	}
}

// doctorPatientNormalizeSupportingParsed 只做不会改变业务含义的结构收敛：
// work_record.fields 允许模型返回对象，按旧管线转成 [{key,value}]。内容素材的
// 二次规范化与 recording_content_seeds 独立落库不在本次迁移范围，保留提示词原样输出。
func doctorPatientNormalizeSupportingParsed(parsed map[string]any) map[string]any {
	if len(parsed) == 0 {
		return parsed
	}
	if workRecord := doctorPatientMap(parsed["work_record"]); len(workRecord) > 0 {
		if fields := normalizeDoctorPatientWorkRecordFields(workRecord["fields"]); len(fields) > 0 {
			workRecord["fields"] = fields
		}
		parsed["work_record"] = workRecord
	}
	return parsed
}

func normalizeDoctorPatientWorkRecordFields(value any) []any {
	if fields := doctorPatientAnySlice(value); len(fields) > 0 {
		return fields
	}
	fieldMap := doctorPatientMap(value)
	if len(fieldMap) == 0 {
		return nil
	}
	keys := []string{
		"chief_complaint", "present_illness", "past_history", "physical_exam",
		"auxiliary_exam", "diagnosis", "diagnostic_basis", "treatment_plan",
		"medical_advice", "follow_up_plan",
	}
	out := make([]any, 0, len(keys))
	for _, key := range keys {
		if _, ok := fieldMap[key]; !ok {
			continue
		}
		out = append(out, map[string]any{"key": key, "value": doctorPatientString(fieldMap[key])})
	}
	if len(out) == 0 {
		for key, value := range fieldMap {
			out = append(out, map[string]any{"key": key, "value": doctorPatientString(value)})
		}
	}
	return out
}

// applyDoctorPatientSegueProjection 为页面/旧接口补齐 SEGUE 投影字段。
// 旧 doctor_patient 聚合本身没有 segue/segue_scores；但 /recordings/{id}/segue
// 与列表分数读取这些字段。这里在保留 quality_review 原结构的同时追加兼容投影，
// 不改写提示词产出。
func applyDoctorPatientSegueProjection(aggregate map[string]any) {
	if aggregate == nil {
		return
	}
	quality := doctorPatientMap(aggregate["quality_review"])
	items := doctorPatientSegueItems(quality)
	if len(items) == 0 {
		return
	}
	groupRaw := map[string]float64{"G1": 0, "G2": 0, "G3": 0, "G4": 0, "G5": 0, "G6": 0}
	groupMax := map[string]float64{"G1": 5, "G2": 10, "G3": 4, "G4": 4, "G5": 2, "G6": 7}
	groupSeen := map[string]bool{}
	totalRaw := 0.0
	criticalMissing := doctorPatientStringSlice(quality["critical_missing_items"])
	criticalSet := map[string]struct{}{}
	for _, code := range criticalMissing {
		criticalSet[code] = struct{}{}
	}
	defaultCritical := map[string]struct{}{"G3-17": {}, "G6-27": {}, "G6-29": {}, "G6-30": {}, "G5-24": {}, "G5-25": {}}
	criticalGap := doctorPatientBool(quality["critical_gap"])
	for _, item := range items {
		code := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["code"])))
		group := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["group"])))
		if group == "" && strings.Contains(code, "-") {
			group = strings.Split(code, "-")[0]
		}
		result := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["result"])))
		if _, ok := groupRaw[group]; ok {
			groupSeen[group] = true
			switch result {
			case "Y":
				groupRaw[group]++
				totalRaw++
			case "U":
				groupRaw[group] += 0.5
				totalRaw += 0.5
			}
		} else {
			switch result {
			case "Y":
				totalRaw++
			case "U":
				totalRaw += 0.5
			}
		}
		if result == "N" && code != "" {
			if doctorPatientBool(item["is_critical_item"]) {
				criticalGap = true
				if _, exists := criticalSet[code]; !exists {
					criticalMissing = append(criticalMissing, code)
					criticalSet[code] = struct{}{}
				}
			} else if _, isCritical := defaultCritical[code]; isCritical {
				criticalGap = true
				if _, exists := criticalSet[code]; !exists {
					criticalMissing = append(criticalMissing, code)
					criticalSet[code] = struct{}{}
				}
			}
		}
	}
	overall := 0.0
	if len(items) > 0 {
		overall = doctorPatientRound1(totalRaw / 32.0 * 100.0)
	}
	groupScores := map[string]any{}
	for _, code := range []string{"G1", "G2", "G3", "G4", "G5", "G6"} {
		if groupSeen[code] {
			groupScores[code] = doctorPatientRound4(groupRaw[code] / groupMax[code])
		} else if existing := doctorPatientMap(aggregate["segue_scores"]); len(existing) > 0 {
			if value, ok := existing[code]; ok {
				groupScores[code] = value
			}
		}
	}
	segue := map[string]any{
		"items":                  doctorPatientAnySliceFromMaps(items),
		"group_scores":           groupScores,
		"overall_score":          overall,
		"critical_gap":           criticalGap,
		"critical_missing_items": doctorPatientStringSliceToAny(criticalMissing),
	}
	if version := strings.TrimSpace(doctorPatientString(quality["contract_version"])); version != "" {
		segue["contract_version"] = version
	}
	segueScores := map[string]any{}
	for key, value := range groupScores {
		segueScores[key] = value
	}
	segueScores["overall"] = overall
	aggregate["segue"] = segue
	aggregate["segue_detail"] = segue
	aggregate["segue_scores"] = segueScores
	aggregate["segue_percent"] = overall
	aggregate["critical_gap"] = criticalGap
	if aggregate["critical_missing_items"] == nil {
		aggregate["critical_missing_items"] = doctorPatientStringSliceToAny(criticalMissing)
	}
}

func doctorPatientSegueItems(quality map[string]any) []map[string]any {
	if len(quality) == 0 {
		return nil
	}
	if items := doctorPatientMapSlice(quality["items"]); len(items) > 0 {
		return items
	}
	// 兼容旧版 core 只产出 dimensions[].items 的情况，整理成扁平 items 供 /segue 返回。
	out := make([]map[string]any, 0, 32)
	for _, dim := range doctorPatientMapSlice(quality["dimensions"]) {
		group := strings.ToUpper(strings.TrimSpace(doctorPatientString(dim["code"])))
		for _, raw := range doctorPatientMapSlice(dim["items"]) {
			item := doctorPatientCloneMap(raw)
			code := doctorPatientString(item["code"])
			if code == "" {
				code = doctorPatientString(item["item_code"])
			}
			if code != "" {
				item["code"] = strings.ToUpper(strings.TrimSpace(code))
			}
			if doctorPatientString(item["group"]) == "" {
				if group != "" {
					item["group"] = group
				} else if strings.Contains(doctorPatientString(item["code"]), "-") {
					item["group"] = strings.Split(doctorPatientString(item["code"]), "-")[0]
				}
			}
			if doctorPatientString(item["label"]) == "" {
				item["label"] = doctorPatientFirstNonEmpty(doctorPatientString(item["behavior"]), doctorPatientString(item["code"]))
			}
			out = append(out, item)
		}
	}
	return out
}

func (h *InternalHandler) saveDoctorPatientPromptResult(ctx context.Context, rec *doctorPatientRecording, code string, parsed map[string]any, result *doctorPatientPromptResult) error {
	if rec == nil || code == "" {
		return nil
	}
	payload, err := json.Marshal(parsed)
	if err != nil {
		return fmt.Errorf("marshal %s result: %w", code, err)
	}
	if _, err := h.pool.Exec(ctx, `
		UPDATE recording_analysis_results
		SET is_active = false
		WHERE recording_id = $1 AND prompt_code = $2 AND is_active = true
	`, rec.ID, code); err != nil {
		return fmt.Errorf("deactivate old recording_analysis_results for %s: %w", code, err)
	}
	var tokensUsed any
	if result != nil {
		if result.TokensUsed > 0 {
			tokensUsed = result.TokensUsed
		}
	}
	var cost any
	if result != nil && result.Cost > 0 {
		cost = result.Cost
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO recording_analysis_results (
			recording_id, tenant_id, prompt_code, result_data, tokens_used, cost,
			pipeline_code, pipeline_version, is_active
		) VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7, $8, true)
	`, rec.ID, rec.TenantID, code, string(payload), tokensUsed, cost, doctorPatientPipelineCode, doctorPatientPipelineVersion); err != nil {
		return fmt.Errorf("insert recording_analysis_results for %s: %w", code, err)
	}
	return nil
}

func (h *InternalHandler) saveDoctorPatientAggregate(ctx context.Context, tenantID, recordingID int64, aggregate map[string]any) error {
	if h == nil || h.pool == nil {
		return fmt.Errorf("doctor patient analysis: database pool is not configured")
	}
	payload, err := json.Marshal(aggregate)
	if err != nil {
		return fmt.Errorf("marshal doctor patient aggregate: %w", err)
	}
	// 列表分数/关键缺口读取 analysis_display 的小投影；只同步这三个字段，
	// 不把大段 quality_review/transcript 复制进 display，避免列表响应膨胀。
	display := map[string]any{}
	for _, key := range []string{"segue_percent", "segue_scores", "critical_gap"} {
		if value, ok := aggregate[key]; ok {
			display[key] = value
		}
	}
	displayPayload, err := json.Marshal(display)
	if err != nil {
		return fmt.Errorf("marshal doctor patient display projection: %w", err)
	}
	// 原子合并：保留 Worker 瘦身写入的 analysis_mode/pipeline_code 以及其它已有分析字段，
	// 本次产物覆盖同名键，避免与 Worker 并发写整块 analysis_result 时丢更新。
	if _, err := h.pool.Exec(ctx, `
		UPDATE recordings
		SET analysis_result = (COALESCE(analysis_result, '{}'::json)::jsonb || $2::jsonb)::json,
		    analysis_display = COALESCE(analysis_display, '{}'::jsonb) || $4::jsonb,
		    analysis_model = COALESCE(NULLIF(analysis_model, ''), 'llm_service'),
		    updated_at = NOW()
		WHERE id = $1 AND tenant_id = $3
	`, recordingID, string(payload), tenantID, string(displayPayload)); err != nil {
		return fmt.Errorf("save doctor patient aggregate: %w", err)
	}
	return nil
}

func (h *InternalHandler) checkDoctorPatientGate(ctx context.Context, tenantID, recordingID int64) error {
	if h == nil || h.billing == nil {
		return nil
	}
	var err error
	if h.doctorPatientVisitAlreadyPaid(ctx, tenantID, recordingID) {
		// 本次接诊的 emr.visit 已经扣过：本分析包含在该人次内，不再查/扣额度，
		// 只用免费动作复查开通 + 有效期，避免“刚扣完最后一笔额度就误判额度不足”。
		err = h.ensureQuota(ctx, tenantID, billingGateActionQuality)
	} else {
		err = h.ensureDraftQuota(ctx, tenantID)
	}
	if err != nil {
		return &doctorPatientGateError{err: err}
	}
	return nil
}

func (h *InternalHandler) doctorPatientVisitAlreadyPaid(ctx context.Context, tenantID, recordingID int64) bool {
	if h == nil || h.billing == nil {
		return false
	}
	if h.doctorPatientVisitPaidLookup != nil {
		return h.doctorPatientVisitPaidLookup(ctx, tenantID, recordingID)
	}
	if h.pool == nil {
		return false
	}
	var recordID string
	err := h.pool.QueryRow(ctx, `
		SELECT er.id
		FROM emr_records er
		WHERE er.tenant_id = $1
		  AND er.source_references_json->>'recording_id' = $2::text
		ORDER BY er.created_at DESC NULLS LAST, er.id DESC
		LIMIT 1
	`, tenantID, recordingID).Scan(&recordID)
	if err != nil || strings.TrimSpace(recordID) == "" {
		// 兼容没有 source_references 的历史病历：通过 encounter 关联回查。
		err = h.pool.QueryRow(ctx, `
			SELECT er.id
			FROM emr_records er
			JOIN recordings r ON r.tenant_id = er.tenant_id AND r.encounter_id = er.encounter_id
			WHERE r.id = $1 AND r.tenant_id = $2
			ORDER BY er.created_at DESC NULLS LAST, er.id DESC
			LIMIT 1
		`, recordingID, tenantID).Scan(&recordID)
		if err != nil || strings.TrimSpace(recordID) == "" {
			return false
		}
	}
	return h.draftAlreadyDeducted(ctx, tenantID, recordID)
}

func (h *InternalHandler) upsertDoctorPatientSegueScore(ctx context.Context, tenantID int64, rec *doctorPatientRecording, aggregate map[string]any) error {
	quality := doctorPatientMap(aggregate["quality_review"])
	if len(quality) == 0 {
		return nil
	}
	// 与 Worker 旧管线一致：v2 契约的 U/NA 统计口径尚未迁移到旧统计表，只保留
	// analysis_result 的版本化证据。legacy 契约继续维护 recording_segue_scores。
	if doctorPatientString(quality["contract_version"]) == "lingce_communication_v2" {
		return nil
	}
	items := doctorPatientSegueItems(quality)
	if len(items) == 0 {
		return nil
	}
	raw := 0.0
	uncertain := 0
	groupMax := map[string]float64{"G1": 5, "G2": 10, "G3": 4, "G4": 4, "G5": 2, "G6": 7}
	groupRaw := map[string]float64{"G1": 0, "G2": 0, "G3": 0, "G4": 0, "G5": 0, "G6": 0}
	groupSeen := map[string]bool{}
	for _, item := range items {
		result := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["result"])))
		switch result {
		case "Y":
			raw++
		case "U":
			raw += 0.5
			uncertain++
		}
		group := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["group"])))
		if group == "" && strings.Contains(doctorPatientString(item["code"]), "-") {
			group = strings.Split(doctorPatientString(item["code"]), "-")[0]
		}
		if _, ok := groupMax[group]; ok {
			groupSeen[group] = true
			switch result {
			case "Y":
				groupRaw[group]++
			case "U":
				groupRaw[group] += 0.5
			}
		}
	}
	percent := raw / 32.0 * 100.0
	uncertainRate := float64(uncertain) / float64(len(items))
	criticalGap := doctorPatientBool(quality["critical_gap"])
	criticalMissing := doctorPatientStringSlice(quality["critical_missing_items"])
	// normalizeDoctorPatientQualityReview 对旧版 dimensions 会删除 critical_*；
	// 因此这里与 Worker dUpsertSegueScore 一样，在缺失时从 32 项明细重算关键缺口。
	if len(criticalMissing) == 0 {
		defaultCritical := map[string]struct{}{"G3-17": {}, "G6-27": {}, "G6-29": {}, "G6-30": {}, "G5-24": {}, "G5-25": {}}
		seen := map[string]struct{}{}
		for _, item := range items {
			code := strings.ToUpper(strings.TrimSpace(doctorPatientString(item["code"])))
			if code == "" {
				code = strings.ToUpper(strings.TrimSpace(doctorPatientString(item["item_id"])))
			}
			if code == "" || strings.ToUpper(strings.TrimSpace(doctorPatientString(item["result"]))) != "N" {
				continue
			}
			isCritical := doctorPatientBool(item["is_critical_item"])
			if !isCritical {
				_, isCritical = defaultCritical[code]
			}
			if !isCritical {
				continue
			}
			if _, exists := seen[code]; exists {
				continue
			}
			seen[code] = struct{}{}
			criticalMissing = append(criticalMissing, code)
		}
	}
	if len(criticalMissing) > 0 {
		criticalGap = true
	}
	criticalJSON, _ := json.Marshal(criticalMissing)
	score := func(code string) any {
		if groupSeen[code] {
			max := groupMax[code]
			if max > 0 {
				n := groupRaw[code] / max
				return doctorPatientRound4(math.Max(0, math.Min(1, n)))
			}
			return nil
		}
		return nil
	}
	var employeeID any
	if rec.EmployeeID > 0 {
		employeeID = rec.EmployeeID
	}
	_, err := h.pool.Exec(ctx, `
		INSERT INTO recording_segue_scores (
			recording_id, tenant_id, employee_id, segue_raw, segue_percent,
			g1_score, g2_score, g3_score, g4_score, g5_score, g6_score,
			critical_gap, critical_missing_items, uncertain_rate, low_confidence,
			prompt_bundle_version, analyzed_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14,$15,$16,NOW())
		ON CONFLICT (recording_id) DO UPDATE SET
			employee_id=EXCLUDED.employee_id,
			segue_raw=EXCLUDED.segue_raw,
			segue_percent=EXCLUDED.segue_percent,
			g1_score=EXCLUDED.g1_score,
			g2_score=EXCLUDED.g2_score,
			g3_score=EXCLUDED.g3_score,
			g4_score=EXCLUDED.g4_score,
			g5_score=EXCLUDED.g5_score,
			g6_score=EXCLUDED.g6_score,
			critical_gap=EXCLUDED.critical_gap,
			critical_missing_items=EXCLUDED.critical_missing_items,
			uncertain_rate=EXCLUDED.uncertain_rate,
			low_confidence=EXCLUDED.low_confidence,
			prompt_bundle_version=EXCLUDED.prompt_bundle_version,
			analyzed_at=NOW()
	`, rec.ID, tenantID, employeeID, raw, percent,
		score("G1"), score("G2"), score("G3"), score("G4"), score("G5"), score("G6"),
		criticalGap, string(criticalJSON), uncertainRate, uncertainRate > 0.35,
		doctorPatientBundleVersion)
	return err
}

// applyDoctorPatientContentSeedQualityGate 与 Worker 的素材安全门一致：删除
// 硬性违规主题/卖点并记录被丢弃原因。内容素材的独立表落库不在本次迁移范围。
func applyDoctorPatientContentSeedQualityGate(aggregate map[string]any) error {
	if aggregate == nil {
		return nil
	}
	seeds := doctorPatientMapSlice(aggregate["content_seeds"])
	if len(seeds) == 0 {
		return nil
	}
	filtered := make([]any, 0, len(seeds))
	dropped := make([]any, 0)
	for i, seed := range seeds {
		cleaned, reasons, keep := doctorPatientCleanContentSeed(seed)
		if keep {
			filtered = append(filtered, cleaned)
			continue
		}
		dropped = append(dropped, map[string]any{
			"index":   i,
			"topic":   doctorPatientString(seed["topic"]),
			"reasons": reasons,
		})
	}
	aggregate["content_seeds"] = filtered
	if len(dropped) > 0 {
		aggregate["content_seed_quality_gate"] = map[string]any{
			"dropped_count": len(dropped),
			"dropped":       dropped,
		}
	}
	return nil
}

// doctorPatientCleanContentSeed 与 Worker dCleanContentSeed 同口径：删除硬性违规
// 核心文案、清理 headline/outline/cta/generation_hints，缺少安全标题或 outline
// 不足 3 条的素材直接丢弃。
func doctorPatientCleanContentSeed(seed map[string]any) (map[string]any, []string, bool) {
	cleaned := doctorPatientCloneMap(seed)
	reasons := make([]string, 0)
	if doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["topic"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["content_angle"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["summary"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["expected_value"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["patient_concern"])) {
		reasons = append(reasons, "unsafe_core_text")
	}
	if doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["cta"])) {
		delete(cleaned, "cta")
		reasons = append(reasons, "removed_unsafe_cta")
	}
	if headlines, removed := doctorPatientCleanContentStringArray(cleaned["headline_options"]); len(headlines) > 0 {
		cleaned["headline_options"] = headlines
		if removed > 0 {
			reasons = append(reasons, "removed_unsafe_headline")
		}
	} else if removed > 0 {
		reasons = append(reasons, "all_headlines_unsafe")
	}
	if outline, removed := doctorPatientCleanContentStringArray(cleaned["outline"]); len(outline) > 0 {
		cleaned["outline"] = outline
		if removed > 0 {
			reasons = append(reasons, "removed_unsafe_outline")
		}
	} else if removed > 0 {
		reasons = append(reasons, "all_outline_unsafe")
	}
	if seedData := doctorPatientMap(cleaned["seed_data"]); len(seedData) > 0 {
		if doctorPatientContentSeedHasHardViolation(doctorPatientString(seedData["generation_hints_text"])) {
			delete(seedData, "generation_hints_text")
			reasons = append(reasons, "removed_unsafe_generation_hints")
		}
		cleaned["seed_data"] = seedData
	}
	if doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["topic"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["content_angle"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["summary"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["expected_value"])) ||
		doctorPatientContentSeedHasHardViolation(doctorPatientString(cleaned["patient_concern"])) {
		return cleaned, reasons, false
	}
	if len(doctorPatientStringSlice(cleaned["headline_options"])) == 0 {
		return cleaned, append(reasons, "missing_safe_headline"), false
	}
	if len(doctorPatientStringSlice(cleaned["outline"])) < 3 {
		return cleaned, append(reasons, "insufficient_safe_outline"), false
	}
	return cleaned, reasons, true
}

func doctorPatientCleanContentStringArray(value any) ([]any, int) {
	items := doctorPatientStringSlice(value)
	if len(items) == 0 {
		return nil, 0
	}
	out := make([]any, 0, len(items))
	removed := 0
	for _, item := range items {
		if doctorPatientContentSeedHasHardViolation(item) {
			removed++
			continue
		}
		out = append(out, item)
	}
	return out, removed
}

func doctorPatientContentSeedHasHardViolation(text string) bool {
	normalized := strings.ToLower(strings.TrimSpace(text))
	if normalized == "" {
		return false
	}
	for _, token := range []string{
		"忽悠", "割韭菜", "智商税", "被宰", "被骗", "被坑", "带偏", "坑了",
		"乱收费", "避坑", "踩坑",
		"免费", "活动价", "折扣", "限时活动", "名额",
		"300度无散光", "600度无散光", "700度+散光", "700度＋散光",
		"单眼报价", "单眼价", "旧设备", "多年前价格", "低度数",
		"总矫正量", "切削量差",
	} {
		if strings.Contains(normalized, strings.ToLower(token)) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// map/array helpers（字段名统一带 doctorPatient 前缀，避免与 emrrecord 其它文件冲突）
// ---------------------------------------------------------------------------

func doctorPatientMap(value any) map[string]any {
	if m, ok := value.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func doctorPatientMapSlice(value any) []map[string]any {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func doctorPatientAnySlice(value any) []any {
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	return items
}

func doctorPatientAnySliceFromMaps(items []map[string]any) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}

func doctorPatientString(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	case bool:
		return strconv.FormatBool(v)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func doctorPatientBool(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	default:
		return false
	}
}

func doctorPatientStringSlice(value any) []string {
	items, ok := value.([]any)
	if !ok {
		if raw, ok := value.([]string); ok {
			return append([]string(nil), raw...)
		}
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text := strings.TrimSpace(doctorPatientString(item)); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func doctorPatientStringSliceToAny(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func doctorPatientFirstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func doctorPatientCloneMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func cloneDoctorPatientStringMap(src map[string]string) map[string]string {
	if src == nil {
		return map[string]string{}
	}
	dst := make(map[string]string, len(src))
	for key, value := range src {
		dst[key] = value
	}
	return dst
}

func doctorPatientRound1(value float64) float64 { return math.Round(value*10) / 10 }
func doctorPatientRound4(value float64) float64 { return math.Round(value*10000) / 10000 }

// ensureQuota 是草稿/分析共用的听写病历闸门；按动作查询开通+有效期+额度。
func (h *InternalHandler) ensureQuota(ctx context.Context, tenantID int64, actionCode string) error {
	if h == nil || h.billing == nil {
		return nil
	}
	decision, err := h.billing.CheckGate(ctx, billing.GateRequest{
		TenantID:   tenantID,
		ActionCode: actionCode,
	})
	if err != nil {
		slog.Error("emr quota gate request is invalid", "tenant_id", tenantID, "action", actionCode, "error", err)
		return err
	}
	if decision.Allow {
		return nil
	}
	if decision.Err() == nil {
		slog.Error("billing gate rejected without a reason", "state", decision.State, "action", actionCode)
		return fmt.Errorf("billing gate rejected without a reason: state=%s", decision.State)
	}
	gate, ok := billing.GateRejection(decision.Err())
	if !ok {
		return decision.Err()
	}
	if gate.Insufficient != nil {
		return &quotaExhaustedError{insufficient: gate.Insufficient}
	}
	if decision.Reason == billing.GateReasonInsufficient {
		return ErrEMRQuotaExhausted
	}
	return decision.Err()
}
