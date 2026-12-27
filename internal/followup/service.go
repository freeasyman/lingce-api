package followup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Service 是随访中心 Worker 接口的最小实现。
// 署名：Codex
// 时间：2026-09-09
//
// 说明：
//  1. 接口先同步校验请求引用，再异步调用 LLM 生成随访任务并持久化。
//  2. 正式处理记录保存在数据库；可通过 FOLLOWUP_LOG_DIR 开启可选调试文件。
type Service struct {
	debugLogPath string
	// generatedTasksPath 是可选结果日志，文件写入失败不得改变入库结果。
	generatedTasksPath string
	llm                *llmgateway.Client
	pool               *pgxpool.Pool
	// billing 是计费能力（nil 表示未接入）：调模型前过统一 gate，任务落库后扣 1 人次。
	billing billingService
}

const (
	followupRunStatusPending    = "pending"
	followupRunStatusProcessing = "processing"
	followupRunStatusRetryWait  = "retry_wait"
	followupRunStatusSucceeded  = "succeeded"
	followupRunStatusFailed     = "failed"

	followupRunMaxAttempts = 3

	// followupEmptyDeliveryCode 表示模型调用成功，但没有生成任何随访任务。
	// 按产品交付口径，空结果不算交付：不扣 hour，run 直接收敛为 failed。
	followupEmptyDeliveryCode = "EMPTY_DELIVERY"
)

// errFollowupEmptyDelivery 说明空交付的具体原因，写入 run.last_error_message，
// 让运营和排查人员能直接看出“模型没有生成任务”，而不是看到 succeeded=0 条。
var errFollowupEmptyDelivery = errors.New("模型未生成任何随访任务（空交付），本次不扣额度")

// ErrInvalidRecordedAt 表示 recorded_at 不是带时区的 RFC3339 时间。
// Handler 将它映射为 400，避免格式问题被吞成 500。
var ErrInvalidRecordedAt = errors.New("recorded_at 必须是带时区的 RFC3339 时间，例如 2026-11-12T18:00:00+08:00")

// InvalidReferenceError 表示请求中的 ID 不存在，或多个 ID 不属于同一条业务链路。
// 该错误由 Handler 转换为 422 INVALID_REFERENCE，区别于 JSON/字段格式错误。
//
// 署名：Codex
// 时间：2026-09-09
type InvalidReferenceError struct {
	Message string
}

func (e *InvalidReferenceError) Error() string {
	return e.Message
}

// NewService 创建随访中心服务。
//
// 署名：Codex
// 时间：2026-09-09
func NewService(llm *llmgateway.Client, pool *pgxpool.Pool) *Service {
	service := &Service{
		llm:  llm,
		pool: pool,
	}
	service.configureLogDirectory(os.Getenv("FOLLOWUP_LOG_DIR"))
	service.startRetryWorker(context.Background())
	return service
}

func (s *Service) configureLogDirectory(directory string) {
	s.debugLogPath, s.generatedTasksPath = "", ""
	if directory = strings.TrimSpace(directory); directory != "" {
		s.debugLogPath = filepath.Join(directory, "followup_worker_debug.log")
		s.generatedTasksPath = filepath.Join(directory, "followup_generated_tasks.log")
	}
}

// AcceptRequest 读取提示词、记录拼接内容，并启动后台 LLM 调用。
//
// 接口只负责快速确认接收；模型调用使用独立上下文，避免 Worker 请求结束后
// 取消 HTTP context，造成网关侧 context canceled。
// 1. Worker 传入的清洗后转写是否正确；
// 2. 提示词文件是否被正确读取和拼接；
// 3. lingce-api 是否成功调用内部 LLM 网关；
// 4. 网关返回内容是否可查看。
//
// 署名：Codex
// 时间：2026-09-09
func (s *Service) AcceptRequest(ctx context.Context, req GenerateRequest) (*GenerateResponse, error) {
	// ID 关联校验必须在启动异步 LLM 调用之前同步完成，避免接口已经返回
	// accepted 后才发现录音、Encounter、员工或客户引用错误。
	if err := s.validateReferences(ctx, req); err != nil {
		// 引用校验发生在提示词读取之前，因此这里不伪造提示词内容；
		// 只把完整请求和校验错误追加到统一调试日志，便于排查 Worker
		// 传入了哪个 ID、哪组关联不成立。日志写入失败不能改变 422 的业务响应。
		_ = s.writeLLMLog(req, "", "", nil, nil, err)
		return nil, err
	}
	requestID := fmt.Sprintf("followup-%d", time.Now().UnixNano())
	runID, originalRequestID, created, err := s.acceptGenerationRun(ctx, requestID, req)
	if err != nil {
		return nil, err
	}
	requestID = originalRequestID
	if created {
		go s.processRun(context.Background(), runID)
	}

	return &GenerateResponse{
		Code:         "ACCEPTED",
		Status:       "accepted",
		Message:      "received",
		RequestID:    requestID,
		TenantID:     req.TenantID,
		RecordingID:  req.RecordingID,
		EncounterID:  req.EncounterID,
		EmployeeID:   req.EmployeeID,
		CustomerID:   req.CustomerID,
		CustomerName: req.CustomerName,
		LLMStatus:    "accepted",
	}, nil
}

// validateReferences 一次性校验请求中的所有数据库引用及其跨表关系。
//
// 不能只分别判断 ID 是否存在：随访任务必须来自同一个租户、同一条录音、
// 同一个 Encounter，并且录音上的员工和客户也必须与请求体一致。使用一条
// JOIN 查询可同时保证这些条件，任一条件不满足都会返回 INVALID_REFERENCE。
//
// 署名：Codex
// 时间：2026-09-09
func (s *Service) validateReferences(ctx context.Context, req GenerateRequest) error {
	if s.pool == nil {
		return fmt.Errorf("database pool is not configured")
	}

	var exists int
	err := s.pool.QueryRow(ctx, `
		SELECT 1
		FROM recordings r
		JOIN encounters e
		  ON e.id = r.encounter_id
		 AND e.tenant_id = r.tenant_id
		 AND (
			(e.source_type = 'recording' AND e.source_id = r.id)
			OR (e.source_type = 'realtime'
			    AND e.provider_id = r.employee_id)
		 )
		JOIN employees emp
		  ON emp.id = r.employee_id
		 AND emp.tenant_id = r.tenant_id
		 AND emp.deleted_at IS NULL
		 AND (e.source_type <> 'realtime' OR (
			SELECT lower(trim(er.role_code)) FROM institution_employee_roles er
			WHERE er.tenant_id = emp.tenant_id AND er.employee_id = emp.id
			ORDER BY er.updated_at DESC NULLS LAST, er.created_at DESC, er.id DESC LIMIT 1
		 ) = 'doctor')
		JOIN customers c
		  ON c.id = r.customer_id
		 AND c.tenant_id = r.tenant_id
		 AND c.deleted_at IS NULL
		 AND (e.source_type <> 'realtime'
		      OR e.patient_id IS NULL
		      OR e.patient_id = c.id)
		JOIN tenants t
		  ON t.id = r.tenant_id
		 AND t.deleted_at IS NULL
		WHERE r.id = $1
		  AND r.tenant_id = $2
		  AND r.encounter_id = $3
		  AND r.employee_id = $4
		  AND r.customer_id = $5
		  -- 随访只面向医生录音；这里与前端列表/统计使用同一口径，
		  -- 避免咨询师、治疗师、前台录音生成任务后被查询层过滤。
		  AND (
			lower(trim(COALESCE(r.business_scope, ''))) = 'doctor'
			OR lower(trim(COALESCE(r.resolved_role_code, ''))) IN ('doctor', 'doctor_patient', 'doctor_conversion')
		  )
		LIMIT 1
	`, req.RecordingID, req.TenantID, req.EncounterID, req.EmployeeID, req.CustomerID).Scan(&exists)
	if err == nil {
		return nil
	}
	if err == pgx.ErrNoRows {
		return &InvalidReferenceError{
			Message: fmt.Sprintf(
				"invalid references: tenant_id=%d, recording_id=%d, encounter_id=%d, employee_id=%d, customer_id=%d",
				req.TenantID, req.RecordingID, req.EncounterID, req.EmployeeID, req.CustomerID,
			),
		}
	}
	return fmt.Errorf("validate followup references: %w", err)
}

// followupGenerationRun 是 followup_generation_runs 表中的一条业务处理记录。
//
// 这张表同时承担随访生成的业务日志和补偿队列：API 收到 Worker 请求后
// 先写入 pending 记录，再异步推进到 processing / succeeded / retry_wait / failed。
//
// 署名：Codex
// 时间：2026-09-10
type followupGenerationRun struct {
	ID                 int64
	RequestID          string
	Request            GenerateRequest
	AttemptCount       int
	MaxAttempts        int
	PromptVersion      string
	GenerationModel    string
	LLMResponsePayload []byte
}

// createGenerationRun 持久化 Worker 请求，作为随访生成的正式业务日志起点。
//
// 只有请求体字段和跨表引用都通过校验后，才会进入本函数。写入成功后接口
// 才能返回 ACCEPTED，这样即使 API 随后重启，也可以由补偿扫描继续处理。
//
// 署名：Codex
// 时间：2026-09-10
// acceptGenerationRun 使用录音行锁串行化同一 tenant_id + recording_id 的接收。
// 锁与查询、插入在同一事务中，适用于多个 API 实例；历史重复记录取最早一条。
//
// 幂等键优先使用 Worker 的 analysis_run_id：同一分析 run 的重复回调只处理一次，
// 新的分析 run（包括用户主动重新分析）允许重新生成任务。旧调用方没有
// analysis_run_id 时，继续退回按 tenant_id + recording_id 去重。
//
// 署名：Codex；时间：2026-10-06；更新：2026-10-24。
func (s *Service) acceptGenerationRun(ctx context.Context, requestID string, req GenerateRequest) (int64, string, bool, error) {
	if s.pool == nil {
		return 0, "", false, fmt.Errorf("database pool is not configured")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, "", false, err
	}
	defer tx.Rollback(ctx)
	var recordingID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM recordings WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, req.TenantID, req.RecordingID).Scan(&recordingID); err != nil {
		return 0, "", false, fmt.Errorf("lock followup recording: %w", err)
	}
	var existingID int64
	var existingRequestID string
	if analysisRunID := strings.TrimSpace(req.AnalysisRunID); analysisRunID != "" {
		err = tx.QueryRow(ctx, `SELECT id, request_id FROM followup_generation_runs WHERE tenant_id=$1 AND analysis_run_id=$2 ORDER BY id ASC LIMIT 1`, req.TenantID, analysisRunID).Scan(&existingID, &existingRequestID)
	} else {
		err = tx.QueryRow(ctx, `SELECT id, request_id FROM followup_generation_runs WHERE tenant_id=$1 AND recording_id=$2 ORDER BY id ASC LIMIT 1`, req.TenantID, req.RecordingID).Scan(&existingID, &existingRequestID)
	}
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return 0, "", false, err
		}
		return existingID, existingRequestID, false, nil
	}
	if err != pgx.ErrNoRows {
		return 0, "", false, fmt.Errorf("load existing followup generation run: %w", err)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return 0, "", false, fmt.Errorf("marshal followup generation request: %w", err)
	}
	recordedAt, err := parseOptionalRecordedAt(req.RecordedAt)
	if err != nil {
		return 0, "", false, err
	}

	var runID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO followup_generation_runs (
			tenant_id, recording_id, encounter_id, employee_id, customer_id,
			customer_name, doctor_name, recorded_at, request_id, request_payload,
			analysis_run_id, prompt_code, status, attempt_count, max_attempts, created_at, updated_at
		)
		VALUES (
			$1, $2, $3, $4, $5,
			NULLIF($6, ''), NULLIF($7, ''), $8, $9, $10::jsonb,
			NULLIF($11, ''), $12, 'pending', 0, $13, NOW(), NOW()
		)
		RETURNING id
	`, req.TenantID, req.RecordingID, req.EncounterID, req.EmployeeID, req.CustomerID,
		strings.TrimSpace(req.CustomerName), strings.TrimSpace(req.DoctorName), recordedAt,
		requestID, payload, strings.TrimSpace(req.AnalysisRunID), followupPromptCode, followupRunMaxAttempts).Scan(&runID)
	if err != nil {
		return 0, "", false, fmt.Errorf("create followup generation run: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", false, err
	}
	return runID, requestID, true, nil
}

// startRetryWorker 启动随访生成补偿扫描。
//
// API 进程内每 30 秒扫描一次 pending / retry_wait 记录。它解决的是：
// 请求已经被 API 接收，但后台 LLM 调用、JSON 解析或任务入库失败后的恢复。
// 这里不是 Worker 到 API 的 HTTP 重试；Worker 只负责把请求送达。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) startRetryWorker(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.processDueRetryRuns(context.Background())
			}
		}
	}()
}

// processDueRetryRuns 处理到期的随访补偿记录。
//
// pending 代表已接收但尚未处理；retry_wait 代表上次处理失败但仍允许重试。
// processing 超过 10 分钟则视为 API 进程中断留下的孤儿记录，也重新纳入补偿。
// 每次只取少量记录，避免补偿扫描长期占用 API 资源。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) processDueRetryRuns(ctx context.Context) {
	if s.pool == nil {
		return
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id
		FROM followup_generation_runs
		WHERE (
			(status IN ('pending', 'retry_wait')
			 AND (next_retry_at IS NULL OR next_retry_at <= NOW()))
			OR
			(status = 'processing'
			 AND started_at IS NOT NULL
			 AND started_at <= NOW() - INTERVAL '10 minutes')
		)
		ORDER BY created_at ASC
		LIMIT 10
	`)
	if err != nil {
		return
	}
	defer rows.Close()

	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			continue
		}
		s.processRun(context.Background(), id)
	}
}

// processRun 执行一条随访生成记录。
//
// 如果记录中已经保存了 LLM 返回内容，则直接复用该结果解析并入库，不再重复
// 调用大模型；只有没有 LLM 返回内容时，才重新读取提示词并调用 LLM 网关。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) processRun(parent context.Context, runID int64) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()
	var claimedRun *followupGenerationRun
	completed := false
	// 处理协程无论以何种原因退出，都必须把 processing 收敛到可重试或失败。
	// 不能复用已经超时/取消的业务 ctx，否则状态更新会再次失败并留下孤儿记录。
	defer func() {
		if claimedRun == nil || completed || s.pool == nil {
			return
		}
		settleCtx, settleCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer settleCancel()
		if err := s.markRunFailure(settleCtx, claimedRun, "", "", nil, nil, "PROCESS_ABORTED", context.Cause(ctx), true); err != nil {
			slog.Error("failed to settle followup generation run", "run_id", runID, "error", err)
		}
	}()
	// 后台协程不能把 panic 留在 processing 状态。任何未预期异常都必须
	// 收敛为 retry_wait/failed，交给补偿扫描继续处理，并保留错误信息。
	// 署名：Codex
	// 时间：2026-10-09
	defer func() {
		if recovered := recover(); recovered != nil {
			message := fmt.Sprintf("followup generation panic: %v", recovered)
			failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer failureCancel()
			var err error
			if claimedRun != nil {
				err = s.markRunFailure(failureCtx, claimedRun, "", "", nil, nil, "PANIC", errors.New(message), true)
			} else if s.pool != nil {
				_, err = s.pool.Exec(failureCtx, `UPDATE followup_generation_runs SET status='failed', last_error_code='PANIC', last_error_message=$2, failed_at=NOW(), updated_at=NOW() WHERE id=$1 AND status='processing'`, runID, message)
			}
			if err != nil {
				slog.Error("failed to persist followup panic state", "run_id", runID, "error", err)
			}
		}
	}()

	run, err := s.claimGenerationRun(ctx, runID)
	if err != nil {
		return
	}
	claimedRun = run
	req := run.Request

	prompt, userPrompt, customerPromptName, err := s.preparePrompt(ctx, req)
	if err != nil {
		failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.markRunFailure(failureCtx, run, "", "", nil, nil, "PROMPT_ERROR", err, false)
		failureCancel()
		_ = s.writeLLMLog(req, "", "", nil, nil, err)
		return
	}

	cfg, err := s.loadModelConfig(ctx, req.TenantID)
	if err != nil {
		failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.markRunFailure(failureCtx, run, "", "", nil, nil, "MODEL_CONFIG_ERROR", err, false)
		failureCancel()
		_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, nil, nil, err)
		return
	}

	var resp *llmgateway.TextInferenceResponse
	if len(run.LLMResponsePayload) > 0 {
		resp, err = decodeSavedLLMResponse(run.LLMResponsePayload)
		if err != nil {
			failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, "LLM_RESPONSE_DECODE_ERROR", err, false)
			failureCancel()
			_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, cfg, nil, err)
			return
		}
	} else {
		// 调模型前先过额度软闸门：额度不足时不调模型、不扣量，把本次 run 标记为失败。
		resp, err = s.callLLMWithQuotaGate(ctx, req, func() (*llmgateway.TextInferenceResponse, error) {
			return s.callLLM(ctx, req, prompt.SystemPrompt, userPrompt, cfg)
		})
		if err != nil {
			failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
			if errors.Is(err, ErrFollowupQuotaExhausted) {
				_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, followupQuotaExhaustedCode, err, false)
				failureCancel()
				return
			}
			if errors.Is(err, billing.ErrTenantInactive) {
				_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, followupTenantInactiveCode, err, false)
				failureCancel()
				return
			}
			if errors.Is(err, billing.ErrSubscriptionExpired) {
				_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, followupSubscriptionExpiredCode, err, false)
				failureCancel()
				return
			}
			if errors.Is(err, billing.ErrProductNotOpened) {
				_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, followupProductNotOpenedCode, err, false)
				failureCancel()
				return
			}
			_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, nil, nil, classifyFollowupErrorCode(err), err, isRetryableFollowupError(err))
			failureCancel()
			_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, cfg, nil, err)
			return
		}
		if err := s.saveRunLLMResponse(ctx, run.ID, prompt.Version, cfg.ModelCode, resp); err != nil {
			failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, resp, nil, "RUN_LOG_ERROR", err, true)
			failureCancel()
			_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, cfg, resp, err)
			return
		}
	}
	_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, cfg, resp, nil)
	taskCount, generatedPayload, err := s.saveGeneratedTasks(ctx, req, resp, prompt.Version, customerPromptName)
	if err != nil {
		// LLM 已经成功返回；任务校验或入库失败只记录错误，
		// 不改变已经返回给 Worker 的 accepted 响应。
		failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.markRunFailure(failureCtx, run, prompt.Version, cfg.ModelCode, resp, generatedPayload, classifyFollowupErrorCode(err), err, isRetryableFollowupError(err))
		failureCancel()
		_ = s.writeLLMLog(req, prompt.SystemPrompt, userPrompt, cfg, resp, err)
		return
	}
	// 交付判定统一收敛到 settleGeneratedTasks：至少 1 条任务才扣 1 人次，
	// 空结果按失败处理且不扣量。
	s.settleGeneratedTasks(ctx, run, prompt.Version, cfg.ModelCode, resp, generatedPayload, taskCount)
	completed = true
}

// settleGeneratedTasks 按产品交付口径收敛一次随访分析结果。
//
// 交付判定：模型必须至少生成 1 条通过字段校验的随访任务（以解析后的
// taskCount 为准）。只有非空交付才扣 hour 并把 run 标记 succeeded；空结果
// 属于空交付，不扣量，run 收敛为 failed（last_error_code=EMPTY_DELIVERY），
// 并写明“模型未生成任何随访任务”，避免出现持久化 0 条却静默成功的记录。
//
// 空交付不做自动重试：模型对同一份转写再次生成空结果的概率高，重试只会
// 增加模型成本；运营可换新的 analysis_run_id 主动重跑。
//
// 署名：Codex
// 时间：2026-11-12
func (s *Service) settleGeneratedTasks(ctx context.Context, run *followupGenerationRun, promptVersion, modelCode string, response *llmgateway.TextInferenceResponse, generatedPayload []byte, taskCount int) {
	if run == nil {
		return
	}
	if taskCount <= 0 {
		failureCtx, failureCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer failureCancel()
		if err := s.markRunFailure(failureCtx, run, promptVersion, modelCode, response, generatedPayload, followupEmptyDeliveryCode, errFollowupEmptyDelivery, false); err != nil {
			slog.Error("failed to mark empty followup delivery", "run_id", run.ID, "error", err)
		}
		slog.Warn("followup analysis generated no tasks; empty delivery is not charged",
			"tenant_id", run.Request.TenantID,
			"recording_id", run.Request.RecordingID,
			"run_id", run.ID,
			"task_count", taskCount,
			"error_code", followupEmptyDeliveryCode,
			"error", errFollowupEmptyDelivery)
		return
	}
	// 随访任务已经成功持久化，扣 person 1 人次；扣量失败只告警，不回滚任务。
	s.chargeFollowupAnalysis(ctx, run.Request.TenantID, run.Request.RecordingID)
	s.markRunSucceeded(ctx, run.ID, promptVersion, modelCode, response, generatedPayload, taskCount)
}

// preparePrompt 读取全局提示词和租户覆盖，并渲染本次请求的用户提示词。
//
// 该函数集中保留原有提示词读取逻辑，补偿重试和首次处理都使用同一份逻辑，
// 保证两条路径不会出现提示词来源不一致。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) preparePrompt(ctx context.Context, req GenerateRequest) (*promptConfig, string, string, error) {
	prompt, err := s.loadPrompt(ctx, req.TenantID)
	if err != nil {
		return nil, "", "", err
	}
	// 最后追加当前接口契约，避免旧数据库提示词或租户覆盖遗漏必填字段。
	prompt.SystemPrompt += followupTimeBasisContract
	// 患者姓名以客户档案为准：录音识别名可能听错字，只作为审计快照保留，不进入话术。
	customerName, customerGender, customerAge := s.loadCustomerProfileForPrompt(ctx, req)
	return prompt, renderUserPrompt(prompt.UserPromptTemplate, req, customerName, customerGender, customerAge), customerName, nil
}

// loadCustomerProfileForPrompt 读取客户已记录的性别和年龄，注入用户提示词。
// 性别只保留“男/女”两个有效值，其他值（其他/未知/空）一律视为未提供，
// 模型按提示词规则退回到全名或“您好”。年龄只用于老年患者的表达适配。
// 客户不存在或查询失败时返回空值，不阻断生成链路。
//
// 署名：Codex
// 时间：2026-12-11
// normalizePatientGender 把客户档案里的性别统一成中文：部分客户档案是 male/female 等英文值，
// 随访任务与界面只认中文（男/女/其他/未知），避免界面出现英文。
func normalizePatientGender(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "male", "m", "man":
		return "男"
	case "female", "f", "woman":
		return "女"
	case "other":
		return "其他"
	case "unknown":
		return "未知"
	}
	return strings.TrimSpace(raw)
}

func (s *Service) loadCustomerProfileForPrompt(ctx context.Context, req GenerateRequest) (name, gender, age string) {
	if s.pool == nil || req.TenantID <= 0 || req.CustomerID <= 0 {
		return "", "", ""
	}
	var rawName, rawGender, rawAge string
	_ = s.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(trim(name), ''), ''), COALESCE(NULLIF(trim(gender), ''), ''), COALESCE(age::text, '')
		FROM customers
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL
	`, req.TenantID, req.CustomerID).Scan(&rawName, &rawGender, &rawAge)
	name = greetingCustomerName(rawName)
	switch normalizePatientGender(rawGender) {
	case "男", "女":
		gender = normalizePatientGender(rawGender)
	}
	return name, gender, strings.TrimSpace(rawAge)
}

// claimGenerationRun 把一条待处理记录原子地领取为 processing，并读取请求内容。
//
// UPDATE 条件限制在 pending/retry_wait 以及超时 processing，避免多个补偿扫描
// 协程同时处理同一条记录；超时 processing 用于恢复 API 重启或协程中断留下的记录。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) claimGenerationRun(ctx context.Context, runID int64) (*followupGenerationRun, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	var run followupGenerationRun
	var requestPayload []byte
	var llmResponse []byte
	err := s.pool.QueryRow(ctx, `
		UPDATE followup_generation_runs
		SET status = 'processing', started_at = NOW(), updated_at = NOW()
		WHERE id = $1
		  AND (
			status IN ('pending', 'retry_wait')
			OR (
				status = 'processing'
				AND started_at IS NOT NULL
				AND started_at <= NOW() - INTERVAL '10 minutes'
			)
		  )
		RETURNING id, request_id, request_payload, attempt_count, max_attempts,
		          COALESCE(llm_response_payload, '{}'::jsonb)
	`, runID).Scan(&run.ID, &run.RequestID, &requestPayload, &run.AttemptCount, &run.MaxAttempts, &llmResponse)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(requestPayload, &run.Request); err != nil {
		return nil, fmt.Errorf("decode followup generation request: %w", err)
	}
	if string(llmResponse) != "{}" && string(llmResponse) != "null" {
		run.LLMResponsePayload = llmResponse
	}
	return &run, nil
}

// saveRunLLMResponse 在业务日志表中保存 LLM 原始响应。
//
// 这个保存动作必须发生在任务解析和任务入库之前。后续如果任务入库失败，
// 补偿逻辑可以复用该响应而不再次消耗 LLM。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) saveRunLLMResponse(ctx context.Context, runID int64, promptVersion, modelCode string, response *llmgateway.TextInferenceResponse) error {
	if response == nil {
		return fmt.Errorf("llm response is nil")
	}
	payload, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("marshal llm response: %w", err)
	}
	_, err = s.pool.Exec(ctx, `
		UPDATE followup_generation_runs
		SET prompt_version = $2,
		    generation_model = NULLIF($3, ''),
		    llm_request_id = NULLIF($4, ''),
		    llm_response_payload = $5::jsonb,
		    updated_at = NOW()
		WHERE id = $1
	`, runID, promptVersion, modelCode, response.RequestID, payload)
	return err
}

// markRunSucceeded 将业务处理记录标记为成功。
//
// 只有任务已经成功写入 recording_tasks 后才进入 succeeded。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) markRunSucceeded(ctx context.Context, runID int64, promptVersion, modelCode string, response *llmgateway.TextInferenceResponse, generatedPayload []byte, taskCount int) {
	if s == nil || s.pool == nil {
		return
	}
	var responsePayload []byte
	responseRequestID := ""
	if response != nil {
		responsePayload, _ = json.Marshal(response)
		responseRequestID = response.RequestID
	}
	_, _ = s.pool.Exec(ctx, `
		UPDATE followup_generation_runs
		SET status = 'succeeded',
		    prompt_version = $2,
		    generation_model = NULLIF($3, ''),
		    llm_request_id = NULLIF($4, ''),
		    llm_response_payload = COALESCE(NULLIF($5::jsonb, 'null'::jsonb), llm_response_payload),
		    generated_tasks_payload = NULLIF($6::jsonb, 'null'::jsonb),
		    persisted_task_count = $7,
		    completed_at = NOW(),
		    next_retry_at = NULL,
		    last_error_code = NULL,
		    last_error_message = NULL,
		    updated_at = NOW()
		WHERE id = $1
	`, runID, promptVersion, modelCode, responseRequestID, responsePayload, generatedPayload, taskCount)
}

// markRunFailure 记录失败并决定进入 retry_wait 或最终 failed。
//
// retryable=true 且未超过 max_attempts 时，使用递增退避安排下一次扫描；
// 不可重试错误或超过次数则直接进入 failed。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) markRunFailure(ctx context.Context, run *followupGenerationRun, promptVersion, modelCode string, response *llmgateway.TextInferenceResponse, generatedPayload []byte, code string, cause error, retryable bool) error {
	if run == nil || s.pool == nil {
		return nil
	}
	nextAttempt := run.AttemptCount + 1
	status := followupRunStatusFailed
	var nextRetry any
	if retryable && nextAttempt < run.MaxAttempts {
		status = followupRunStatusRetryWait
		nextRetry = time.Now().Add(time.Duration(nextAttempt*nextAttempt) * time.Minute)
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	var responsePayload []byte
	responseRequestID := ""
	if response != nil {
		responsePayload, _ = json.Marshal(response)
		responseRequestID = response.RequestID
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE followup_generation_runs
		SET status = $2::text,
		    attempt_count = $3,
		    prompt_version = NULLIF($4::text, ''),
		    generation_model = NULLIF($5::text, ''),
		    llm_request_id = NULLIF($6::text, ''),
		    llm_response_payload = COALESCE(NULLIF($7::jsonb, 'null'::jsonb), llm_response_payload),
		    generated_tasks_payload = COALESCE(NULLIF($8::jsonb, 'null'::jsonb), generated_tasks_payload),
		    next_retry_at = $9::timestamptz,
		    last_error_code = NULLIF($10::text, ''),
		    last_error_message = NULLIF($11::text, ''),
		    failed_at = CASE WHEN $2::text = 'failed' THEN NOW() ELSE failed_at END,
		    updated_at = NOW()
		WHERE id = $1 AND status = 'processing'
	`, run.ID, status, nextAttempt, promptVersion, modelCode, responseRequestID,
		responsePayload, generatedPayload, nextRetry, code, message)
	return err
}

func decodeSavedLLMResponse(payload []byte) (*llmgateway.TextInferenceResponse, error) {
	var response llmgateway.TextInferenceResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, fmt.Errorf("decode saved llm response: %w", err)
	}
	return &response, nil
}

func parseOptionalRecordedAt(value string) (any, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	// 只接受带时区的 RFC3339：不带时区的时间会随服务器/数据库时区漂移，
	// 计算“三天后”等相对随访时间时产生错误，必须按参数错误拒绝。
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, fmt.Errorf("%w（收到 %q）", ErrInvalidRecordedAt, value)
	}
	return parsed, nil
}

func classifyFollowupErrorCode(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "timeout"), strings.Contains(message, "context deadline"), strings.Contains(message, "context canceled"):
		return "TIMEOUT"
	case strings.Contains(message, "insert generated task"), strings.Contains(message, "recording task"):
		return "TASK_PERSIST_ERROR"
	case strings.Contains(message, "decode generated tasks"):
		return "LLM_OUTPUT_INVALID"
	default:
		return "PROCESSING_ERROR"
	}
}

func isRetryableFollowupError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "timeout") ||
		strings.Contains(message, "context deadline") ||
		strings.Contains(message, "context canceled") ||
		strings.Contains(message, "connection") ||
		strings.Contains(message, "temporarily unavailable") ||
		strings.Contains(message, "insert generated task") ||
		strings.Contains(message, "recording task")
}

type generatedTasksPayload struct {
	Tasks []generatedTask `json:"tasks"`
}

type generatedTask struct {
	Category        string   `json:"category"`
	IntentCode      string   `json:"intent_code"`
	SignalSubset    []string `json:"signal_subset"`
	PhoneScript     string   `json:"phone_script"`
	WechatContent   string   `json:"wechat_content"`
	TimeBasis       string   `json:"time_basis"`
	Title           string   `json:"title"`
	ContactTime     string   `json:"contact_time"`
	TargetDate      string   `json:"target_date"`
	Purpose         string   `json:"purpose"`
	Background      string   `json:"background"`
	Script          string   `json:"script"`
	Evidence        string   `json:"evidence"`
	QuestionFocus   string   `json:"question_focus"`
	EscalationHint  string   `json:"escalation_hint"`
	RiskLevel       string   `json:"risk_level"`
	RiskNotes       string   `json:"risk_notes"`
	ComplianceNotes string   `json:"compliance_notes"`
	ContactMethod   string   `json:"contact_method"`
	Executor        string   `json:"executor"`
	EditableFields  []string `json:"editable_fields"`
}

// normalizeGeneratedTargetDate 对模型输出的复诊目标日做确定性归位：
// 完整日期（YYYY-MM-DD）或年月（YYYY-MM）若早于就诊时间，自动 +1 年，
// 与 contact_time 的跨年兜底保持一致；空串与非日期格式原样返回。
// 署名：Codex
// 时间：2026-12-27
func normalizeGeneratedTargetDate(raw, recordedAt string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	loc := time.UTC
	if anchor, err := time.Parse(time.RFC3339, recordedAt); err == nil {
		loc = anchor.Location()
	}
	tryParse := func(layout, value string) (time.Time, bool) {
		t, err := time.ParseInLocation(layout, value, loc)
		return t, err == nil
	}
	anchor, anchorErr := time.Parse(time.RFC3339, recordedAt)
	anchorOK := anchorErr == nil
	if len(v) == 10 {
		if t, ok := tryParse("2006-01-02", v); ok && anchorOK && t.Before(anchor) {
			return t.AddDate(1, 0, 0).Format("2006-01-02")
		}
		return v
	}
	if len(v) == 7 {
		if t, ok := tryParse("2006-01", v); ok && anchorOK && t.Before(anchor.AddDate(0, -1, 0)) {
			return t.AddDate(1, 0, 0).Format("2006-01")
		}
		return v
	}
	return v
}

// normalizeDueAgainstTarget 对带复诊目标日的任务做“提醒日贴着目标日”的确定性校验：
// 目标日为完整日期（YYYY-MM-DD）→ 直接作为 D；为年月（YYYY-MM）→ 按“就诊日 +
// 月份差（同月同日）”推算 D；提醒日早于 D-3 天、或晚于 D，均归位到 D-3 天 10:00。
// 差距 ≤10 天的保持模型原值（如“七副药次日确认、6 天后服完”）。空目标日不改。
// 署名：Codex
// 时间：2026-12-27
func normalizeDueAgainstTarget(dueAt time.Time, rawTarget, recordedAt string) time.Time {
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return dueAt
	}
	loc := hospitalLocalLocation()
	if anchor, err := time.Parse(time.RFC3339, recordedAt); err == nil {
		loc = anchor.Location()
	}
	var targetDay time.Time
	switch len(target) {
	case 10: // YYYY-MM-DD
		t, err := time.ParseInLocation("2006-01-02", target, loc)
		if err != nil {
			return dueAt
		}
		targetDay = t
	case 7: // YYYY-MM：目标月 = 就诊月 + 月差（同月同日）
		t, err := time.ParseInLocation("2006-01", target, loc)
		anchor, aerr := time.Parse(time.RFC3339, recordedAt)
		if err != nil || aerr != nil {
			return dueAt
		}
		monthDiff := (t.Year()-anchor.Year())*12 + int(t.Month()) - int(anchor.Month())
		d := anchor.AddDate(0, monthDiff, 0)
		if d.Day() != anchor.Day() { // 月末溢出（如 1月31日 +1 月）
			last := time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, loc)
			d = time.Date(t.Year(), t.Month(), last.Day(), 0, 0, 0, 0, loc)
		}
		targetDay = d
	default:
		return dueAt
	}
	const maxGap = 10 * 24 * time.Hour
	if dueAt.After(targetDay) || targetDay.Sub(dueAt) > maxGap {
		return time.Date(targetDay.Year(), targetDay.Month(), targetDay.Day()-3, 10, 0, 0, 0, loc)
	}
	return dueAt
}

const maxGeneratedFollowupTasks = 2

// saveGeneratedTasks 解析 LLM 生成结果，并把每条任务持久化到 recording_tasks。
//
// 一个 LLM 响应中的所有任务使用同一个数据库事务：全部任务都通过校验并成功
// 插入后才提交，任一条任务失败则全部回滚。入库后仍追加写入独立结果日志，便于
// 对照数据库记录查看模型原始结果。返回任务数量和结构化任务载荷，供
// followup_generation_runs 保存正式业务处理结果。
//
// 署名：Codex
// 时间：2026-09-09
func (s *Service) saveGeneratedTasks(ctx context.Context, req GenerateRequest, response *llmgateway.TextInferenceResponse, promptVersion, customerPromptName string) (int, []byte, error) {
	if response == nil {
		return 0, nil, fmt.Errorf("llm response is nil")
	}
	if strings.TrimSpace(response.Content) == "" {
		return 0, nil, fmt.Errorf("llm response content is empty")
	}

	payload, err := parseGeneratedTasks(response.Content, customerPromptName)
	if err != nil {
		return 0, nil, err
	}
	if err := s.persistGeneratedTasks(ctx, req, response, promptVersion, payload.Tasks); err != nil {
		rawPayload, _ := json.Marshal(payload)
		return 0, rawPayload, err
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, fmt.Errorf("marshal generated tasks payload: %w", err)
	}
	if err := s.writeGeneratedTasksLog(req, response, payload); err != nil {
		// 数据库事务已提交。可选诊断文件失败不能把成功任务标记为 failed。
		slog.Warn("followup result log unavailable; tasks persisted", "tenant_id", req.TenantID, "recording_id", req.RecordingID, "error", err)
	}
	return len(payload.Tasks), rawPayload, nil
}

func (s *Service) writeGeneratedTasksLog(req GenerateRequest, response *llmgateway.TextInferenceResponse, payload *generatedTasksPayload) error {
	if s.generatedTasksPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.generatedTasksPath), 0o755); err != nil {
		return fmt.Errorf("create generated tasks log dir: %w", err)
	}

	entry := map[string]any{
		"saved_at":             time.Now().Format(time.RFC3339),
		"tenant_id":            req.TenantID,
		"recording_id":         req.RecordingID,
		"encounter_id":         req.EncounterID,
		"employee_id":          req.EmployeeID,
		"doctor_name":          req.DoctorName,
		"customer_id":          req.CustomerID,
		"customer_name":        req.CustomerName,
		"recorded_at":          req.RecordedAt,
		"llm_request_id":       response.RequestID,
		"provider":             response.Provider,
		"model_code":           response.ModelCode,
		"generated_tasks":      response.Content,
		"persisted_task_count": len(payload.Tasks),
	}
	entryPayload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal generated tasks: %w", err)
	}

	file, err := os.OpenFile(s.generatedTasksPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open generated tasks file: %w", err)
	}
	defer file.Close()

	if _, err := fmt.Fprintf(file, "[%s]\n%s\n\n", time.Now().Format(time.RFC3339), strings.TrimSpace(string(entryPayload))); err != nil {
		return fmt.Errorf("write generated tasks file: %w", err)
	}
	return nil
}

// parseGeneratedTasks 解析模型要求的 JSON 结构，并校验入库所需的最小字段。
//
// 署名：Codex
// 时间：2026-09-09
func parseGeneratedTasks(content, customerName string) (*generatedTasksPayload, error) {
	normalized := strings.TrimSpace(content)
	normalized = strings.TrimPrefix(normalized, "```json")
	normalized = strings.TrimPrefix(normalized, "```JSON")
	normalized = strings.TrimSuffix(strings.TrimSpace(normalized), "```")
	normalized = strings.TrimSpace(normalized)

	var payload generatedTasksPayload
	if err := json.Unmarshal([]byte(normalized), &payload); err != nil {
		return nil, fmt.Errorf("decode generated tasks: %w", err)
	}
	if len(payload.Tasks) > maxGeneratedFollowupTasks {
		return nil, fmt.Errorf("generated task count %d exceeds maximum %d", len(payload.Tasks), maxGeneratedFollowupTasks)
	}
	for index := range payload.Tasks {
		task := &payload.Tasks[index]
		// 兼容旧模型输出：只写了 script 没写 phone_script 时回退；此后 script 一律是 phone_script 的副本。
		if task.PhoneScript == "" {
			task.PhoneScript = task.Script
		}
		// 面向患者的电话/微信内容必须是可直接发送的纯文本：
		// 清洗 Markdown 符号、装饰性 emoji 和行首【关怀】等内部结构标签。
		// 原始内容仍保存在 raw_generation_payload 中，便于追溯。
		task.PhoneScript = sanitizeChannelContent(task.PhoneScript)
		task.WechatContent = sanitizeChannelContent(task.WechatContent)
		// 称呼由提示词要求模型直接产生，后端只校验不补写：
		// 有真实姓名时，电话话术和微信内容第一句必须以“姓名+您好”开头，缺失即判不合格并重试。
		if name := greetingCustomerName(customerName); name != "" {
			if !strings.HasPrefix(task.PhoneScript, name+"您好") && !strings.HasPrefix(task.PhoneScript, name+"你好") {
				return nil, fmt.Errorf("generated task %d phone_script missing patient greeting %q", index, name)
			}
			if !strings.HasPrefix(task.WechatContent, name+"您好") && !strings.HasPrefix(task.WechatContent, name+"你好") {
				return nil, fmt.Errorf("generated task %d wechat_content missing patient greeting %q", index, name)
			}
		}
		task.Script = task.PhoneScript
		task.QuestionFocus = strings.TrimSpace(task.QuestionFocus)
		task.EscalationHint = strings.TrimSpace(task.EscalationHint)
		task.RiskLevel = strings.ToLower(strings.TrimSpace(task.RiskLevel))
		task.RiskNotes = strings.TrimSpace(task.RiskNotes)
		task.ComplianceNotes = strings.TrimSpace(task.ComplianceNotes)
		switch strings.TrimSpace(task.Category) {
		case "", "care", "execution", "understanding", "milestone":
		default:
			return nil, fmt.Errorf("generated task %d category is invalid", index)
		}
		if strings.TrimSpace(task.Purpose) == "" || strings.TrimSpace(task.Evidence) == "" {
			return nil, fmt.Errorf("generated task %d purpose or evidence is empty", index)
		}
		if strings.TrimSpace(task.TimeBasis) == "" {
			return nil, fmt.Errorf("generated task %d time_basis is empty", index)
		}
		switch strings.TrimSpace(task.TimeBasis) {
		case "doctor_explicit", "objective_node", "hospital_default":
		default:
			return nil, fmt.Errorf("generated task %d time_basis is invalid", index)
		}
		if len([]rune(task.PhoneScript)) > 160 || len([]rune(task.WechatContent)) > 600 {
			return nil, fmt.Errorf("generated task %d channel content exceeds length limit", index)
		}
		if task.QuestionFocus == "" {
			return nil, fmt.Errorf("generated task %d question_focus is empty", index)
		}
		if len([]rune(task.QuestionFocus)) > 60 {
			return nil, fmt.Errorf("generated task %d question_focus exceeds 60 characters", index)
		}
		if task.EscalationHint == "" {
			return nil, fmt.Errorf("generated task %d escalation_hint is empty", index)
		}
		if len([]rune(task.EscalationHint)) > 80 {
			return nil, fmt.Errorf("generated task %d escalation_hint exceeds 80 characters", index)
		}
		switch task.RiskLevel {
		case "normal", "attention", "high":
		default:
			return nil, fmt.Errorf("generated task %d risk_level is invalid", index)
		}
		if task.RiskNotes == "" {
			return nil, fmt.Errorf("generated task %d risk_notes is empty", index)
		}
		if len([]rune(task.RiskNotes)) > 60 {
			return nil, fmt.Errorf("generated task %d risk_notes exceeds 60 characters", index)
		}
		if task.ComplianceNotes == "" {
			return nil, fmt.Errorf("generated task %d compliance_notes is empty", index)
		}
		if len([]rune(task.ComplianceNotes)) > 60 {
			return nil, fmt.Errorf("generated task %d compliance_notes exceeds 60 characters", index)
		}
		if task.RiskLevel == "high" && task.EscalationHint == "" {
			return nil, fmt.Errorf("generated task %d high risk requires escalation_hint", index)
		}
		if strings.TrimSpace(task.Title) == "" {
			return nil, fmt.Errorf("generated task %d title is empty", index)
		}
		if strings.TrimSpace(task.ContactTime) == "" {
			return nil, fmt.Errorf("generated task %d contact_time is empty", index)
		}
		if _, err := resolveContactTime(task.ContactTime, "2000-01-01T10:00:00+08:00"); err != nil {
			return nil, fmt.Errorf("generated task %d contact_time is invalid: %w", index, err)
		}
		if strings.TrimSpace(task.Script) == "" {
			return nil, fmt.Errorf("generated task %d script is empty", index)
		}
	}
	// 同一次输出中相同渠道和时间的事项合并为一次联系，保留全部事实依据。
	if len(payload.Tasks) == 2 {
		first, second := payload.Tasks[0], payload.Tasks[1]
		if first.ContactTime == second.ContactTime && first.ContactMethod == second.ContactMethod && first.Executor == second.Executor {
			first.Title = first.Title + "；" + second.Title
			first.Purpose = strings.Join(nonEmptyStrings(first.Purpose, second.Purpose), "；")
			first.Background = strings.Join(nonEmptyStrings(first.Background, second.Background), "\n")
			first.Evidence = strings.Join(nonEmptyStrings(first.Evidence, second.Evidence), "\n")
			first.PhoneScript = strings.Join(nonEmptyStrings(first.PhoneScript, second.PhoneScript), "\n")
			first.WechatContent = strings.Join(nonEmptyStrings(first.WechatContent, second.WechatContent), "\n\n")
			first.QuestionFocus = strings.Join(nonEmptyStrings(first.QuestionFocus, second.QuestionFocus), "；")
			first.EscalationHint = strings.Join(nonEmptyStrings(first.EscalationHint, second.EscalationHint), "；")
			first.RiskLevel = higherRiskLevel(first.RiskLevel, second.RiskLevel)
			first.RiskNotes = strings.Join(nonEmptyStrings(first.RiskNotes, second.RiskNotes), "；")
			first.ComplianceNotes = strings.Join(nonEmptyStrings(first.ComplianceNotes, second.ComplianceNotes), "；")
			first.Script = first.PhoneScript
			if len([]rune(first.PhoneScript)) > 160 || len([]rune(first.WechatContent)) > 600 {
				return nil, fmt.Errorf("merged task channel content exceeds length limit")
			}
			payload.Tasks = []generatedTask{first}
		}
	}
	return &payload, nil
}

// 面向患者的电话/微信内容清洗规则。
// 提示词已要求模型输出纯文本，这里是第二道防线：即使模型输出带符号，
// 入库前也保证客户侧拿不到 Markdown、emoji 或内部结构标签。
//
// 署名：Codex
// 时间：2026-12-11
var (
	markdownBoldRe          = regexp.MustCompile(`\*\*([^*\n]*)\*\*|__([^_\n]*)__`)
	markdownCodeRe          = regexp.MustCompile("`([^`\n]*)`")
	markdownLinkRe          = regexp.MustCompile(`\[([^\]\n]*)\]\([^)\n]*\)`)
	markdownHeadingRe       = regexp.MustCompile(`(?m)^[ \t]{0,3}#{1,6}[ \t]+`)
	markdownQuoteRe         = regexp.MustCompile(`(?m)^[ \t]{0,3}>[ \t]?`)
	markdownOrderedListRe   = regexp.MustCompile(`(?m)^[ \t]{0,3}([0-9]+)[.)][ \t]+`)
	markdownUnorderedListRe = regexp.MustCompile(`(?m)^[ \t]{0,3}[-*+][ \t]+`)
	// bracketLabelRe 匹配【关怀】【事项】【问题与帮助】这类内部结构标签（行首或句中）。
	bracketLabelRe = regexp.MustCompile(`【([^【】]{1,12})】`)
)

// channelLabelWhitelist 是模型历史输出中出现过的内部结构标签。
// 只有这些词出现在行首括号里才删除；药品名等句中括号（如【粉葛】）保持不变。
var channelLabelWhitelist = map[string]bool{
	"关怀": true, "事项": true, "问题与帮助": true, "帮助与问题": true,
	"问题及帮助": true, "明确问题及帮助": true, "术后关怀": true, "术前准备提醒": true,
	"术后小贴士": true, "手术时间": true, "主刀医生": true, "重要提示": true,
	"下一步行动": true, "复诊提醒": true, "术后注意事项": true, "术后预期": true,
	"术后复查": true, "温馨提示": true, "需要关注": true,
	"帮助": true, "问题": true, "提醒": true, "建议": true, "注意事项": true, "注意": true,
}

// sanitizeChannelContent 清洗 phone_script / wechat_content：
// 去掉 Markdown 符号和装饰性 emoji，并删除行首的内部结构标签。
func sanitizeChannelContent(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	s := content
	s = markdownBoldRe.ReplaceAllString(s, "$1$2")
	s = markdownCodeRe.ReplaceAllString(s, "$1")
	s = markdownLinkRe.ReplaceAllString(s, "$1")
	s = markdownHeadingRe.ReplaceAllString(s, "")
	s = markdownQuoteRe.ReplaceAllString(s, "")
	s = markdownOrderedListRe.ReplaceAllString(s, "$1. ")
	s = markdownUnorderedListRe.ReplaceAllString(s, "• ")
	lines := strings.Split(s, "\n")
	for index, line := range lines {
		lines[index] = stripLeadingLabel(stripInlineLabels(stripDecorativeSymbols(line)))
	}
	s = strings.Join(lines, "\n")
	s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	return strings.TrimSpace(s)
}

// stripInlineLabels 去掉句中与行首的【关怀】【事项】【问题与帮助】等内部结构标签。
// 只删已知的内部标签（白名单或含“关怀/事项/问题/帮助/提醒/注意…”等结构词），
// 药品名等普通括号（如【粉葛】）保持原样。
func stripInlineLabels(line string) string {
	return bracketLabelRe.ReplaceAllStringFunc(line, func(match string) string {
		inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(match, "【"), "】"))
		if isInternalChannelLabel(inner) {
			return ""
		}
		return match
	})
}

func isInternalChannelLabel(inner string) bool {
	if channelLabelWhitelist[inner] {
		return true
	}
	for _, keyword := range []string{"关怀", "事项", "问题", "帮助", "提醒", "注意", "提示", "建议", "说明", "目的", "背景", "复诊", "复查", "联系", "准备", "时间", "医生"} {
		if strings.Contains(inner, keyword) {
			return true
		}
	}
	return false
}

// stripLeadingLabel 去掉行首的【关怀】等内部结构标签；句中括号不受影响。
func stripLeadingLabel(line string) string {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "【") {
		return line
	}
	end := strings.Index(trimmed, "】")
	if end <= 0 {
		return line
	}
	inner := strings.TrimSpace(trimmed[len("【"):end])
	rest := trimmed[end+len("】"):]
	if channelLabelWhitelist[inner] {
		return rest
	}
	if strings.TrimSpace(rest) == "" && len([]rune(inner)) <= 12 {
		return ""
	}
	return line
}

// higherRiskLevel 返回两档风险中更高的一档（high > attention > normal）。
func higherRiskLevel(a, b string) string {
	rank := func(level string) int {
		switch strings.ToLower(strings.TrimSpace(level)) {
		case "high":
			return 3
		case "attention":
			return 2
		case "normal":
			return 1
		default:
			return 0
		}
	}
	if rank(a) >= rank(b) {
		return strings.ToLower(strings.TrimSpace(a))
	}
	return strings.ToLower(strings.TrimSpace(b))
}

// greetingCustomerName 返回可称呼的真实姓名；占位符/手机号返回空串。
func greetingCustomerName(name string) string {
	t := strings.TrimSpace(name)
	if t == "" || strings.HasPrefix(t, "[") || strings.Contains(t, "【") {
		return ""
	}
	for _, marker := range []string{"接待", "未命名", "匿名", "未知", "客户"} {
		if strings.Contains(t, marker) {
			return ""
		}
	}
	digits := 0
	for _, r := range t {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	if digits >= 7 && digits == len([]rune(t)) {
		return ""
	}
	return t
}

// stripDecorativeSymbols 去掉装饰性 emoji 和箭头等符号，保留中文与普通标点。
func stripDecorativeSymbols(s string) string {
	var builder strings.Builder
	builder.Grow(len(s))
	for _, r := range s {
		if (r >= 0x2190 && r <= 0x21FF) || (r >= 0x2600 && r <= 0x27BF) || (r >= 0x1F000 && r <= 0x1FAFF) || r == 0xFE0F {
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

func parseContactTime(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported time format %q", value)
}

// persistGeneratedTasks 将已解析的任务写入 recording_tasks。
//
// 只有 LLM 返回内容已经完成 JSON 和字段校验后，才会进入这个事务。
// 因此 LLM 调用失败、返回空内容或返回非法任务时，不会触碰已有任务。
// 当本次确实生成了至少一条任务时，事务内清理当前录音旧的未完成
// follow_up 任务、插入新任务，并清理旧 Worker 来源的未执行任务；任一删除
// 或插入操作失败都会回滚，避免旧任务被删掉但新任务只写入一部分。
// 当 payload.tasks 为空时，整个事务不删除任何历史任务，保证空结果不会让
// 老用户的任务列表突然变空。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) persistGeneratedTasks(ctx context.Context, req GenerateRequest, response *llmgateway.TextInferenceResponse, promptVersion string, tasks []generatedTask) error {
	if s.pool == nil {
		return fmt.Errorf("database pool is not configured")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin recording task transaction: %w", err)
	}
	defer tx.Rollback(ctx)
	// 按患者锁串行化不同录音的生成，防止并发请求绕过重复检查。
	var lockedCustomerID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM customers WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, req.TenantID, req.CustomerID).Scan(&lockedCustomerID); err != nil {
		return fmt.Errorf("lock followup patient: %w", err)
	}
	// 信号字典（平台内置 + 本机构）用于校验模型圈定的 signal_subset。
	validSignals := map[string]bool{}
	signalRows, err := tx.Query(ctx, `SELECT code FROM followup_dictionaries WHERE kind='risk_signal' AND active AND tenant_id IN (0, $1)`, req.TenantID)
	if err != nil {
		return fmt.Errorf("load signal dictionary: %w", err)
	}
	for signalRows.Next() {
		var code string
		if err := signalRows.Scan(&code); err != nil {
			signalRows.Close()
			return err
		}
		validSignals[code] = true
	}
	signalRows.Close()
	if err := signalRows.Err(); err != nil {
		return err
	}

	if len(tasks) > 0 {
		if err := deletePendingFollowupTasks(ctx, tx, req.TenantID, req.RecordingID); err != nil {
			return err
		}
	}

	// 随访任务的执行人来自“录音归属员工 → 执行员工”的长期映射。
	// 这里使用事务连接查询并写入，保证本次任务删除、执行人解析和新任务
	// 插入处于同一个数据库事务中。没有有效映射时返回 nil，任务仍然生成，
	// 只是 assigned_to 保持 NULL，交给后续手工分配。
	//
	// 署名：Codex
	// 时间：2026-09-11
	assigneeID, err := resolveFollowupTaskAssignee(ctx, tx, req.TenantID, req.EmployeeID)
	if err != nil {
		return err
	}
	var assignedTo any
	if assigneeID != nil {
		assignedTo = *assigneeID
	}
	var customerPhone string
	var patientAge *int
	var patientGender *string
	var anonymousPatient bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(phone, ''), age, gender, COALESCE(extra_data->>'anonymous','false')='true' OR trim(COALESCE(name,'')) IN ('','匿名患者','匿名客户','未命名患者','未命名客户','未知患者') FROM customers WHERE tenant_id=$1 AND id=$2`, req.TenantID, req.CustomerID).Scan(&customerPhone, &patientAge, &patientGender, &anonymousPatient); err != nil {
		return fmt.Errorf("load customer phone: %w", err)
	}
	// 客户档案性别可能是 male/female 等英文值：落库前统一成中文，界面/报告不再出现英文。
	if patientGender != nil {
		normalizedGender := normalizePatientGender(*patientGender)
		patientGender = &normalizedGender
	}

	for index, task := range tasks {
		dueAt, err := resolveContactTime(task.ContactTime, req.RecordedAt)
		if err != nil {
			return fmt.Errorf("parse generated task %d due_at: %w", index, err)
		}
		// 确定性归位：模型对跨年日期可能算错（12 月就诊说“1 月 22 日”却排到当年 1 月），
		// 若推算出的联系时间早于就诊时间，自动归入下一年。理解靠模型，计算靠代码兜底。
		if anchor, aerr := time.Parse(time.RFC3339, req.RecordedAt); aerr == nil && dueAt.Before(anchor) {
			dueAt = dueAt.AddDate(1, 0, 0)
		}
		// 确定性归位：提醒日必须贴着目标日。带复诊目标日的任务，若提醒日距目标日
		// 超过 10 天（模型把“确认类”与远期复查合并、误排次日），归位到目标日前 3 天。
		dueAt = normalizeDueAgainstTarget(dueAt, strings.TrimSpace(task.TargetDate), req.RecordedAt)
		rawTask, err := json.Marshal(task)
		if err != nil {
			return fmt.Errorf("marshal generated task %d payload: %w", index, err)
		}
		editableFieldsJSON, err := json.Marshal(normalizeEditableFields(task.EditableFields))
		if err != nil {
			return fmt.Errorf("marshal generated task %d editable_fields: %w", index, err)
		}
		purpose := strings.TrimSpace(task.Purpose)
		background := strings.TrimSpace(task.Background)
		// description 只存纯目的（一句话），背景单独放 background，避免列表/详情把背景当目的展示。
		description := purpose
		contactReason := purpose
		if contactReason == "" {
			contactReason = strings.TrimSpace(task.Title)
		}
		category := strings.TrimSpace(task.Category)
		if category == "" {
			category = "care"
		}
		if category == "sales" || category == "surgery_decision" {
			return fmt.Errorf("generated task %d contains prohibited category", index)
		}
		var duplicate bool
		rows, err := tx.Query(ctx, `SELECT title FROM recording_tasks WHERE tenant_id=$1 AND customer_id=$2 AND source_type IN ('follow_up','followup') AND status NOT IN ('cancelled','returned') AND COALESCE(task_category,'care')=$3 AND assigned_to IS NOT DISTINCT FROM $4::integer AND due_at BETWEEN $5::timestamptz - INTERVAL '7 days' AND $5::timestamptz + INTERVAL '7 days'`, req.TenantID, req.CustomerID, category, assignedTo, dueAt)
		if err != nil {
			return err
		}
		for rows.Next() {
			var title string
			if err := rows.Scan(&title); err != nil {
				rows.Close()
				return err
			}
			if followupSubjectKey(title) == followupSubjectKey(task.Title) {
				duplicate = true
			}
		}
		rowErr := rows.Err()
		rows.Close()
		if rowErr != nil {
			return rowErr
		}

		if duplicate {
			continue
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO recording_tasks (
				tenant_id, recording_id, customer_id, customer_name, customer_phone,
				title, description, script, status, priority, due_at,
				source_type, source_detail, contact_reason, encounter_id, target_date,
				purpose, background, evidence, contact_method, doctor_name,
				assigned_to, assigned_by,
				editable_fields, generation_source, generation_prompt_version,
				generation_model, raw_generation_payload, phone_script, wechat_content, task_category, patient_age, patient_gender, anonymous_patient, time_basis,
				question_focus, escalation_hint, risk_level, risk_notes, compliance_notes
			)
			VALUES (
				$1, $2, $3, $4,
				$5, NULLIF($6, ''), $7, NULLIF($8, ''), 'to_execute', 'medium', $9,
				'follow_up', 'followup.task-generation', NULLIF($10, ''), $11, NULLIF($34, ''),
				NULLIF($12, ''), NULLIF($13, ''), NULLIF($14, ''),
				NULLIF($15, ''), NULLIF($16, ''),
				$17::integer, CASE WHEN $17::integer IS NULL THEN NULL ELSE 'partnership' END,
				$18::jsonb, 'ai_generated', $19, NULLIF($20, ''), $21::jsonb, NULLIF($22, ''), NULLIF($23, ''), NULLIF($24, ''), $25, $26, $27, NULLIF($28, ''),
				NULLIF($29, ''), NULLIF($30, ''), NULLIF($31, ''), NULLIF($32, ''), NULLIF($33, '')
			)
		`,
			req.TenantID, req.RecordingID, req.CustomerID, req.CustomerName, customerPhone,
			strings.TrimSpace(task.Title), description, strings.TrimSpace(task.Script),
			dueAt, contactReason, req.EncounterID, purpose, background,
			strings.TrimSpace(task.Evidence), strings.TrimSpace(task.ContactMethod),
			strings.TrimSpace(req.DoctorName), assignedTo, editableFieldsJSON, promptVersion,
			response.ModelCode, rawTask, strings.TrimSpace(task.PhoneScript), strings.TrimSpace(task.WechatContent), category, patientAge, patientGender, anonymousPatient, strings.TrimSpace(task.TimeBasis),
			strings.TrimSpace(task.QuestionFocus), strings.TrimSpace(task.EscalationHint),
			strings.TrimSpace(task.RiskLevel), strings.TrimSpace(task.RiskNotes), strings.TrimSpace(task.ComplianceNotes), normalizeGeneratedTargetDate(strings.TrimSpace(task.TargetDate), req.RecordedAt),
		)
		intentCode := strings.TrimSpace(task.IntentCode)
		if !isKnownGeneratedIntent(intentCode) {
			intentCode = inferGeneratedIntent(strings.TrimSpace(task.Title), purpose)
		}
		subset := make([]string, 0, len(task.SignalSubset))
		seenSignal := map[string]bool{}
		for _, raw := range task.SignalSubset {
			code := strings.TrimSpace(raw)
			if code == "" || code == "none" || seenSignal[code] || !validSignals[code] {
				continue
			}
			seenSignal[code] = true
			subset = append(subset, code)
			if len(subset) >= 12 {
				break
			}
		}
		subsetJSON, _ := json.Marshal(subset)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE recording_tasks SET task_category=$1, intent_code=COALESCE(NULLIF(intent_code,''),$2), signal_subset=$6::jsonb WHERE tenant_id=$3 AND recording_id=$4 AND title=$5 AND id=(SELECT MAX(id) FROM recording_tasks WHERE tenant_id=$3 AND recording_id=$4 AND title=$5)`, category, intentCode, req.TenantID, req.RecordingID, strings.TrimSpace(task.Title), string(subsetJSON))
		}
		if err != nil {
			return fmt.Errorf("insert generated task %d: %w", index, err)
		}
	}
	if len(tasks) > 0 {
		// 定格就诊快照（就诊时间 = 录音时间兜底）并绑定归属医生（同租户按姓名唯一匹配）。
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks rt
			SET visit_at = COALESCE(rt.visit_at, r.recorded_at)
			FROM recordings r
			WHERE r.id = rt.recording_id AND r.tenant_id = rt.tenant_id
			  AND rt.tenant_id = $1 AND rt.recording_id = $2
			  AND rt.source_type IN ('follow_up', 'followup') AND rt.visit_at IS NULL
		`, req.TenantID, req.RecordingID); err != nil {
			return fmt.Errorf("set followup visit snapshot: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks rt
			SET doctor_employee_id = e.id
			FROM employees e
			WHERE e.tenant_id = rt.tenant_id AND e.name = rt.doctor_name AND e.deleted_at IS NULL
			  AND rt.tenant_id = $1 AND rt.recording_id = $2
			  AND rt.source_type IN ('follow_up', 'followup') AND rt.doctor_employee_id IS NULL
		`, req.TenantID, req.RecordingID); err != nil {
			return fmt.Errorf("bind followup doctor: %w", err)
		}
		if err := applyVisitSnapshotFromAnalysis(ctx, tx, req.TenantID, req.RecordingID); err != nil {
			return fmt.Errorf("apply visit snapshot: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			UPDATE recording_tasks rt
			SET medications = p.prescription, updated_at = NOW()
			FROM (
				SELECT DISTINCT ON (customer_id) customer_id, content_json::jsonb ->> 'prescription' AS prescription
				FROM emr_records
				WHERE tenant_id = $1 AND COALESCE(content_json::jsonb ->> 'prescription', '') <> ''
				ORDER BY customer_id, created_at DESC
			) p
			WHERE p.customer_id = rt.customer_id
			  AND rt.tenant_id = $1 AND rt.recording_id = $2
			  AND rt.source_type IN ('follow_up', 'followup')
			  AND COALESCE(rt.medications, '') = ''
		`, req.TenantID, req.RecordingID); err != nil {
			return fmt.Errorf("fill prescription snapshot: %w", err)
		}
		if err := deleteLegacyPendingWorkerTasks(ctx, tx, req.TenantID, req.RecordingID); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit recording task transaction: %w", err)
	}
	return nil
}

func followupSubjectKey(title string) string {
	v := strings.ToLower(strings.TrimSpace(title))
	for _, pair := range [][2]string{{"复查", "复诊"}, {"回访", "随访"}, {"用药问题", "用药困难"}, {"药物使用", "用药"}} {
		v = strings.ReplaceAll(v, pair[0], pair[1])
	}
	return regexp.MustCompile(`[[:punct:][:space:]]+`).ReplaceAllString(v, "")
}

// resolveFollowupTaskAssignee 根据租户和录音归属员工解析随访任务执行人。
//
// employee_partnerships 是随访中心与机构端共同复用的映射表：
// primary_employee_id 表示录音归属员工，partner_employee_id 表示实际执行员工。
// 查询同时校验租户、映射有效性和执行员工有效性，避免把其他租户或已停用员工
// 写入 recording_tasks.assigned_to。没有映射不是错误，返回 nil 让任务进入未分配状态。
//
// 署名：Codex
// 时间：2026-09-11
func resolveFollowupTaskAssignee(ctx context.Context, tx pgx.Tx, tenantID, ownerEmployeeID int64) (*int64, error) {
	var assigneeID int64
	err := tx.QueryRow(ctx, `
		SELECT ep.partner_employee_id
		FROM employee_partnerships ep
		JOIN employees e
		  ON e.id = ep.partner_employee_id
		 AND e.tenant_id = ep.tenant_id
		 AND lower(COALESCE(e.is_active::text, 'true')) IN ('1', 't', 'true', 'yes')
		 AND e.deleted_at IS NULL
		WHERE ep.tenant_id = $1
		  AND ep.primary_employee_id = $2
		  AND COALESCE(ep.is_active, true) = true
		ORDER BY COALESCE(ep.is_primary, false) DESC, ep.id DESC
		LIMIT 1
	`, tenantID, ownerEmployeeID).Scan(&assigneeID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("resolve followup task assignee: %w", err)
	}
	if assigneeID <= 0 {
		return nil, nil
	}
	return &assigneeID, nil
}

// deletePendingFollowupTasks 删除本次重新生成前、当前录音已有的未完成随访任务。
//
// 删除范围严格限制为：
//  1. 当前租户；
//  2. 当前录音；
//  3. source_type = 'follow_up'；
//  4. 状态不是 completed、cancelled 或 returned。
//
// completed、cancelled 和 returned 必须保留，因为它们代表已经完成、已经联系、
// 明确取消或明确退回的历史业务记录，不能被后续重新分析覆盖。status 为 NULL
// 的历史随访任务没有明确完成状态，按未完成处理，避免它们在任务列表中长期残留。
//
// 函数接收事务对象而不是连接池，确保删除和后续插入处于同一个事务。
//
// 署名：Codex
// 时间：2026-09-10
func deletePendingFollowupTasks(ctx context.Context, tx pgx.Tx, tenantID, recordingID int64) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM recording_tasks
		WHERE tenant_id = $1
		  AND recording_id = $2
		  AND source_type = 'follow_up'
		  AND (status IS NULL OR status NOT IN ('completed', 'cancelled', 'returned'))
	`, tenantID, recordingID)
	if err != nil {
		return fmt.Errorf("delete previous pending followup tasks: %w", err)
	}
	return nil
}

// deleteLegacyPendingWorkerTasks 只清理当前录音已经被新随访任务成功替代的
// Worker 旧任务。它不会做全库清理，也不会在 LLM 返回空数组时执行。
//
// 清理条件严格限定为：
//  1. 当前租户和当前录音；
//  2. source_type = 'ai'；
//  3. source_detail 属于已停用的 Worker 随访生成来源；
//  4. status 为 pending 或 assigned。
//
// completed、cancelled、returned 以及状态不明确的记录全部保留，保证任务历史
// 和人工处理痕迹可追溯。
//
// 署名：Codex
// 时间：2026-09-13
func deleteLegacyPendingWorkerTasks(ctx context.Context, tx pgx.Tx, tenantID, recordingID int64) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM recording_tasks
		WHERE tenant_id = $1
		  AND recording_id = $2
		  AND source_type = 'ai'
		  AND source_detail IN (
		    'doctor_patient_analysis_v1',
		    'doctor_segue_analysis',
		    'consultant_conversion_analysis_v1',
		    'therapist_reset_analysis'
		  )
		  AND (execution_status = 'to_execute' OR status IN ('pending', 'assigned'))
	`, tenantID, recordingID)
	if err != nil {
		return fmt.Errorf("delete replaced legacy worker followup tasks: %w", err)
	}
	return nil
}

func normalizeEditableFields(fields []string) []string {
	if len(fields) == 0 {
		return []string{"script", "due_at"}
	}
	result := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		switch strings.TrimSpace(field) {
		case "expression", "script":
			field = "script"
		case "contact_time", "due_at":
			field = "due_at"
		default:
			continue
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		result = append(result, field)
	}
	if len(result) == 0 {
		return []string{"script", "due_at"}
	}
	return result
}

func nonEmptyStrings(values ...string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			result = append(result, strings.TrimSpace(value))
		}
	}
	return result
}

// promptConfig 是运行时从提示词管理表读取的随访提示词。
//
// 全局记录提供完整默认提示词；租户配置只对非空字段做覆盖，保持系统
// 现有 recording_analysis_tenant_configs 的运行规则不变。
//
// 署名：Codex
// 时间：2026-09-10
type promptConfig struct {
	SystemPrompt       string
	UserPromptTemplate string
	Version            string
}

const followupPromptCode = "followup_task_generation"

const followupTimeBasisContract = `

【随访接口时间依据契约】
每条任务必须输出 time_basis，仅允许 doctor_explicit、objective_node、hospital_default。
doctor_explicit：医生明确指定的日期或相对时间；objective_node：明确复诊、检查或治疗节点；
hospital_default：仅用于需要尽快联系的任务，按医院默认规则安排。
医院默认规则：就诊后的下一个工作日上午10:00；contact_time 填写“医院默认”，由服务端计算。
未来事项任务（复诊/复查/手术等）必须按联系时刻规则输出具体日期，不得填写“医院默认”。
事项日期不得编造（“6月份”不能写成“6月19日复诊”）；相对日期以 recorded_at 为基准。
不得编造医生指定日期或医学依据；没有后续动作、疑问或困难时返回 {"tasks":[]}。
每条任务字段必须包含 title、contact_time、time_basis、purpose、background、phone_script、wechat_content、evidence、question_focus、escalation_hint、risk_level、risk_notes、compliance_notes、contact_method、executor、category、editable_fields。
`

// loadPrompt 从现有提示词管理表读取随访提示词。
//
// 读取顺序：
//  1. recording_analysis_prompts 中的全局激活记录；
//  2. 当前租户 recording_analysis_tenant_configs 中的激活覆盖；
//  3. 租户字段为空时保留全局字段。
//
// 这里不读取 data 目录下的文本文件。文本文件仅作为提示词迁移和人工备份。
//
// 署名：Codex
// 时间：2026-09-10
func (s *Service) loadPrompt(ctx context.Context, tenantID int64) (*promptConfig, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}

	var cfg promptConfig
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(system_prompt, ''), COALESCE(user_prompt_template, ''),
		       COALESCE(version, 'v1')
		FROM recording_analysis_prompts
		WHERE code = $1 AND is_active = true
		LIMIT 1
	`, followupPromptCode).Scan(&cfg.SystemPrompt, &cfg.UserPromptTemplate, &cfg.Version)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("followup prompt %q not found or inactive", followupPromptCode)
		}
		return nil, fmt.Errorf("load global followup prompt: %w", err)
	}
	var customSystemPrompt, customUserPromptTemplate, customOutputSchema, additionalInstructions *string
	err = s.pool.QueryRow(ctx, `
		SELECT custom_system_prompt, custom_user_prompt_template,
		       custom_output_schema, additional_instructions
		FROM recording_analysis_tenant_configs
		WHERE tenant_id = $1 AND prompt_code = $2 AND is_enabled = true
		ORDER BY priority DESC, id DESC
		LIMIT 1
	`, tenantID, followupPromptCode).Scan(
		&customSystemPrompt, &customUserPromptTemplate, &customOutputSchema, &additionalInstructions,
	)
	if err != nil && err != pgx.ErrNoRows {
		return nil, fmt.Errorf("load tenant followup prompt override: %w", err)
	}
	if err == nil {
		if customSystemPrompt != nil && strings.TrimSpace(*customSystemPrompt) != "" {
			cfg.SystemPrompt = strings.TrimSpace(*customSystemPrompt)
		}
		if customUserPromptTemplate != nil && strings.TrimSpace(*customUserPromptTemplate) != "" {
			cfg.UserPromptTemplate = strings.TrimSpace(*customUserPromptTemplate)
		}
		if additionalInstructions != nil && strings.TrimSpace(*additionalInstructions) != "" {
			cfg.SystemPrompt = strings.TrimSpace(cfg.SystemPrompt) + "\n\n" + strings.TrimSpace(*additionalInstructions)
		}
		// custom_output_schema 当前由提示词管理模块保存，但随访 API 的任务
		// 解析仍使用固定的 tasks JSON 结构，因此这里不把它当作执行参数。
		_ = customOutputSchema
	}
	if strings.TrimSpace(cfg.SystemPrompt) == "" || strings.TrimSpace(cfg.UserPromptTemplate) == "" {
		return nil, fmt.Errorf("followup prompt %q has empty system or user prompt", followupPromptCode)
	}
	return &cfg, nil
}

// renderUserPrompt 将请求字段填入数据库中的用户提示词模板。
//
// 署名：Codex
// 时间：2026-09-10
func renderUserPrompt(template string, req GenerateRequest, customerName, customerGender, customerAge string) string {
	values := map[string]string{
		"tenant_id":          fmt.Sprintf("%d", req.TenantID),
		"recording_id":       fmt.Sprintf("%d", req.RecordingID),
		"encounter_id":       fmt.Sprintf("%d", req.EncounterID),
		"employee_id":        fmt.Sprintf("%d", req.EmployeeID),
		"doctor_name":        req.DoctorName,
		"customer_id":        fmt.Sprintf("%d", req.CustomerID),
		"customer_name":      customerName,
		"customer_gender":    customerGender,
		"customer_age":       customerAge,
		"recorded_at":        req.RecordedAt,
		"cleaned_transcript": req.CleanedTranscript,
	}
	result := template
	for key, value := range values {
		result = strings.ReplaceAll(result, "{{"+key+"}}", value)
	}
	return strings.TrimSpace(result)
}

type modelConfig struct {
	FunctionType string
	Provider     string
	ModelCode    string
	Params       map[string]any
}

const followupModelFunctionType = "task_script_generation"

func (s *Service) loadModelConfig(ctx context.Context, tenantID int64) (*modelConfig, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	cfg := &modelConfig{}
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(function_type, ''), COALESCE(provider, ''),
		       COALESCE(model_code, ''), COALESCE(model_params, extra_params, '{}'::json)
		FROM llm_model_configs
		WHERE deleted_at IS NULL AND COALESCE(is_active, true) = true
		  AND function_type = $2
		  AND tenant_id IN ($1, 0)
		ORDER BY CASE WHEN tenant_id = $1 THEN 0 ELSE 1 END,
		         CASE WHEN COALESCE(is_default, false) THEN 0 ELSE 1 END,
		         updated_at DESC, id DESC
		LIMIT 1
		`, tenantID, followupModelFunctionType).Scan(&cfg.FunctionType, &cfg.Provider, &cfg.ModelCode, &raw)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("no active llm model config for tenant=%d function_type=%s", tenantID, followupModelFunctionType)
		}
		return nil, fmt.Errorf("query llm model config: %w", err)
	}
	if cfg.Provider == "" || cfg.ModelCode == "" {
		return nil, fmt.Errorf("followup model config is incomplete")
	}
	cfg.Params = map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cfg.Params); err != nil {
			return nil, fmt.Errorf("decode llm model params: %w", err)
		}
	}
	return cfg, nil
}

func (s *Service) callLLM(ctx context.Context, req GenerateRequest, systemPrompt, userPrompt string, cfg *modelConfig) (*llmgateway.TextInferenceResponse, error) {
	if s.llm == nil {
		return nil, fmt.Errorf("llm client is not configured")
	}
	request := llmgateway.TextInferenceRequest{
		TenantID:      req.TenantID,
		CallerService: "lingce-api",
		CallerModule:  "followup.task-generation",
		TraceID:       fmt.Sprintf("followup-recording-%d", req.RecordingID),
		FunctionType:  cfg.FunctionType,
		Provider:      cfg.Provider,
		ModelCode:     cfg.ModelCode,
		Billing: &llmgateway.BillingMetadata{
			BusinessDomain:     "followup",
			BusinessObjectType: "recording",
			BusinessObjectID:   req.RecordingID,
			BillingSubject:     "followup_task_generation",
			BillingScene:       "encounter",
			CostLayer:          "product",
			RecordingID:        req.RecordingID,
			CustomerID:         req.CustomerID,
		},
		Messages: []llmgateway.Message{
			{Role: "system", Content: systemPrompt},
			{Role: "user", Content: userPrompt},
		},
		Params: &llmgateway.Params{
			Temperature:    0,
			MaxTokens:      4000,
			TimeoutSeconds: 120,
			ResponseFormat: "json",
		},
	}
	if v, ok := cfg.Params["temperature"].(float64); ok {
		request.Params.Temperature = v
	}
	if v, ok := cfg.Params["max_tokens"].(float64); ok && v > 0 {
		request.Params.MaxTokens = int(v)
	}
	if v, ok := cfg.Params["timeout_seconds"].(float64); ok && v > 0 {
		request.Params.TimeoutSeconds = int(v)
	}
	if v, ok := cfg.Params["response_format"].(string); ok && v != "" {
		request.Params.ResponseFormat = v
	}
	return s.llm.TextInference(ctx, request)
}

func (s *Service) writeLLMLog(req GenerateRequest, systemPrompt, userPrompt string, cfg *modelConfig, response *llmgateway.TextInferenceResponse, callErr error) error {
	if s.debugLogPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.debugLogPath), 0o755); err != nil {
		return fmt.Errorf("create debug log dir: %w", err)
	}

	entry := map[string]any{
		"request":       req,
		"prompt_source": "recording_analysis_prompts",
		"prompt_code":   followupPromptCode,
		"system_prompt": systemPrompt,
		"user_prompt":   userPrompt,
		"logged_at":     time.Now().Format(time.RFC3339),
	}
	if response != nil {
		entry["llm_response"] = response
	}
	if cfg != nil {
		entry["model_config"] = cfg
	}
	if callErr != nil {
		entry["llm_error"] = callErr.Error()
	}
	payload, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal followup llm log: %w", err)
	}

	line := strings.TrimSpace(string(payload))
	record := fmt.Sprintf("[%s]\n%s\n\n", time.Now().Format(time.RFC3339), line)
	f, err := os.OpenFile(s.debugLogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open debug log file: %w", err)
	}
	defer f.Close()

	if _, err := f.WriteString(record); err != nil {
		return fmt.Errorf("write followup llm log: %w", err)
	}
	return nil
}

// applyVisitSnapshotFromAnalysis 把分析结果里的病历字段（诊断/治疗计划/医嘱/用药）写进任务快照，
// 供医生页「当时的情况」显示；没有 work_record 或字段缺失就留空，不编造。
func applyVisitSnapshotFromAnalysis(ctx context.Context, tx pgx.Tx, tenantID, recordingID int64) error {
	var raw []byte
	err := tx.QueryRow(ctx, `
		SELECT result_data::jsonb->'work_record'->'fields'
		FROM recording_analysis_results
		WHERE tenant_id = $1 AND recording_id = $2 AND prompt_code = 'doctor_patient_supporting_details_v1'
		  AND (result_data::jsonb ? 'work_record')
		ORDER BY id DESC LIMIT 1
	`, tenantID, recordingID).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	var fields []struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil
	}
	pick := func(keys ...string) string {
		for _, key := range keys {
			for _, field := range fields {
				if field.Key == key {
					if value := strings.TrimSpace(field.Value); value != "" {
						return value
					}
				}
			}
		}
		return ""
	}
	diagnosis := pick("diagnosis")
	treatment := pick("treatment_plan")
	orders := pick("medical_orders")
	meds := pick("medications", "prescription", "用药")
	if diagnosis == "" && treatment == "" && orders == "" && meds == "" {
		return nil
	}
	_, err = tx.Exec(ctx, `
		UPDATE recording_tasks SET
			diagnosis = COALESCE(NULLIF(diagnosis, ''), $3),
			treatment_summary = COALESCE(NULLIF(treatment_summary, ''), $4),
			doctor_orders = COALESCE(NULLIF(doctor_orders, ''), $5),
			medications = COALESCE(NULLIF(medications, ''), $6),
			updated_at = NOW()
		WHERE tenant_id = $1 AND recording_id = $2 AND source_type IN ('follow_up', 'followup')
	`, tenantID, recordingID, diagnosis, treatment, orders, meds)
	return err
}
