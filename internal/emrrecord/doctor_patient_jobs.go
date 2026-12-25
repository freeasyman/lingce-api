package emrrecord

// 医生我与患者分析/沟通复盘（SEGUE）的触发、持久任务与运营重算入口。
//
// 触发点：EMR 草稿生成成功（Worker 的 /internal/emr/records/generate 或实时直连草稿）
// 之后 enqueue。任务由产品侧后台轮询执行 / 重试；同一录音只有一条任务记录，
// 重复触发不会重复调用模型或重复扣量（本模块本身从不扣量）。
//
// 运营重算：POST /api/v1/internal/emr/recordings/{id}/doctor-patient-analysis
// 使用 internal token；force=true 忽略历史完成态重新生成，sync=true 同步返回结果。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

const (
	doctorPatientJobPollInterval = 10 * time.Second
	doctorPatientJobRunTimeout   = 15 * time.Minute
	doctorPatientJobMaxAttempts  = 20
	doctorPatientJobStaleAfter   = 15 * time.Minute
)

type doctorPatientJob struct {
	TenantID     int64
	RecordingID  int64
	Force        bool
	AttemptCount int
}

type doctorPatientTriggerRequest struct {
	TenantID int64 `json:"tenant_id"`
	Force    bool  `json:"force"`
	Sync     bool  `json:"sync,omitempty"`
}

// enqueueDoctorPatientAnalysis 把一条录音放进产品侧分析任务表。
//
// 幂等：同一 (tenant_id, recording_id) 只有一条任务；pending/running 不重复入队；
// completed 在 force=false 时保持完成态；failed 允许由新的触发重新排队。
// 没有产品侧标记但字段完整的历史录音（Worker 旧管线已生成）直接跳过，避免
// 迁移后对历史数据重复调用模型。
func (h *InternalHandler) enqueueDoctorPatientAnalysis(ctx context.Context, tenantID, recordingID int64, force bool) (bool, error) {
	if h == nil || h.pool == nil {
		return false, fmt.Errorf("doctor patient analysis: database pool is not configured")
	}
	if tenantID <= 0 || recordingID <= 0 {
		return false, fmt.Errorf("doctor patient analysis: tenant_id 和 recording_id 必须为正数")
	}
	if !force {
		if eligible, err := h.doctorPatientPipelineEligible(ctx, tenantID, recordingID); err != nil {
			return false, err
		} else if !eligible {
			return false, nil
		}
		if complete, err := h.doctorPatientRecordingComplete(ctx, tenantID, recordingID); err != nil {
			return false, err
		} else if complete {
			return false, nil
		}
	}
	var updatedID int64
	err := h.pool.QueryRow(ctx, `
		INSERT INTO emr_doctor_patient_jobs (tenant_id, recording_id, status, force)
		VALUES ($1, $2, 'pending', $3)
		ON CONFLICT (tenant_id, recording_id) DO UPDATE SET
			status = 'pending',
			force = EXCLUDED.force,
			attempt_count = 0,
			started_at = NULL,
			completed_at = NULL,
			next_attempt_at = NOW(),
			last_error = NULL,
			updated_at = NOW()
		WHERE emr_doctor_patient_jobs.status = 'failed'
		   OR (EXCLUDED.force AND emr_doctor_patient_jobs.status <> 'running')
		   OR (NOT EXCLUDED.force AND emr_doctor_patient_jobs.status = 'completed')
		RETURNING recording_id
	`, tenantID, recordingID, force).Scan(&updatedID)
	if errors.Is(err, pgx.ErrNoRows) {
		// 已有 completed/pending/running 任务且本次不是强制重算：保持现状。
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("enqueue doctor patient job: %w", err)
	}
	return true, nil
}

func (h *InternalHandler) doctorPatientPipelineEligible(ctx context.Context, tenantID, recordingID int64) (bool, error) {
	var code string
	err := h.pool.QueryRow(ctx, `
		SELECT COALESCE(resolved_pipeline_code, '')
		FROM recordings
		WHERE id = $1 AND tenant_id = $2
	`, recordingID, tenantID).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	code = strings.TrimSpace(code)
	return code == "" || code == doctorPatientPipelineCode, nil
}

func (h *InternalHandler) doctorPatientRecordingComplete(ctx context.Context, tenantID, recordingID int64) (bool, error) {
	var raw []byte
	err := h.pool.QueryRow(ctx, `
		SELECT COALESCE(analysis_result, '{}'::json)
		FROM recordings
		WHERE id = $1 AND tenant_id = $2
	`, recordingID, tenantID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var analysis map[string]any
	if err := json.Unmarshal(raw, &analysis); err != nil {
		return false, nil
	}
	return doctorPatientResultComplete(analysis), nil
}

// enqueueDoctorPatientAnalysisDetached 供同步 HTTP 入口在响应前入队：
// 即使 Worker 的连接已断开/超时，任务也应留在数据库里等待产品侧重试。
func (h *InternalHandler) enqueueDoctorPatientAnalysisDetached(tenantID, recordingID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := h.enqueueDoctorPatientAnalysis(ctx, tenantID, recordingID, false); err != nil {
		slog.Warn("enqueue doctor patient analysis failed",
			"tenant_id", tenantID, "recording_id", recordingID, "error", err)
	}
}

// TriggerDoctorPatientAnalysis 是 internal-token 保护的运营重算/补齐入口。
func (h *InternalHandler) TriggerDoctorPatientAnalysis(w http.ResponseWriter, r *http.Request) {
	recordingID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("recording_id")), 10, 64)
	if err != nil || recordingID <= 0 {
		httputil.WriteBadRequest(w, "invalid recording_id")
		return
	}
	var payload doctorPatientTriggerRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			httputil.WriteBadRequest(w, "invalid request body")
			return
		}
	}
	if payload.TenantID <= 0 {
		httputil.WriteBadRequest(w, "tenant_id is required")
		return
	}
	if h == nil || h.pool == nil {
		httputil.WriteInternalError(w, "database pool is not configured")
		return
	}
	var exists int
	err = h.pool.QueryRow(r.Context(), `SELECT 1 FROM recordings WHERE id = $1 AND tenant_id = $2`, recordingID, payload.TenantID).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusNotFound, "RECORDING_NOT_FOUND", "录音不存在或租户不匹配", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if payload.Sync {
		outcome, runErr := h.RunDoctorPatientAnalysis(r.Context(), payload.TenantID, recordingID, payload.Force)
		if runErr != nil {
			var gateErr *doctorPatientGateError
			if errors.As(runErr, &gateErr) {
				h.writeQuotaExhausted(w, EmrWorkerRequest{TenantID: payload.TenantID, RecordingID: recordingID}, gateErr)
				return
			}
			if errors.Is(runErr, errDoctorPatientAnalysisInProgress) {
				httputil.WriteError(w, http.StatusConflict, "DOCTOR_PATIENT_ANALYSIS_IN_PROGRESS", "该录音的沟通分析正在进行中，请稍后重试", nil)
				return
			}
			httputil.WriteInternalError(w, runErr.Error())
			return
		}
		httputil.WriteSuccess(w, outcome)
		return
	}
	queued, err := h.enqueueDoctorPatientAnalysis(r.Context(), payload.TenantID, recordingID, payload.Force)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	status := "queued"
	if !queued {
		status = "already_queued_or_completed"
	}
	httputil.WriteSuccess(w, map[string]any{
		"recording_id": recordingID,
		"tenant_id":    payload.TenantID,
		"status":       status,
	})
}

// StartDoctorPatientAnalysisJobs 启动产品侧后台任务循环。
//
// 迁移未应用时只告警不阻塞主进程启动；任务表存在后会按 10 秒轮询执行 pending 任务。
func (h *InternalHandler) StartDoctorPatientAnalysisJobs(ctx context.Context) {
	if h == nil || h.pool == nil {
		return
	}
	var table *string
	if err := h.pool.QueryRow(ctx, `SELECT to_regclass('emr_doctor_patient_jobs')::text`).Scan(&table); err != nil || table == nil || strings.TrimSpace(*table) == "" {
		slog.Warn("doctor patient analysis jobs table is not migrated; background analysis disabled", "error", err)
		return
	}
	go func() {
		ticker := time.NewTicker(doctorPatientJobPollInterval)
		defer ticker.Stop()
		h.processDoctorPatientJobs(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.processDoctorPatientJobs(ctx)
			}
		}
	}()
	slog.Info("doctor patient analysis job loop started", "interval", doctorPatientJobPollInterval.String())
}

func (h *InternalHandler) processDoctorPatientJobs(ctx context.Context) {
	if h == nil || h.pool == nil {
		return
	}
	// 进程崩溃会留下 running 行；超过 15 分钟视为失效，回到 pending 等待重试。
	if _, err := h.pool.Exec(ctx, `
		UPDATE emr_doctor_patient_jobs
		SET status = 'pending', started_at = NULL, next_attempt_at = NOW(),
		    last_error = 'stale running job recovered', updated_at = NOW()
		WHERE status = 'running' AND started_at < NOW() - $1::interval
	`, fmt.Sprintf("%d seconds", int(doctorPatientJobStaleAfter.Seconds()))); err != nil {
		slog.Warn("recover stale doctor patient jobs failed", "error", err)
	}
	for i := 0; i < 2; i++ {
		job, ok, err := h.claimDoctorPatientJob(ctx)
		if err != nil {
			slog.Warn("claim doctor patient job failed", "error", err)
			return
		}
		if !ok {
			return
		}
		h.runDoctorPatientJob(ctx, job)
	}
}

func (h *InternalHandler) claimDoctorPatientJob(ctx context.Context) (*doctorPatientJob, bool, error) {
	job := &doctorPatientJob{}
	err := h.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT tenant_id, recording_id
			FROM emr_doctor_patient_jobs
			WHERE status = 'pending' AND next_attempt_at <= NOW()
			ORDER BY next_attempt_at, created_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE emr_doctor_patient_jobs AS job
		SET status = 'running',
		    attempt_count = job.attempt_count + 1,
		    started_at = NOW(),
		    updated_at = NOW()
		FROM next
		WHERE job.tenant_id = next.tenant_id AND job.recording_id = next.recording_id
		RETURNING job.tenant_id, job.recording_id, job.force, job.attempt_count
	`).Scan(&job.TenantID, &job.RecordingID, &job.Force, &job.AttemptCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return job, true, nil
}

func (h *InternalHandler) runDoctorPatientJob(ctx context.Context, job *doctorPatientJob) {
	if job == nil {
		return
	}
	jobCtx, cancel := context.WithTimeout(ctx, doctorPatientJobRunTimeout)
	defer cancel()
	outcome, err := h.RunDoctorPatientAnalysis(jobCtx, job.TenantID, job.RecordingID, job.Force)
	if err == nil {
		h.finishDoctorPatientJob(job, "completed", "")
		slog.Info("doctor patient analysis completed",
			"tenant_id", job.TenantID, "recording_id", job.RecordingID,
			"force", job.Force, "attempt", job.AttemptCount, "outcome", outcome)
		return
	}
	if errors.Is(err, errDoctorPatientAnalysisInProgress) {
		h.retryDoctorPatientJob(job, "another analysis is running", 1*time.Minute)
		return
	}
	if errors.Is(err, errDoctorPatientRecordingNotFound) {
		h.finishDoctorPatientJob(job, "failed", err.Error())
		slog.Warn("doctor patient analysis skipped: recording no longer exists",
			"tenant_id", job.TenantID, "recording_id", job.RecordingID)
		return
	}
	var gateErr *doctorPatientGateError
	if errors.As(err, &gateErr) {
		// 未开通/到期/额度不足是业务门禁，不是可重试故障；保留 failed，待新触发或运营 force 重算。
		h.finishDoctorPatientJob(job, "failed", err.Error())
		slog.Warn("doctor patient analysis blocked by gate",
			"tenant_id", job.TenantID, "recording_id", job.RecordingID, "error", err)
		return
	}
	if job.AttemptCount >= doctorPatientJobMaxAttempts {
		h.finishDoctorPatientJob(job, "failed", err.Error())
		slog.Error("doctor patient analysis failed permanently",
			"tenant_id", job.TenantID, "recording_id", job.RecordingID,
			"attempt", job.AttemptCount, "error", err)
		return
	}
	backoff := time.Duration(job.AttemptCount) * 5 * time.Minute
	if backoff > 30*time.Minute {
		backoff = 30 * time.Minute
	}
	h.retryDoctorPatientJob(job, err.Error(), backoff)
	slog.Warn("doctor patient analysis failed, scheduled retry",
		"tenant_id", job.TenantID, "recording_id", job.RecordingID,
		"attempt", job.AttemptCount, "backoff", backoff.String(), "error", err)
}

func (h *InternalHandler) finishDoctorPatientJob(job *doctorPatientJob, status, lastError string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := h.pool.Exec(ctx, `
		UPDATE emr_doctor_patient_jobs
		SET status = $3, last_error = NULLIF($4, ''), completed_at = NOW(), updated_at = NOW()
		WHERE tenant_id = $1 AND recording_id = $2
	`, job.TenantID, job.RecordingID, status, lastError)
	if err != nil {
		slog.Warn("finish doctor patient job failed", "tenant_id", job.TenantID, "recording_id", job.RecordingID, "error", err)
	}
}

func (h *InternalHandler) retryDoctorPatientJob(job *doctorPatientJob, lastError string, backoff time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := h.pool.Exec(ctx, `
		UPDATE emr_doctor_patient_jobs
		SET status = 'pending', last_error = NULLIF($3, ''), started_at = NULL,
		    next_attempt_at = NOW() + $4::interval, updated_at = NOW()
		WHERE tenant_id = $1 AND recording_id = $2
	`, job.TenantID, job.RecordingID, trimDoctorPatientError(lastError), fmt.Sprintf("%d seconds", int(backoff.Seconds())))
	if err != nil {
		slog.Warn("retry doctor patient job failed", "tenant_id", job.TenantID, "recording_id", job.RecordingID, "error", err)
	}
}

func trimDoctorPatientError(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 2000 {
		return value[:2000]
	}
	return value
}
