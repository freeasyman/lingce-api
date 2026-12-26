package emrrecord

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrdiagnosis"
	"github.com/freeasyman/lingce-api/internal/emrprocess"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InternalHandler 是 Worker 调用 EMR 的正式内部生成入口。
//
// 接收完整工牌录音的清洗转写后，完成模板选择、提示词拼接、模型调用、
// 结果校验、病历工作稿写入和过程留痕。完整提示词、模型请求、模型响应
// 和保存结果会写入电子病历项目 data/log 目录，便于联调核对正式链路。
//
// 署名：Codex
// 时间：2026-09-13
type InternalHandler struct {
	logPath     string
	betaLogPath string
	pool        *pgxpool.Pool
	recordStore *Store
	process     *emrprocess.Service
	llm         *llmgateway.Client
	// doctorPatientLLM 是医生我与患者分析/沟通复盘的模型调用出口；nil 时回退到 llm。
	// 单独保留窄接口，生产走 *llmgateway.Client，测试可注入 fake，避免真实网关调用。
	doctorPatientLLM doctorPatientLLM
	// doctorPatientVisitPaidLookup 仅用于单测注入“接诊已扣量”判定；生产为 nil。
	doctorPatientVisitPaidLookup func(context.Context, int64, int64) bool
	logMu                        sync.Mutex
	resultBinder                 interface {
		BindWorkerResult(context.Context, int64, int64, int64, string) error
	}
	// billing 用于草稿生成的交付前 gate 与生成成功后的 1 人次扣量；
	// nil 表示未接入计费（旧部署）。
	billing billingService
}

// IncrementalDraftInput is used only by the isolated EMR consultation lab.
// The endpoint returns field-level suggestions; it never writes the record.
type IncrementalDraftInput struct {
	EncounterID     int64          `json:"encounter_id"`
	RecordID        string         `json:"record_id"`
	TranscriptDelta string         `json:"transcript_delta"`
	CurrentContent  map[string]any `json:"current_content"`
	LockedFields    []string       `json:"locked_fields,omitempty"`
}

type IncrementalDraftResult struct {
	Updates         map[string]any `json:"updates"`
	UnresolvedItems []any          `json:"unresolved_items"`
}

func truncateForError(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 600 {
		return value[:600] + "..."
	}
	return value
}

// GenerateIncrementalDraft produces a small field patch for the experimental
// workbench. The normal Worker generation pipeline remains unchanged.
func (h *InternalHandler) GenerateIncrementalDraft(ctx context.Context, tenantID, employeeID int64, input IncrementalDraftInput) (*IncrementalDraftResult, error) {
	if tenantID <= 0 || employeeID <= 0 || input.EncounterID <= 0 || strings.TrimSpace(input.RecordID) == "" {
		return nil, fmt.Errorf("增量病历参数无效")
	}
	delta := strings.TrimSpace(input.TranscriptDelta)
	if delta == "" {
		return &IncrementalDraftResult{Updates: map[string]any{}}, nil
	}
	record, err := h.recordStore.Get(ctx, tenantID, input.RecordID)
	if err != nil || record == nil || record.EncounterID != input.EncounterID {
		return nil, fmt.Errorf("实验病案不存在或接诊不匹配")
	}
	// 增量草稿同样是一份病历草稿的生成入口。它与正式草稿共用
	// emr:record:<id>:draft 幂等键：已扣过的病历本次不会再扣量，跳过预检直接生成；
	// 未扣过的仍过一次 gate（开通 + 有效期 + person 1 人次额度）。
	recordingID := recordingIDFromRecord(record)
	if err := h.ensureDraftQuotaForRecord(ctx, tenantID, recordingID, record.ID); err != nil {
		return nil, err
	}
	prepared, err := h.preparePrompt(ctx, EmrWorkerRequest{
		TenantID: tenantID, RecordingID: 1, EncounterID: input.EncounterID, EmployeeID: employeeID,
		BusinessScope: "doctor", RoleCode: "doctor", RecordedAt: record.StartedAt.Format(time.RFC3339),
		PatientSnapshot: record.PatientSnapshot,
	})
	if err != nil {
		return nil, err
	}
	config, err := h.loadModelConfig(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	currentJSON, _ := json.Marshal(input.CurrentContent)
	lockedJSON, _ := json.Marshal(input.LockedFields)
	fieldDefinitions := make([]string, 0, len(prepared.Template.Sections))
	fieldNames := make(map[string]string, len(prepared.Template.Sections))
	for _, section := range prepared.Template.Sections {
		definition := fmt.Sprintf("%s=%s", section.Code, section.Name)
		if template, ok := inlineTemplateOf(section); ok {
			_, defaults := emrtemplate.InlineTemplateSegments(template)
			definition += fmt.Sprintf("（固定句式：%s；返回 {\"slots\":[...]}，%d 个，只填括号内，括号外不改；默认值：%s）", template, len(defaults), strings.Join(defaults, "｜"))
		}
		fieldDefinitions = append(fieldDefinitions, definition)
		fieldNames[strings.TrimSpace(section.Name)] = section.Code
	}
	fieldDefinitionText := strings.Join(fieldDefinitions, ", ")
	userPrompt := "你正在为电子病历实验页生成字段增量。只根据本次新增转写，返回需要新增或修正的病历栏位。不得编造未说出的事实，不得修改已锁定栏位。\n\n新增转写：\n" + delta +
		"\n\n当前病历草稿(JSON)：\n" + string(currentJSON) +
		"\n\n已锁定栏位(JSON数组)：\n" + string(lockedJSON) +
		"\n\n可用栏位（必须使用左侧 code，右侧只是说明）：\n" + fieldDefinitionText +
		"\n\n只返回 JSON：{\"updates\":{\"模板栏位编码\":\"增量后的完整栏位内容\"},\"unresolved_items\":[]}。updates 只能包含上面列出的栏位 code。"
	requestID := fmt.Sprintf("emr-incremental-%d", time.Now().UnixNano())
	const incrementalSystemPrompt = `你是电子病历实时增量整理助手。
你的任务是根据新增的医患转写和当前病历草稿，只返回本次新增或修正的病历栏位。
不要编造转写中没有出现的事实；不要修改已锁定栏位；不要输出解释文字。
必须返回合法 JSON，格式为：{"updates":{"模板栏位编码":"更新后的完整栏位内容"},"unresolved_items":[]}。
updates 只能使用当前模板中的栏位编码。没有足够信息时返回空 updates。
结构化栏位必须返回完整对象，并按模板结构合并子字段，不能只返回字符串。带固定句式的栏位必须返回 {"slots":[...]}，slots 数量与括号数量一致，只填括号内内容，不得改写括号外文字。`
	response, _, _, err := h.callLLM(ctx, llmgateway.TextInferenceRequest{
		TenantID: tenantID, CallerService: "lingce-api", CallerModule: "emr.experimental_incremental_draft",
		TraceID: requestID, FunctionType: config.FunctionType, Provider: config.Provider, ModelCode: config.ModelCode,
		Billing:  &llmgateway.BillingMetadata{BusinessDomain: "emr", BusinessObjectType: "encounter", BusinessObjectID: input.EncounterID, BillingSubject: "emr_incremental_draft", BillingScene: "outpatient", CostLayer: "product"},
		Messages: []llmgateway.Message{{Role: "system", Content: incrementalSystemPrompt}, {Role: "user", Content: userPrompt}},
		Params:   &llmgateway.Params{Temperature: 0, MaxTokens: 4096, TimeoutSeconds: 60, ResponseFormat: "json"},
	})
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Updates         map[string]any `json:"updates"`
		WorkingContent  map[string]any `json:"working_content"`
		UnresolvedItems []any          `json:"unresolved_items"`
	}
	trimmed := strings.TrimSpace(response.Content)
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "```json"), "```")
	trimmed = strings.TrimSuffix(trimmed, "```")
	trimmed = strings.TrimSpace(trimmed)
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		// 模型偶尔会在 JSON 后追加一个多余的右括号或解释文本。
		// 只截取最外层 JSON 对象，避免整次增量更新因尾部噪声失败。
		if start := strings.Index(trimmed, "{"); start >= 0 {
			if end := strings.LastIndex(trimmed, "}"); end > start {
				candidate := strings.TrimSpace(trimmed[start : end+1])
				if retryErr := json.Unmarshal([]byte(candidate), &envelope); retryErr == nil {
					trimmed = candidate
				} else {
					log.Printf("emr incremental generation: 解析模型结果失败: %v；原始片段：%s", err, truncateForError(trimmed))
					return nil, fmt.Errorf("增量病历结果无法解析为结构化内容")
				}
			} else {
				log.Printf("emr incremental generation: 解析模型结果失败: %v；原始片段：%s", err, truncateForError(trimmed))
				return nil, fmt.Errorf("增量病历结果无法解析为结构化内容")
			}
		} else {
			log.Printf("emr incremental generation: 解析模型结果失败: %v；原始片段：%s", err, truncateForError(trimmed))
			return nil, fmt.Errorf("增量病历结果无法解析为结构化内容")
		}
	}
	// Some model configurations still follow the historical full-draft shape.
	// Accept it here and reduce it to a field patch so the experiment does not
	// silently render an empty result.
	if len(envelope.Updates) == 0 && len(envelope.WorkingContent) > 0 {
		envelope.Updates = make(map[string]any)
		for code, value := range envelope.WorkingContent {
			before, exists := input.CurrentContent[code]
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(value)
			if !exists || string(beforeJSON) != string(afterJSON) {
				envelope.Updates[code] = value
			}
		}
	}
	allowed := make(map[string]*emrtemplate.Section, len(prepared.Template.Sections))
	for _, section := range prepared.Template.Sections {
		allowed[section.Code] = section
	}
	locked := make(map[string]bool, len(input.LockedFields))
	for _, field := range input.LockedFields {
		locked[strings.TrimSpace(field)] = true
	}
	updates := make(map[string]any)
	for code, value := range envelope.Updates {
		// 模型偶尔会返回栏位中文名称；将名称转换为模板 code，避免合法内容
		// 在严格 code 校验时被全部过滤掉。
		if mapped, ok := fieldNames[strings.TrimSpace(code)]; ok {
			code = mapped
		}
		section, ok := allowed[code]
		if !ok || locked[code] {
			continue
		}
		if code == "diagnosis" || code == "tcm_diagnosis" {
			if err := emrdiagnosis.ValidateField(code, value); err != nil {
				log.Printf("emr incremental generation: 诊断结构无效 record=%s: %v", record.ID, err)
				return nil, fmt.Errorf("栏位「%s」%s", sectionName(section), diagnosisValidationDetail(err))
			}
			updates[code] = value
			continue
		}
		if template, ok := inlineTemplateOf(section); ok {
			updates[code] = normalizeInlineTemplateValue(value, template)
		} else if sectionUsesStructuredContent(section) {
			normalized, normalizeErr := validateAndNormalizeSectionValue(value, section)
			if normalizeErr != nil {
				continue
			}
			updates[code] = normalized
		} else {
			updates[code] = formatEMRContentValue(value)
		}
	}
	if len(updates) > 0 {
		// 只有真正产出了字段增量才算一次草稿交付：按与正式草稿完全相同的
		// 幂等键（emr:record:<recordID>:draft）扣 record + hour。同一份病历
		// 无论走正式生成还是实验增量，都只会扣一次；空 updates 不扣。
		h.chargeGeneratedDraft(ctx, EmrWorkerRequest{TenantID: tenantID, RecordingID: recordingID}, record)
	}
	return &IncrementalDraftResult{Updates: updates, UnresolvedItems: envelope.UnresolvedItems}, nil
}

// recordingIDFromRecord 从病历来源引用里取录音 id；取不到返回 0，
// 此时扣量只计 record、不计 hour（与正式草稿“时长未知”口径一致）。
func recordingIDFromRecord(record *Record) int64 {
	if record == nil || record.SourceReferences == nil {
		return 0
	}
	switch value := record.SourceReferences["recording_id"].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		if parsed, err := value.Int64(); err == nil {
			return parsed
		}
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
			return parsed
		}
	}
	return 0
}

// SetResultBinder connects Worker results to the realtime workbench using the
// authoritative recording_id + encounter_id pair.
func (h *InternalHandler) SetResultBinder(binder interface {
	BindWorkerResult(context.Context, int64, int64, int64, string) error
}) {
	h.resultBinder = binder
}

// GenerateDirect runs the same EMR generation pipeline used by the internal
// HTTP endpoint, for realtime consultations that already have their final
// transcript in memory. It intentionally skips the recording Worker.
func (h *InternalHandler) GenerateDirect(ctx context.Context, payload EmrWorkerRequest) (map[string]any, error) {
	if err := payload.validateBasic(); err != nil {
		return nil, err
	}
	// 交付前闸门：同一接诊已有病历且草稿已扣过时，本次生成不会重复扣量，跳过预检；
	// 其余情况额度不足时不开始生成。
	existingRecordID := h.existingDraftRecordID(ctx, payload.TenantID, payload.EncounterID)
	if err := h.ensureDraftQuotaForRecord(ctx, payload.TenantID, payload.RecordingID, existingRecordID); err != nil {
		return nil, err
	}
	requestID := fmt.Sprintf("emr-realtime-%d", time.Now().UnixNano())
	prepared, err := h.preparePrompt(ctx, payload)
	if err != nil {
		return nil, err
	}
	draft := h.generateDraft(ctx, payload, requestID, prepared)
	startedAt := h.resolveRecordedAt(ctx, payload)
	if startedAt.IsZero() {
		log.Printf("emr generation: recorded_at 无法解析，回退当前时间 tenant=%d recording=%d", payload.TenantID, payload.RecordingID)
		startedAt = time.Now()
	}
	// 先落库再扣量：模型调用/解析失败也会保存占位病历，写库失败则不扣。
	outcome, err := h.saveAndChargeGeneratedDraft(ctx, payload, requestID, prepared, draft.Config, draft.LLMResponse, draft.Result, startedAt)
	if err != nil {
		return nil, err
	}
	if err := h.appendGeneratedProcessRecord(ctx, payload, requestID, outcome, draft.LLMResponse, draft.Result); err != nil {
		return nil, err
	}
	persistedContent := draft.Result.WorkingContent
	if outcome.ContentPreserved {
		persistedContent = outcome.Record.WorkingContent
	}
	return map[string]any{
		"code": "EMR_GENERATED", "status": "generated", "request_id": requestID,
		"record_id": outcome.Record.ID, "working_content": persistedContent,
		"unresolved_items":          draft.Result.UnresolvedItems,
		"generation_status":         draft.Result.Status,
		"generation_issues":         draft.Result.Issues,
		"generation_failure_reason": draft.Result.FailureReason,
		"content_preserved":         outcome.ContentPreserved,
	}, nil
}

// draftGenerationOutcome 汇总一次「读模型配置 → 调网关 → 解析校验」的结果。
// 任何一步失败都转成可落库的 emrGenerationResult（生成失败占位），不再向外返回 error。
type draftGenerationOutcome struct {
	Config       *emrModelConfig
	LLMResponse  *llmgateway.TextInferenceResponse
	RequestJSON  string
	ResponseJSON string
	LLMStatus    string
	Result       *emrGenerationResult
}

func (h *InternalHandler) generateDraft(ctx context.Context, payload EmrWorkerRequest, requestID string, prepared *preparedPrompt) *draftGenerationOutcome {
	outcome := &draftGenerationOutcome{LLMStatus: "succeeded"}
	config, err := h.loadModelConfig(ctx, payload.TenantID)
	if err != nil {
		outcome.LLMStatus = "failed"
		log.Printf("emr generation: 加载电子病历模型配置失败 tenant=%d: %v", payload.TenantID, err)
		outcome.Result = generationFailureResult(prepared.Template, "加载电子病历模型配置失败，请稍后重试或联系管理员", GenerationIssueConfigFailed)
		return outcome
	}
	outcome.Config = config
	llmRequest := buildEMRLLMRequest(payload, requestID, prepared, config)
	llmResponse, requestJSON, responseJSON, err := h.callLLM(ctx, llmRequest)
	outcome.RequestJSON = requestJSON
	outcome.ResponseJSON = responseJSON
	if err != nil {
		outcome.LLMStatus = "failed"
		log.Printf("emr generation: 调用模型网关失败 request_id=%s: %v", requestID, err)
		outcome.Result = generationFailureResult(prepared.Template, "调用模型服务失败，请稍后重试或联系管理员", GenerationIssueLLMFailed)
		return outcome
	}
	if llmResponse == nil {
		outcome.LLMStatus = "failed"
		outcome.Result = generationFailureResult(prepared.Template, "模型服务返回为空", GenerationIssueLLMFailed)
		return outcome
	}
	outcome.LLMResponse = llmResponse
	outcome.Result = parseAndValidateEMRResult(llmResponse.Content, prepared.Template)
	return outcome
}

// saveAndChargeGeneratedDraft 保证「先落库，再扣量」：只有 SaveGeneratedWorkingDraft
// 成功才调用 chargeGeneratedDraft；写库失败直接返回错误，不产生扣量。
func (h *InternalHandler) saveAndChargeGeneratedDraft(
	ctx context.Context,
	payload EmrWorkerRequest,
	requestID string,
	prepared *preparedPrompt,
	config *emrModelConfig,
	llmResponse *llmgateway.TextInferenceResponse,
	result *emrGenerationResult,
	startedAt time.Time,
) (*GeneratedWorkingDraftOutcome, error) {
	outcome, err := h.saveGeneratedWorkingDraft(ctx, payload, requestID, prepared, config, llmResponse, result, startedAt)
	if err != nil {
		return nil, err
	}
	// 本次结果未采用、正文保持原样时没有产出新正文，不触发扣量。
	// 其余情况（新建空草稿、合格覆盖、空草稿写入需补全/生成失败占位）按原规则
	// 扣 1 人次 emr.visit；幂等键 emr:record:<id>:draft 保证同一病历不重复扣。
	if outcome.ContentPreserved {
		return outcome, nil
	}
	h.chargeGeneratedDraft(ctx, payload, outcome.Record)
	return outcome, nil
}

// NewInternalHandler 创建 Worker 正式生成 Handler。
//
// 日志路径使用电子病历前端项目的 data/log 目录，避免 API 从不同工作
// 目录启动时写错位置。文本日志只用于联调观察，不替代 EMR 操作日志表。
//
// 署名：Codex
// 时间：2026-09-13
func NewInternalHandler(pool *pgxpool.Pool, llm *llmgateway.Client, process *emrprocess.Service) *InternalHandler {
	debugDir := strings.TrimSpace(os.Getenv("LINGCE_EMR_DEBUG_DIR"))
	if debugDir == "" {
		debugDir = filepath.Join(os.TempDir(), "lingce-emr-debug")
	}
	return &InternalHandler{
		logPath:          filepath.Join(debugDir, "emr_worker_debug.log"),
		betaLogPath:      filepath.Join(debugDir, "emr_generation_beta.log"),
		pool:             pool,
		recordStore:      NewStore(pool),
		process:          process,
		llm:              llm,
		doctorPatientLLM: llm,
	}
}

// RegisterRoutes 注册 Worker 调用 EMR 的内部接收接口。
//
// 路径必须与 lingce-worker/internal/gateway/lingce_api.go 中的客户端保持
// 完全一致。内部路由使用 X-Internal-Token，不使用用户 JWT。
//
// 署名：Codex
// 时间：2026-09-12
func (h *InternalHandler) RegisterRoutes(mux *http.ServeMux, internalToken string) {
	router.Register(mux, []router.Route{
		{
			Method:   http.MethodPost,
			Path:     "/api/v1/internal/emr/records/generate",
			Handler:  h.Generate,
			AuthMode: "internal",
		},
		{
			// 运营重算/补齐入口：force=true 忽略完成态重新生成；sync=true 同步返回。
			Method:   http.MethodPost,
			Path:     "/api/v1/internal/emr/recordings/{recording_id}/doctor-patient-analysis",
			Handler:  h.TriggerDoctorPatientAnalysis,
			AuthMode: "internal",
		},
	}, router.RouteDeps{InternalToken: strings.TrimSpace(internalToken)})
}

// Generate 接收 Worker 的完整工牌录音分析输入，并同步完成一次正式病历生成。
//
// 当前阶段只完成以下业务：
// 1. 解析 JSON；
// 2. 严格确认请求来自医生录音；
// 3. 校验租户员工、医生角色和医疗科室；
// 4. 读取当前已发布病历模板及其栏位；
// 5. 读取提示词文件并注入本次数据；
// 6. 把完整提示词写入电子病历项目日志；
// 7. 按数据库中的 EMR 模型配置调用 LLM 网关；
// 8. 校验模型返回的完整病历 JSON；
// 9. 把模型请求、原始返回和解析结果写入电子病历项目日志；
// 10. 把生成结果写入 emr_records 草稿工作稿。
//
// 署名：Codex
// 时间：2026-09-13
func (h *InternalHandler) Generate(w http.ResponseWriter, r *http.Request) {
	var payload EmrWorkerRequest
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if err := payload.validateBasic(); err != nil {
		h.writeFailure(w, payload, err)
		return
	}
	// 交付前闸门：同一接诊已有病历且草稿已扣过时，本次生成不会重复扣量，跳过预检；
	// 其余情况额度不足时不开始生成，按模块既有错误格式返回 402。
	existingRecordID := h.existingDraftRecordID(r.Context(), payload.TenantID, payload.EncounterID)
	if err := h.ensureDraftQuotaForRecord(r.Context(), payload.TenantID, payload.RecordingID, existingRecordID); err != nil {
		h.writeQuotaExhausted(w, payload, err)
		return
	}

	requestID := fmt.Sprintf("emr-%d", time.Now().UnixNano())
	prepared, err := h.preparePrompt(r.Context(), payload)
	if err != nil {
		// 没有模板/员工/提示词时无法构造病历壳，仍按原错误返回；其余生成失败均落占位病历。
		h.writeFailure(w, payload, err)
		return
	}

	draft := h.generateDraft(r.Context(), payload, requestID, prepared)
	startedAt := h.resolveRecordedAt(r.Context(), payload)
	if startedAt.IsZero() {
		log.Printf("emr generation: recorded_at 无法解析，回退当前时间 tenant=%d recording=%d", payload.TenantID, payload.RecordingID)
		startedAt = time.Now()
	}
	// 先确保落库（合格 / 需补全 / 生成失败占位）再扣 1 人次；写库失败不扣。
	writeOutcome, err := h.saveAndChargeGeneratedDraft(r.Context(), payload, requestID, prepared, draft.Config, draft.LLMResponse, draft.Result, startedAt)
	if err != nil {
		h.writeGenerationFailure(w, payload, requestID, prepared, draft.Config, draft.RequestJSON, draft.ResponseJSON, err)
		return
	}
	// 医生我与患者分析/沟通复盘（SEGUE）迁到听写病历产品侧生成：入队后由后台任务执行，
	// 不阻塞 EMR 响应。任务本身不会再次扣量（emr.visit 已包含该分析）。
	if h.pool != nil {
		h.enqueueDoctorPatientAnalysisDetached(payload.TenantID, payload.RecordingID)
	}
	if err := h.appendGeneratedProcessRecord(r.Context(), payload, requestID, writeOutcome, draft.LLMResponse, draft.Result); err != nil {
		h.writeGenerationFailure(w, payload, requestID, prepared, draft.Config, draft.RequestJSON, draft.ResponseJSON, err)
		return
	}
	if h.resultBinder != nil {
		if err := h.resultBinder.BindWorkerResult(r.Context(), payload.TenantID, payload.RecordingID, payload.EncounterID, writeOutcome.Record.ID); err != nil {
			h.writeGenerationFailure(w, payload, requestID, prepared, draft.Config, draft.RequestJSON, draft.ResponseJSON, err)
			return
		}
	}

	llmRequestID := ""
	provider := ""
	modelCode := ""
	if draft.Config != nil {
		provider = draft.Config.Provider
		modelCode = draft.Config.ModelCode
	}
	if draft.LLMResponse != nil {
		llmRequestID = draft.LLMResponse.RequestID
		if strings.TrimSpace(draft.LLMResponse.Provider) != "" {
			provider = draft.LLMResponse.Provider
		}
		if strings.TrimSpace(draft.LLMResponse.ModelCode) != "" {
			modelCode = draft.LLMResponse.ModelCode
		}
	}
	message := "病历工作稿已生成并写入 emr_records"
	switch draft.Result.Status {
	case GenerationStatusIncomplete:
		message = "病历工作稿已保存，但存在需补全项，请医生查看问题清单"
	case GenerationStatusFailed:
		message = "病历生成失败，已保存可编辑的占位病历，请医生重新生成或补全"
	}
	if writeOutcome.ContentPreserved {
		message = preservedGenerationMessage(draft.Result)
	}
	responseContent := draft.Result.WorkingContent
	if writeOutcome.ContentPreserved {
		responseContent = writeOutcome.Record.WorkingContent
	}
	response := map[string]any{
		"code":                      "EMR_GENERATED",
		"status":                    "generated",
		"message":                   message,
		"request_id":                requestID,
		"tenant_id":                 payload.TenantID,
		"recording_id":              payload.RecordingID,
		"encounter_id":              payload.EncounterID,
		"employee_id":               payload.EmployeeID,
		"customer_id":               payload.CustomerID,
		"template_code":             prepared.Template.Version.TemplateCode,
		"template_version":          prepared.Template.Version.VersionNo,
		"field_count":               len(prepared.Template.Sections),
		"llm_status":                draft.LLMStatus,
		"llm_request_id":            llmRequestID,
		"provider":                  provider,
		"model_code":                modelCode,
		"record_id":                 writeOutcome.Record.ID,
		"record_created":            writeOutcome.Created,
		"before_status":             writeOutcome.BeforeStatus,
		"after_status":              writeOutcome.AfterStatus,
		"generation_status":         draft.Result.Status,
		"generation_issues":         draft.Result.Issues,
		"generation_failure_reason": draft.Result.FailureReason,
		"working_content":           responseContent,
		"unresolved_items":          draft.Result.UnresolvedItems,
		"content_preserved":         writeOutcome.ContentPreserved,
	}
	logRequest := map[string]any{
		"request":  payload,
		"employee": prepared.Employee,
		"template_summary": map[string]any{
			"code":          prepared.Template.Version.TemplateCode,
			"version":       prepared.Template.Version.VersionNo,
			"document_type": prepared.Template.Version.DocumentType,
			"visit_type":    prepared.Template.Version.VisitType,
			"field_count":   len(prepared.Template.Sections),
		},
		"system_prompt": prepared.SystemPrompt,
		"user_prompt":   prepared.UserPrompt,
	}
	if err := h.appendDebugLog(logRequest, response); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if err := h.appendBetaLog(map[string]any{
		"request_id": requestID,
		"request":    payload,
		"employee":   prepared.Employee,
		"template_summary": map[string]any{
			"code":          prepared.Template.Version.TemplateCode,
			"version":       prepared.Template.Version.VersionNo,
			"document_type": prepared.Template.Version.DocumentType,
			"visit_type":    prepared.Template.Version.VisitType,
			"field_count":   len(prepared.Template.Sections),
		},
		"prompt_code":               "emr-working-draft-generation",
		"system_prompt":             prepared.SystemPrompt,
		"user_prompt":               prepared.UserPrompt,
		"model_config":              draft.Config,
		"gateway_request":           draft.RequestJSON,
		"gateway_response":          draft.ResponseJSON,
		"llm_response":              draft.LLMResponse,
		"llm_status":                draft.LLMStatus,
		"generation_status":         draft.Result.Status,
		"generation_issues":         draft.Result.Issues,
		"generation_failure_reason": draft.Result.FailureReason,
		"record_id":                 writeOutcome.Record.ID,
		"record_created":            writeOutcome.Created,
		"before_status":             writeOutcome.BeforeStatus,
		"after_status":              writeOutcome.AfterStatus,
		"working_content":           responseContent,
		"unresolved_items":          draft.Result.UnresolvedItems,
		"content_preserved":         writeOutcome.ContentPreserved,
	}, nil); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, response)
}

// appendGeneratedProcessRecord 为正式写入的病历工作稿追加系统操作记录。
//
// 生成写入和操作留痕分别由病历 Store 与过程记录 Store 管理；病历成功
// 写入后才追加留痕，避免在生成尚未落库时产生“已生成”的假记录。当前
// 数据库的动作枚举没有单独的“AI生成”，因此使用既有的“导入”动作，
// 并通过 source=系统任务、output_info 标识这是 Worker 触发的 AI 病历生成。
//
// 署名：Codex
// 时间：2026-09-13
func (h *InternalHandler) appendGeneratedProcessRecord(ctx context.Context, req EmrWorkerRequest, requestID string, outcome *GeneratedWorkingDraftOutcome, response *llmgateway.TextInferenceResponse, result *emrGenerationResult) error {
	if h == nil || h.process == nil {
		return nil
	}
	if outcome == nil || outcome.Record == nil {
		return fmt.Errorf("generated emr write outcome is empty")
	}
	recordID := outcome.Record.ID
	beforeStatus := outcome.BeforeStatus
	afterStatus := outcome.AfterStatus
	actionResult := "成功"
	failureReason := ""
	actionNote := ""
	generationStatus := ""
	issues := []GenerationIssue(nil)
	if result != nil {
		generationStatus = result.Status
		issues = result.Issues
		preserved := outcome.ContentPreserved
		switch result.Status {
		case GenerationStatusFailed:
			actionResult = "失败"
			failureReason = strings.TrimSpace(result.FailureReason)
			if failureReason == "" {
				failureReason = "AI 病历生成失败，已保存占位病历"
			}
			actionNote = "AI 生成失败，已保存可编辑占位病历"
			if preserved {
				if strings.TrimSpace(result.FailureReason) == "" {
					failureReason = "AI 病历生成失败，已保留原病历正文"
				}
				actionNote = "AI 重新生成失败，未采用本次结果，已保留原病历正文"
			}
		case GenerationStatusIncomplete:
			actionNote = "AI 生成结果需补全，已保存草稿"
			if preserved {
				actionNote = "AI 重新生成结果需补全，未采用本次结果，已保留原病历正文"
			}
		}
	}
	outputInfo := map[string]any{
		"request_id":                requestID,
		"recording_id":              req.RecordingID,
		"encounter_id":              req.EncounterID,
		"record_created":            outcome.Created,
		"operation":                 "emr_working_draft_generation",
		"generation_status":         generationStatus,
		"generation_issues":         issues,
		"generation_failure_reason": failureReason,
		"content_preserved":         outcome.ContentPreserved,
		"llm_status":                "succeeded",
	}
	if result != nil {
		outputInfo["unresolved_count"] = len(result.UnresolvedItems)
	}
	if response != nil {
		outputInfo["llm_request_id"] = response.RequestID
		outputInfo["model_code"] = response.ModelCode
	} else {
		outputInfo["llm_status"] = "failed"
	}
	_, err := h.process.Append(ctx, emrprocess.AppendRequest{
		TenantID:      req.TenantID,
		RecordID:      &recordID,
		ActionType:    "导入",
		ActionResult:  actionResult,
		ActorType:     "系统",
		Source:        "系统任务",
		BeforeStatus:  stringPtrIfNotEmpty(beforeStatus),
		AfterStatus:   stringPtrIfNotEmpty(afterStatus),
		OutputInfo:    outputInfo,
		FailureReason: failureReason,
		ActionNote:    actionNote,
	})
	if err != nil {
		return fmt.Errorf("append generated emr process record: %w", err)
	}
	return nil
}

// preservedGenerationMessage 统一「重新生成未采用」的对外提示口径。
func preservedGenerationMessage(result *emrGenerationResult) string {
	reason := "结果需补全"
	if result != nil && result.Status == GenerationStatusFailed {
		reason = "生成失败"
	}
	return fmt.Sprintf("本次重新生成未采用：%s，已保留原病历正文", reason)
}

func stringPtrIfNotEmpty(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return &value
}

func (h *InternalHandler) saveGeneratedWorkingDraft(
	ctx context.Context,
	req EmrWorkerRequest,
	requestID string,
	prepared *preparedPrompt,
	config *emrModelConfig,
	llmResponse *llmgateway.TextInferenceResponse,
	result *emrGenerationResult,
	startedAt time.Time,
) (*GeneratedWorkingDraftOutcome, error) {
	if h == nil || h.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	if result == nil {
		result = generationFailureResult(prepared.Template, "生成结果为空，已保存占位病历", GenerationIssueUnparseable)
	}
	if result.WorkingContent == nil {
		result.WorkingContent = placeholderGenerationContent(prepared.Template)
	}
	visitType := prepared.Template.Version.VisitType
	if visitType == "通用" {
		visitType = "初诊"
	}
	sourceReferences := map[string]any{
		"source_kind":        "工牌录音",
		"recording_id":       req.RecordingID,
		"request_id":         requestID,
		"cleaned_transcript": true,
		"prompt_code":        "emr-working-draft-generation",
		"template_code":      prepared.Template.Version.TemplateCode,
		"template_version":   prepared.Template.Version.VersionNo,
		"unresolved_items":   result.UnresolvedItems,
	}
	if config != nil {
		sourceReferences["model_provider"] = config.Provider
		sourceReferences["model_code"] = config.ModelCode
	}
	if llmResponse != nil {
		sourceReferences["llm_request_id"] = llmResponse.RequestID
	}
	encounterContext := map[string]any{
		"tenant_id":               req.TenantID,
		"encounter_id":            req.EncounterID,
		"recording_id":            req.RecordingID,
		"employee_id":             req.EmployeeID,
		"doctor_name":             req.DoctorName,
		"medical_department_code": prepared.Employee["medical_department_code"],
		"recorded_at":             req.RecordedAt,
	}
	patientSnapshot := map[string]any{}
	for key, value := range req.PatientSnapshot {
		patientSnapshot[key] = value
	}
	patientSnapshot["customer_id"] = req.CustomerID
	if strings.TrimSpace(req.CustomerName) != "" {
		patientSnapshot["name"] = req.CustomerName
	}
	return h.recordStore.SaveGeneratedWorkingDraft(ctx, req.TenantID, GeneratedWorkingDraftRequest{
		EncounterID:             req.EncounterID,
		CustomerID:              int64PtrIfPositive(req.CustomerID),
		PatientSnapshot:         patientSnapshot,
		TemplateID:              prepared.Template.Version.ID,
		DocumentType:            prepared.Template.Version.DocumentType,
		VisitType:               visitType,
		DoctorID:                req.EmployeeID,
		StartedAt:               startedAt,
		EncounterContext:        encounterContext,
		SourceReferences:        sourceReferences,
		Content:                 result.WorkingContent,
		GenerationStatus:        result.Status,
		GenerationIssues:        result.Issues,
		GenerationFailureReason: result.FailureReason,
		CreatedBy:               req.EmployeeID,
	})
}

// resolveRecordedAt 以录音表 recorded_at 为接诊时间的权威来源；拿不到录音才回退 payload。
// 录音表 recorded_at 是 timestamp without time zone（存的是北京时间），pgx 会挂 UTC
// location 读出来，因此统一按 Asia/Shanghai 重新解释挂钟值。
func (h *InternalHandler) resolveRecordedAt(ctx context.Context, payload EmrWorkerRequest) time.Time {
	if h != nil && h.pool != nil && payload.RecordingID > 0 {
		var recordedAt time.Time
		if err := h.pool.QueryRow(ctx, `
			SELECT recorded_at FROM recordings WHERE id = $1
		`, payload.RecordingID).Scan(&recordedAt); err == nil {
			return beijingWallClock(recordedAt)
		}
	}
	return parseRecordedAt(payload.RecordedAt)
}

// beijingWallClock 把「挂钟值」重新挂到 +08:00 时区（仅取年月日时分秒，不改变数字）。
func beijingWallClock(t time.Time) time.Time {
	cst := time.FixedZone("CST", 8*3600)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), cst)
}

// parseRecordedAt 兼容三种 payload 形态：
//   - "2026-11-19T22:53:40Z"（worker 历史上把北京时间标成了 Z）
//   - "2026-11-19T22:53:40+08:00"（修复后的 worker）
//   - "2026-11-19 22:53:40"（无时区）
//
// 三者都按「北京时间的挂钟值」重新解释，避免 +8 小时漂移；解析失败返回零值，
// 由调用方兜底并记录日志，不再用 time.Now() 掩盖错误。
func parseRecordedAt(value string) time.Time {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return beijingWallClock(parsed)
		}
	}
	return time.Time{}
}

func int64PtrIfPositive(value int64) *int64 {
	if value <= 0 {
		return nil
	}
	return &value
}

type EmrWorkerRequest struct {
	TenantID          int64          `json:"tenant_id"`
	RecordingID       int64          `json:"recording_id"`
	EncounterID       int64          `json:"encounter_id"`
	EmployeeID        int64          `json:"employee_id"`
	CustomerID        int64          `json:"customer_id"`
	CustomerName      string         `json:"customer_name"`
	DoctorName        string         `json:"doctor_name"`
	BusinessScope     string         `json:"business_scope"`
	RoleCode          string         `json:"role_code"`
	RecordedAt        string         `json:"recorded_at"`
	CleanedTranscript string         `json:"cleaned_transcript"`
	PatientSnapshot   map[string]any `json:"patient_snapshot,omitempty"`
}

func (r EmrWorkerRequest) validateBasic() error {
	if r.TenantID <= 0 || r.RecordingID <= 0 || r.EncounterID <= 0 || r.EmployeeID <= 0 {
		return fmt.Errorf("tenant_id、recording_id、encounter_id 和 employee_id 必须为正数")
	}
	if strings.TrimSpace(r.CleanedTranscript) == "" {
		return fmt.Errorf("cleaned_transcript is required")
	}
	if strings.TrimSpace(r.BusinessScope) == "" || strings.TrimSpace(r.RoleCode) == "" {
		return fmt.Errorf("business_scope 和 role_code 都不能为空")
	}
	if !strings.EqualFold(strings.TrimSpace(r.BusinessScope), "doctor") ||
		!strings.EqualFold(strings.TrimSpace(r.RoleCode), "doctor") {
		return fmt.Errorf("当前接口只接受 business_scope=doctor 且 role_code=doctor 的录音")
	}
	return nil
}

type preparedPrompt struct {
	Employee     map[string]any
	Template     *emrtemplate.PublishedVersionDetail
	SystemPrompt string
	UserPrompt   string
}

type emrModelConfig struct {
	ID           int64
	TenantID     int64
	FunctionType string
	Provider     string
	ModelCode    string
	ModelParams  map[string]any
}

func (h *InternalHandler) loadModelConfig(ctx context.Context, tenantID int64) (*emrModelConfig, error) {
	if h == nil || h.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	config := &emrModelConfig{}
	var rawParams []byte
	err := h.pool.QueryRow(ctx, `
		SELECT id, COALESCE(tenant_id, 0), COALESCE(function_type, ''),
		       COALESCE(provider, ''), COALESCE(model_code, ''),
		       COALESCE(model_params, extra_params, '{}'::json)
		FROM llm_model_configs
		WHERE deleted_at IS NULL
		  AND COALESCE(is_active, true) = true
		  AND function_type = $2
		  AND tenant_id IN ($1, 0)
		ORDER BY CASE WHEN tenant_id = $1 THEN 0 ELSE 1 END,
		         CASE WHEN COALESCE(is_default, false) THEN 0 ELSE 1 END,
		         updated_at DESC, id DESC
		LIMIT 1
	`, tenantID, "emr_candidate_generation").Scan(
		&config.ID, &config.TenantID, &config.FunctionType,
		&config.Provider, &config.ModelCode, &rawParams,
	)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("没有可用的电子病历模型配置：emr_candidate_generation")
	}
	if err != nil {
		return nil, fmt.Errorf("查询电子病历模型配置失败：%w", err)
	}
	if strings.TrimSpace(config.Provider) == "" || strings.TrimSpace(config.ModelCode) == "" {
		return nil, fmt.Errorf("电子病历模型配置不完整")
	}
	config.ModelParams = map[string]any{}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &config.ModelParams); err != nil {
			return nil, fmt.Errorf("解析电子病历模型参数失败：%w", err)
		}
	}
	return config, nil
}

func buildEMRLLMRequest(req EmrWorkerRequest, requestID string, prompt *preparedPrompt, config *emrModelConfig) llmgateway.TextInferenceRequest {
	params := &llmgateway.Params{
		Temperature:    0,
		MaxTokens:      4000,
		TimeoutSeconds: 120,
		ResponseFormat: "json",
	}
	if value, ok := config.ModelParams["temperature"].(float64); ok {
		params.Temperature = value
	}
	if value, ok := config.ModelParams["max_tokens"].(float64); ok && value > 0 {
		params.MaxTokens = int(value)
	}
	if value, ok := config.ModelParams["timeout_seconds"].(float64); ok && value > 0 {
		params.TimeoutSeconds = int(value)
	}
	if value, ok := config.ModelParams["response_format"].(string); ok && strings.TrimSpace(value) != "" {
		params.ResponseFormat = value
	}
	return llmgateway.TextInferenceRequest{
		TenantID:      req.TenantID,
		CallerService: "lingce-api",
		CallerModule:  "emr.record-generation",
		TraceID:       requestID,
		FunctionType:  config.FunctionType,
		Provider:      config.Provider,
		ModelCode:     config.ModelCode,
		Billing: &llmgateway.BillingMetadata{
			BusinessDomain:     "emr",
			BusinessObjectType: "recording",
			BusinessObjectID:   req.RecordingID,
			BillingSubject:     "emr_working_draft_generation",
			BillingScene:       "outpatient",
			CostLayer:          "product",
			RecordingID:        req.RecordingID,
			CustomerID:         req.CustomerID,
		},
		Messages: []llmgateway.Message{
			{Role: "system", Content: prompt.SystemPrompt},
			{Role: "user", Content: prompt.UserPrompt},
		},
		Params: params,
	}
}

func (h *InternalHandler) callLLM(ctx context.Context, request llmgateway.TextInferenceRequest) (*llmgateway.TextInferenceResponse, string, string, error) {
	if h == nil || h.llm == nil {
		return nil, "", "", fmt.Errorf("llm client is not configured")
	}
	response, requestBody, responseBody, err := h.llm.TextInferenceWithRaw(ctx, request)
	return response, string(requestBody), string(responseBody), err
}

func sectionUsesStructuredContent(section *emrtemplate.Section) bool {
	if section == nil {
		return false
	}
	return strings.Contains(section.InputType, "结构化") && len(section.Structure) > 0
}

// inlineTemplateOf 返回栏位的固定句式（structure.template）；没有则 false。
func inlineTemplateOf(section *emrtemplate.Section) (string, bool) {
	if section == nil {
		return "", false
	}
	value, ok := section.Structure["template"]
	if !ok {
		return "", false
	}
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// normalizeInlineTemplateValue 把模型返回的 {"slots":[...]} 拼回固定句式。
// 模型直接返回整句时，只有整句包含全部固定文字才采信；否则回退到默认值。
// 这样括号外文字永远来自模板，模型无法改写。
func normalizeInlineTemplateValue(value any, template string) string {
	segments, defaults := emrtemplate.InlineTemplateSegments(template)
	if object, ok := value.(map[string]any); ok {
		if raw, ok := object["slots"]; ok {
			if slots, ok := toStringSlice(raw); ok && len(slots) == len(defaults) {
				return emrtemplate.AssembleInlineTemplate(segments, defaults, slots)
			}
		}
	}
	if text, ok := value.(string); ok {
		if trimmed := strings.TrimSpace(text); trimmed != "" && inlineTextMatchesTemplate(segments, trimmed) {
			return trimmed
		}
	}
	return emrtemplate.AssembleInlineTemplate(segments, defaults, defaults)
}

func toStringSlice(value any) ([]string, bool) {
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if item == nil {
			out = append(out, "")
			continue
		}
		out = append(out, fmt.Sprint(item))
	}
	return out, true
}

func inlineTextMatchesTemplate(segments []string, text string) bool {
	cursor := 0
	for _, segment := range segments {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		index := strings.Index(text[cursor:], segment)
		if index < 0 {
			return false
		}
		cursor += index + len(segment)
	}
	return true
}

func sectionOptions(section *emrtemplate.Section) []string {
	if section == nil || section.Options == nil {
		return nil
	}
	raw, ok := section.Options["options"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			out = append(out, text)
		}
	}
	return out
}

// Empty physical-exam groups represent missing observations, not text content.
// Normalize only this known empty representation; populated malformed groups
// still fail validation, and other structured sections keep their contracts.
func validateAndNormalizeSectionValue(value any, section *emrtemplate.Section) (any, error) {
	if section.Code == "physical_exam" {
		if object, ok := value.(map[string]any); ok {
			copy := make(map[string]any, len(object))
			for key, item := range object {
				copy[key] = item
				if _, isGroup := section.Structure[key]; isGroup {
					if text, isText := item.(string); isText && strings.TrimSpace(text) == "" {
						copy[key] = map[string]any{}
					}
				}
			}
			value = copy
		}
	}
	return validateAndNormalizeStructuredEMRValue(value, section.Structure)
}

func validateAndNormalizeStructuredEMRValue(value any, structure map[string]any) (any, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("必须返回 JSON 对象")
	}
	allowed := make(map[string]struct{})
	collectStructuredKeys(structure, allowed)
	groupKeys := make(map[string]map[string]struct{})
	for group, definition := range structure {
		children := make(map[string]struct{})
		collectStructuredKeys(definition, children)
		if len(children) > 0 {
			groupKeys[group] = children
		}
	}
	// text 兼容旧的自由文本查体内容，便于模型保留无法归入子字段的明确描述。
	allowed["text"] = struct{}{}
	result := make(map[string]any, len(object))
	for key, item := range object {
		if _, ok := allowed[key]; ok {
			result[key] = normalizeStructuredEMRValue(item)
			continue
		}
		children, isGroup := groupKeys[key]
		if !isGroup {
			return nil, fmt.Errorf("包含未定义子字段 %q", key)
		}
		// 兼容模型按模板分组返回的结构，例如
		// {"vitals":{"temperature":"36.5"},"metrics":{"height":"170"}}。
		// 详情页使用扁平子字段，因此这里统一展开后保存。
		if err := flattenStructuredGroup(result, item, children); err != nil {
			return nil, fmt.Errorf("结构化分组 %q 无效：%w", key, err)
		}
	}
	return result, nil
}

func flattenStructuredGroup(result map[string]any, value any, allowed map[string]struct{}) error {
	objects := make([]map[string]any, 0, 1)
	switch typed := value.(type) {
	case map[string]any:
		objects = append(objects, typed)
	case []any:
		for _, item := range typed {
			object, ok := item.(map[string]any)
			if !ok {
				return fmt.Errorf("必须是对象或对象数组")
			}
			objects = append(objects, object)
		}
	default:
		return fmt.Errorf("必须是对象或对象数组")
	}
	for _, object := range objects {
		for key, item := range object {
			if _, ok := allowed[key]; !ok {
				return fmt.Errorf("包含未定义子字段 %q", key)
			}
			result[key] = normalizeStructuredEMRValue(item)
		}
	}
	return nil
}

func collectStructuredKeys(value any, allowed map[string]struct{}) {
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			if key, ok := item.(string); ok && strings.TrimSpace(key) != "" {
				allowed[key] = struct{}{}
			} else {
				collectStructuredKeys(item, allowed)
			}
		}
	case map[string]any:
		for _, item := range typed {
			collectStructuredKeys(item, allowed)
		}
	}
}

func normalizeStructuredEMRValue(value any) any {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	case bool:
		return typed
	case float64:
		return typed
	case []any:
		items := make([]any, 0, len(typed))
		for _, item := range typed {
			items = append(items, normalizeStructuredEMRValue(item))
		}
		return items
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			result[key] = normalizeStructuredEMRValue(item)
		}
		return result
	default:
		return strings.TrimSpace(fmt.Sprint(value))
	}
}

func formatEMRContentValue(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(typed)
	case bool:
		if typed {
			return "是"
		}
		return "否"
	case float64:
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", typed), "0"), ".")
	case []any:
		parts := make([]string, 0, len(typed))
		for _, item := range typed {
			if text := formatEMRContentValue(item); text != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "；")
	case map[string]any:
		return formatEMRContentMap(typed)
	default:
		return strings.TrimSpace(fmt.Sprint(value))
	}
}

func formatEMRContentMap(value map[string]any) string {
	if text, ok := value["text"].(string); ok && strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text)
	}
	keys := orderedEMRContentKeys(value)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		raw := value[key]
		text := formatEMRContentValue(raw)
		if strings.TrimSpace(text) == "" {
			continue
		}
		parts = append(parts, formatEMRContentPair(key, text))
	}
	return strings.Join(parts, "；")
}

func orderedEMRContentKeys(value map[string]any) []string {
	priority := map[string]int{
		"望诊": 10, "闻诊": 20, "问诊": 30, "切诊": 40,
		"舌象": 50, "脉象": 60,
		"药品": 70, "药材": 80, "剂量": 90, "用法": 100, "频次": 110, "疗程": 120, "数量": 130,
	}
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		left, leftOK := priority[keys[i]]
		right, rightOK := priority[keys[j]]
		if leftOK || rightOK {
			if left != right {
				return left < right
			}
		}
		return keys[i] < keys[j]
	})
	return keys
}

func formatEMRContentPair(key, text string) string {
	key = strings.TrimSpace(key)
	text = strings.TrimSpace(text)
	if key == "" {
		return text
	}
	lower := strings.ToLower(text)
	if strings.Contains(text, "未明确") || strings.Contains(text, "不详") || strings.Contains(lower, "unknown") {
		if strings.Contains(text, "剂量") {
			return key + "剂量未明确"
		}
		return key + text
	}
	if strings.HasPrefix(text, key) || strings.Contains(text, "：") {
		return text
	}
	if looksLikeDoseOrQuantity(text) {
		return key + text
	}
	return key + "：" + text
}

func looksLikeDoseOrQuantity(text string) bool {
	units := []string{"克", "g", "mg", "ml", "毫升", "片", "粒", "袋", "包", "支", "副", "剂", "次"}
	for _, unit := range units {
		if strings.Contains(text, unit) {
			return true
		}
	}
	return false
}

func (h *InternalHandler) preparePrompt(ctx context.Context, req EmrWorkerRequest) (*preparedPrompt, error) {
	if h == nil || h.pool == nil || h.recordStore == nil {
		return nil, fmt.Errorf("emr prompt dependencies are not configured")
	}

	employee := map[string]any{}
	var tenantID int64
	var name, roleCode, departmentCode string
	err := h.pool.QueryRow(ctx, `
		SELECT e.tenant_id,
		       COALESCE(NULLIF(e.full_name, ''), NULLIF(e.name, ''), NULLIF(e.username, ''), ''),
		       COALESCE(NULLIF(e.medical_department_code, ''), ''),
		       COALESCE((
		           SELECT lower(trim(er.role_code))
		           FROM institution_employee_roles er
		           WHERE er.tenant_id=e.tenant_id AND er.employee_id=e.id
		           ORDER BY er.updated_at DESC NULLS LAST, er.created_at DESC, er.id DESC
		           LIMIT 1
		       ), '')
		FROM employees e
		WHERE e.id=$1 AND e.tenant_id=$2 AND e.deleted_at IS NULL
	`, req.EmployeeID, req.TenantID).Scan(&tenantID, &name, &departmentCode, &roleCode)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("租户内不存在员工：employee_id=%d", req.EmployeeID)
	}
	if err != nil {
		return nil, fmt.Errorf("查询租户员工失败：%w", err)
	}
	if !strings.EqualFold(roleCode, "doctor") {
		return nil, fmt.Errorf("员工不是医生：employee_id=%d，role_code=%s", req.EmployeeID, roleCode)
	}
	if strings.TrimSpace(departmentCode) == "" {
		return nil, fmt.Errorf("医生没有配置医疗科室：employee_id=%d", req.EmployeeID)
	}
	employee = map[string]any{
		"tenant_id": tenantID, "employee_id": req.EmployeeID, "name": name,
		"role_code": roleCode, "medical_department_code": departmentCode,
	}

	templateID, err := h.recordTemplateIDForPrompt(ctx, req, departmentCode)
	if err != nil {
		return nil, err
	}
	template, err := h.recordStore.GetPublishedTemplateVersion(ctx, req.TenantID, templateID)
	if err != nil {
		return nil, err
	}
	if template == nil || template.Version == nil {
		return nil, fmt.Errorf("没有可用的当前已发布病历模板：%s", departmentCode)
	}
	systemPrompt, userPrompt, err := h.loadPrompt(ctx)
	if err != nil {
		return nil, err
	}
	systemPrompt = appendInlineTemplateSystemRule(systemPrompt, template.Sections)
	rendered := renderPrompt(userPrompt, req, employee, template)
	if hasInlineTemplate(template.Sections) {
		rendered = strings.TrimSpace(rendered) + "\n\n【固定句式栏位补充】\n栏位定义中标注“固定句式”的栏位，不适用“文本栏位返回字符串”，必须返回 {\"slots\":[...]}；slots 数量与括号数量一致，只填括号内内容，括号外文字不要输出或改写。"
	}
	if strings.TrimSpace(systemPrompt) == "" || strings.TrimSpace(rendered) == "" {
		return nil, fmt.Errorf("病历生成提示词不能为空")
	}
	return &preparedPrompt{
		Employee: employee, Template: template,
		SystemPrompt: strings.TrimSpace(systemPrompt),
		UserPrompt:   rendered,
	}, nil
}

// recordTemplateIDForPrompt 生成时优先使用病历已落库的 template_id（与建病历同一事实源），
// 查不到病历时再按 科室+就诊类型 统一解析兜底。
func (h *InternalHandler) recordTemplateIDForPrompt(ctx context.Context, req EmrWorkerRequest, departmentCode string) (string, error) {
	if recordID, err := h.recordStore.FindIDByEncounter(ctx, req.TenantID, req.EncounterID); err == nil && strings.TrimSpace(recordID) != "" {
		if record, getErr := h.recordStore.GetRaw(ctx, req.TenantID, recordID); getErr == nil && record != nil && strings.TrimSpace(record.TemplateVersionID) != "" {
			return record.TemplateVersionID, nil
		}
	}
	resolved, err := emrtemplate.ResolveCurrentTemplate(ctx, h.pool, req.TenantID, departmentCode, "", "")
	if err != nil {
		return "", err
	}
	return resolved.ID, nil
}

// RunRegeneration 用同一段听写全文、按当前病历（含新就诊类型/模板）重新执行正式生成。
// 与 Worker 的 Generate 共用 preparePrompt → LLM → 校验 → 落库 的完整链路。
func (h *InternalHandler) RunRegeneration(ctx context.Context, payload EmrWorkerRequest) (map[string]any, error) {
	requestID := fmt.Sprintf("emr-regen-%d", time.Now().UnixNano())
	prepared, err := h.preparePrompt(ctx, payload)
	if err != nil {
		return nil, err
	}
	draft := h.generateDraft(ctx, payload, requestID, prepared)
	writeOutcome, err := h.saveAndChargeGeneratedDraft(ctx, payload, requestID, prepared, draft.Config, draft.LLMResponse, draft.Result, parseRecordedAt(payload.RecordedAt))
	if err != nil {
		return nil, err
	}
	if err := h.appendGeneratedProcessRecord(ctx, payload, requestID, writeOutcome, draft.LLMResponse, draft.Result); err != nil {
		return nil, err
	}
	if h.resultBinder != nil {
		_ = h.resultBinder.BindWorkerResult(ctx, payload.TenantID, payload.RecordingID, payload.EncounterID, writeOutcome.Record.ID)
	}
	message := "病历已按指定就诊类型重新生成"
	responseContent := draft.Result.WorkingContent
	if writeOutcome.ContentPreserved {
		message = preservedGenerationMessage(draft.Result)
		responseContent = writeOutcome.Record.WorkingContent
	}
	return map[string]any{
		"code":                      "EMR_GENERATED",
		"status":                    "generated",
		"message":                   message,
		"record_id":                 writeOutcome.Record.ID,
		"template_code":             prepared.Template.Version.TemplateCode,
		"working_content":           responseContent,
		"unresolved_items":          draft.Result.UnresolvedItems,
		"generation_status":         draft.Result.Status,
		"generation_issues":         draft.Result.Issues,
		"generation_failure_reason": draft.Result.FailureReason,
		"content_preserved":         writeOutcome.ContentPreserved,
	}, nil
}

func (h *InternalHandler) loadPrompt(ctx context.Context) (string, string, error) {
	if h == nil || h.pool == nil {
		return "", "", fmt.Errorf("database pool is not configured")
	}
	var systemPrompt, userPrompt string
	err := h.pool.QueryRow(ctx, `
		SELECT COALESCE(system_prompt, ''), COALESCE(user_prompt_template, '')
		FROM recording_analysis_prompts
		WHERE code = $1 AND is_active = true
		ORDER BY updated_at DESC, id DESC
		LIMIT 1
	`, "emr_working_draft_generation_v1").Scan(&systemPrompt, &userPrompt)
	if err == pgx.ErrNoRows {
		return "", "", fmt.Errorf("没有可用的电子病历生成提示词：emr_working_draft_generation_v1")
	}
	if err != nil {
		return "", "", fmt.Errorf("查询电子病历生成提示词失败：%w", err)
	}
	if strings.TrimSpace(systemPrompt) == "" || strings.TrimSpace(userPrompt) == "" {
		return "", "", fmt.Errorf("电子病历生成提示词不完整：emr_working_draft_generation_v1")
	}
	return systemPrompt, userPrompt, nil
}

func hasInlineTemplate(sections []*emrtemplate.Section) bool {
	for _, section := range sections {
		if _, ok := inlineTemplateOf(section); ok {
			return true
		}
	}
	return false
}

// appendInlineTemplateSystemRule 在有固定句式栏位时，追加一条覆盖系统提示词
// “普通文本栏位返回自然语言字符串”的硬规则，确保模型按 slots 输出。
func appendInlineTemplateSystemRule(systemPrompt string, sections []*emrtemplate.Section) string {
	hasInline := false
	for _, section := range sections {
		if _, ok := inlineTemplateOf(section); ok {
			hasInline = true
			break
		}
	}
	if !hasInline {
		return systemPrompt
	}
	const rule = "\n\n【固定句式栏位】\n有的栏位提供了固定句式（structure.template）。这类栏位不能返回自然语言字符串，必须返回 {\"slots\":[...]}：slots 数量与括号数量一致，按顺序只填写括号内的内容；括号外文字由系统用模板拼回，不要输出或改写。无法从转写确定的括号保留给定默认值。"
	return strings.TrimSpace(systemPrompt) + rule
}

func renderPrompt(templateText string, req EmrWorkerRequest, employee map[string]any, template *emrtemplate.PublishedVersionDetail) string {
	templateContext := fmt.Sprintf(
		"模板编码：%s\n模板名称：%s\n版本：%s\n文书类型：%s\n就诊类型：%s\n专科：%s",
		strings.TrimSpace(template.Version.TemplateCode),
		strings.TrimSpace(template.Version.Name),
		strings.TrimSpace(template.Version.VersionNo),
		strings.TrimSpace(template.Version.DocumentType),
		strings.TrimSpace(template.Version.VisitType),
		strings.TrimSpace(stringValue(template.Version.SpecialtyModule)),
	)
	patientContext := map[string]any{
		"customer_id": req.CustomerID, "customer_name": req.CustomerName,
	}
	for key, value := range req.PatientSnapshot {
		patientContext[key] = value
	}
	patientJSON, _ := json.MarshalIndent(patientContext, "", "  ")
	encounterJSON, _ := json.MarshalIndent(map[string]any{
		"tenant_id": req.TenantID, "recording_id": req.RecordingID,
		"encounter_id": req.EncounterID, "employee_id": req.EmployeeID,
		"doctor_name": req.DoctorName, "recorded_at": req.RecordedAt,
		"medical_department_code": employee["medical_department_code"],
	}, "", "  ")
	values := map[string]string{
		"input_mode":        "完整工牌录音",
		"template":          templateContext,
		"template_fields":   renderGenerationFieldSpecs(template.Sections),
		"patient_context":   string(patientJSON),
		"encounter_context": string(encounterJSON),
		"transcript":        strings.TrimSpace(req.CleanedTranscript),
	}
	for key, value := range values {
		templateText = strings.ReplaceAll(templateText, "{{"+key+"}}", value)
	}
	return strings.TrimSpace(templateText)
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func renderGenerationFieldSpecs(sections []*emrtemplate.Section) string {
	lines := make([]string, 0, len(sections)*4)
	for _, section := range sections {
		if section == nil || strings.TrimSpace(section.Code) == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("【%s】%s", strings.TrimSpace(section.Code), strings.TrimSpace(section.Name)))
		if section.Code == "diagnosis" || section.Code == "tcm_diagnosis" {
			lines = append(lines, diagnosisGenerationRequirement(section.Code))
		}
		if template, ok := inlineTemplateOf(section); ok {
			_, defaults := emrtemplate.InlineTemplateSegments(template)
			lines = append(lines, "  固定句式："+template)
			lines = append(lines, fmt.Sprintf("  输出要求：返回 JSON 对象 {\"slots\":[...]}；slots 必须恰好 %d 个，按顺序对应每个括号；只填写括号内内容，禁止输出或改写括号外文字；无法从转写确定的括号保留默认值。括号默认值依次为：%s", len(defaults), strings.Join(defaults, " ｜ ")))
			if hints := emrtemplate.InlineTemplateSlotHints(template); len(hints) > 0 {
				lines = append(lines, "  槽位填写要求（按顺序）："+strings.Join(hints, "；"))
			}
		} else if !sectionUsesStructuredContent(section) {
			lines = append(lines, "  输出要求：返回简洁连贯的自然语言字符串，禁止 JSON 对象、数组或名称/备注/状态等键值对。")
			if options := sectionOptions(section); len(options) > 0 {
				lines = append(lines, "  可选值（只能选一个）："+strings.Join(options, " / "))
			}
		}
		if sectionUsesStructuredContent(section) {
			structureJSON, _ := json.Marshal(section.Structure)
			lines = append(lines, "  结构化字段定义："+string(structureJSON))
			lines = append(lines, "  结构化栏位必须返回 JSON 对象；未确认的子字段使用空字符串，不要补造数值。")
			if section.Code == "physical_exam" {
				lines = append(lines, "  vitals、metrics、text_items 是分组，不是文本子字段；返回分组时必须使用对象，整个分组没有信息时返回 {}，禁止返回空字符串、null 或数组。只有 temperature、height 等叶子字段缺失时使用空字符串。合法空值示例：{\"vitals\":{},\"metrics\":{},\"text_items\":{}}。有值示例（仅说明结构，不得复制事实）：{\"vitals\":{\"temperature\":\"36.5\"},\"metrics\":{\"height\":\"170\"},\"text_items\":{\"general_exam\":\"明确查体描述\"}}。")
			}
		}
		if requirement := extractGenerationRequirements(section.Description); requirement != "" {
			lines = append(lines, "  病历生成要求：")
			for _, line := range strings.Split(requirement, "\n") {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					lines = append(lines, "  "+trimmed)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

func diagnosisGenerationRequirement(code string) string {
	if code == "tcm_diagnosis" {
		return "  诊断必须为结构化对象：仅保留医生明确表达的中医病名、证候和依据。使用 diagnosis_name、pattern_name、basis 三个字符串键。医生明确说出病名或证候时必须提取；没有明确中医病名或证候时才留空，并记录到 unresolved_items。不得把西医疾病翻译成中医诊断，也不得根据症状推断证候。"
	}
	return "  诊断必须为结构化对象：仅保留医生明确表达的西医诊断名称和依据，使用 diagnosis_name、icd10_code、basis 三个字符串键。医生明确说出疾病名称、病理状态、分级结论或诊断判断时必须提取；这不属于模型推断。没有可靠诊断时才留空，并记录到 unresolved_items。没有可靠 ICD-10 编码时只留空 icd10_code，不得清空 diagnosis_name。禁止 text、name、diagnosis_code 等别名和顶层诊断编码。"
}

func extractGenerationRequirements(description string) string {
	text := strings.ReplaceAll(description, "\r\n", "\n")
	marker := "病历生成要求："
	start := strings.Index(text, marker)
	if start < 0 {
		return ""
	}
	rest := strings.TrimSpace(text[start+len(marker):])
	endMarkers := []string{
		"\n可执行检查类型：",
		"\n本栏位相关的多栏位联合质量要求：",
		"\n## ",
		"\n### ",
		"\n质量要求：",
	}
	end := len(rest)
	for _, endMarker := range endMarkers {
		if index := strings.Index(rest, endMarker); index >= 0 && index < end {
			end = index
		}
	}
	return strings.TrimSpace(rest[:end])
}

func (h *InternalHandler) writeFailure(w http.ResponseWriter, req EmrWorkerRequest, cause error) {
	response := map[string]any{
		"code": "EMR_PROMPT_PREPARE_FAILED", "status": "failed",
		"message": cause.Error(), "tenant_id": req.TenantID,
		"recording_id": req.RecordingID, "encounter_id": req.EncounterID,
		"employee_id": req.EmployeeID, "customer_id": req.CustomerID,
	}
	_ = h.appendDebugLog(map[string]any{"request": req, "error": cause.Error()}, response)
	httputil.WriteBadRequest(w, cause.Error())
}

func (h *InternalHandler) writeGenerationFailure(
	w http.ResponseWriter,
	req EmrWorkerRequest,
	requestID string,
	prompt *preparedPrompt,
	config *emrModelConfig,
	gatewayRequest string,
	gatewayResponse string,
	cause error,
) {
	response := map[string]any{
		"code": "EMR_GENERATION_FAILED", "status": "failed",
		"message": cause.Error(), "request_id": requestID,
		"tenant_id": req.TenantID, "recording_id": req.RecordingID,
		"encounter_id": req.EncounterID, "employee_id": req.EmployeeID,
		"customer_id": req.CustomerID,
	}
	entry := map[string]any{
		"request_id":       requestID,
		"request":          req,
		"gateway_request":  gatewayRequest,
		"gateway_response": gatewayResponse,
	}
	if prompt != nil {
		entry["employee"] = prompt.Employee
		entry["template_summary"] = map[string]any{
			"code":          prompt.Template.Version.TemplateCode,
			"version":       prompt.Template.Version.VersionNo,
			"document_type": prompt.Template.Version.DocumentType,
			"visit_type":    prompt.Template.Version.VisitType,
			"field_count":   len(prompt.Template.Sections),
		}
		entry["system_prompt"] = prompt.SystemPrompt
		entry["user_prompt"] = prompt.UserPrompt
	}
	if config != nil {
		entry["model_config"] = config
	}
	_ = h.appendBetaLog(entry, cause)
	_ = h.appendDebugLog(map[string]any{"request": req, "error": cause.Error()}, response)
	httputil.WriteBadRequest(w, cause.Error())
}

func (h *InternalHandler) appendBetaLog(entry map[string]any, callErr error) error {
	if h == nil || strings.TrimSpace(h.betaLogPath) == "" {
		return fmt.Errorf("emr beta log path is empty")
	}
	if callErr != nil {
		entry["error"] = callErr.Error()
	}
	payload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal emr beta log: %w", err)
	}
	record := fmt.Sprintf("[%s]\n%s\n\n", time.Now().Format(time.RFC3339), payload)
	h.logMu.Lock()
	defer h.logMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(h.betaLogPath), 0o755); err != nil {
		return fmt.Errorf("create emr beta log directory: %w", err)
	}
	if err := appendLogRecord(h.betaLogPath, record); err != nil {
		return fmt.Errorf("write emr beta log: %w", err)
	}
	return nil
}

// appendLogRecord 以 O_APPEND 追加写入，避免后一条请求覆盖前一条。
// 日志体量由部署侧 logrotate/目录清理兜底；这里保持文件名稳定，便于运维 tail。
func appendLogRecord(path, record string) error {
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.WriteString(record); err != nil {
		return err
	}
	return nil
}

// appendDebugLog 将每次请求和对应返回追加写入同一个文本文件。
//
// 历史实现用 os.WriteFile 覆盖写，后一条会冲掉前一条；改为 O_APPEND 追加，
// 完整保留每次生成（尤其是失败时的缺失/非法栏位清单）。使用互斥锁避免多个
// Worker 请求同时到达时交错写入。日志目录不存在时自动创建。
//
// 署名：Codex
// 时间：2026-09-12
func (h *InternalHandler) appendDebugLog(request, response map[string]any) error {
	if h == nil || strings.TrimSpace(h.logPath) == "" {
		return fmt.Errorf("emr debug log path is empty")
	}
	requestJSON, err := json.MarshalIndent(request, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal emr debug request: %w", err)
	}
	responseJSON, err := json.MarshalIndent(response, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal emr debug response: %w", err)
	}
	entry := fmt.Sprintf(
		"[%s]\nREQUEST:\n%s\nRESPONSE:\n%s\n\n",
		time.Now().Format(time.RFC3339),
		requestJSON,
		responseJSON,
	)

	h.logMu.Lock()
	defer h.logMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(h.logPath), 0o755); err != nil {
		return fmt.Errorf("create emr debug log directory: %w", err)
	}
	if err := appendLogRecord(h.logPath, entry); err != nil {
		return fmt.Errorf("write emr debug log: %w", err)
	}
	return nil
}
