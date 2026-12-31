package emrrealtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/encounter"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	pool *pgxpool.Pool
}

// ActiveRealtimeSession 是同医生门禁返回的当前进行中实时接诊摘要。
type ActiveRealtimeSession struct {
	EncounterID    int64
	ProviderID     int64
	RecordID       string
	PatientName    string
	StartedAt      time.Time
	LastActivityAt time.Time
}

// RealtimeSessionState 是单个实时接诊的生命周期快照，供 WS 入口和清理任务判断。
type RealtimeSessionState struct {
	EncounterID    int64
	TenantID       int64
	ProviderID     int64
	RecordID       string
	PatientName    string
	StartedAt      time.Time
	LastActivityAt time.Time
	EndedAt        *time.Time
	Status         string
}

func (s *RealtimeSessionState) Active() bool {
	if s == nil || s.EndedAt != nil {
		return false
	}
	switch s.Status {
	case "completed", "cancelled", "closed", "archived", "interrupted":
		return false
	default:
		return true
	}
}

// ClosedRealtimeSession 记录一次状态收敛的结果；nil 表示该接诊已不是进行中。
type ClosedRealtimeSession struct {
	EncounterID int64
	TenantID    int64
	ProviderID  int64
	RecordID    string
	PatientName string
	StartedAt   time.Time
	Status      string
	Reason      string
}

type realtimeRowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

const realtimeTerminalStatuses = "('completed','cancelled','closed','archived','interrupted')"

// FindActiveRealtimeSession 在当前租户/医生范围内查找仍然存活且未结束的实时接诊。
// 历史 ended_at IS NULL 但长期无活动的残留会自然落到存活窗口之外，不会在上线后
// 立刻把医生锁死；它们由后台清理任务收敛并写审计。
func (s *Store) FindActiveRealtimeSession(ctx context.Context, tenantID, providerID int64, maxStartedAt, minLastActivity time.Time) (*ActiveRealtimeSession, error) {
	return findActiveRealtimeSession(ctx, s.pool, tenantID, providerID, maxStartedAt, minLastActivity)
}

func findActiveRealtimeSession(ctx context.Context, db realtimeRowQuerier, tenantID, providerID int64, maxStartedAt, minLastActivity time.Time) (*ActiveRealtimeSession, error) {
	item := &ActiveRealtimeSession{}
	err := db.QueryRow(ctx, `
		SELECT e.id, COALESCE(e.provider_id, 0), COALESCE(e.patient_name, ''),
		       COALESCE(e.started_at, e.created_at),
		       COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at),
		       COALESCE(r.id::text, '')
		FROM encounters e
		LEFT JOIN emr_records r ON r.tenant_id=e.tenant_id AND r.encounter_id=e.id
		WHERE e.tenant_id=$1 AND e.provider_id=$2 AND e.source_type='realtime'
		  AND e.ended_at IS NULL
		  AND e.status NOT IN `+realtimeTerminalStatuses+`
		  AND COALESCE(e.started_at, e.created_at) > $3
		  AND COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at) > $4
		ORDER BY COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at) DESC, e.id DESC
		LIMIT 1
	`, tenantID, providerID, maxStartedAt, minLastActivity).Scan(
		&item.EncounterID, &item.ProviderID, &item.PatientName, &item.StartedAt, &item.LastActivityAt, &item.RecordID,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find active realtime session: %w", err)
	}
	return item, nil
}

func (s *Store) GetRealtimeSession(ctx context.Context, tenantID, encounterID int64) (*RealtimeSessionState, error) {
	item := &RealtimeSessionState{}
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.tenant_id, COALESCE(e.provider_id, 0), COALESCE(e.patient_name, ''),
		       COALESCE(e.started_at, e.created_at),
		       COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at),
		       e.ended_at, e.status, COALESCE(r.id::text, '')
		FROM encounters e
		LEFT JOIN emr_records r ON r.tenant_id=e.tenant_id AND r.encounter_id=e.id
		WHERE e.tenant_id=$1 AND e.id=$2 AND e.source_type='realtime'
	`, tenantID, encounterID).Scan(
		&item.EncounterID, &item.TenantID, &item.ProviderID, &item.PatientName,
		&item.StartedAt, &item.LastActivityAt, &item.EndedAt, &item.Status, &item.RecordID,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load realtime session: %w", err)
	}
	return item, nil
}

// TouchRealtimeSessionActivity 节流刷新最近活动时间。音频、WS 心跳/心跳应答、
// 转写纠错都会调用；数据库写入由 touchAfter 控制，避免每个音频帧都打一次库。
func (s *Store) TouchRealtimeSessionActivity(ctx context.Context, tenantID, encounterID int64, kind string, touchAfter time.Time) error {
	kind = strings.TrimSpace(kind)
	if len(kind) > 32 {
		kind = kind[:32]
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE encounters
		SET realtime_last_activity_at=NOW(), realtime_last_activity_kind=$3
		WHERE tenant_id=$1 AND id=$2 AND source_type='realtime'
		  AND ended_at IS NULL
		  AND status NOT IN `+realtimeTerminalStatuses+`
		  AND (realtime_last_activity_at IS NULL OR realtime_last_activity_at < $4)
	`, tenantID, encounterID, kind, touchAfter)
	if err != nil {
		return fmt.Errorf("touch realtime session activity: %w", err)
	}
	return nil
}

// ListStaleRealtimeSessions 返回已超过无活动阈值或最大时长、仍标记为进行中的
// 实时接诊，包括历史上没有 realtime_last_activity_at 的残留行。
func (s *Store) ListStaleRealtimeSessions(ctx context.Context, inactiveBefore, maxStartedBefore time.Time, limit int, tenantIDs ...int64) ([]*RealtimeSessionState, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	args := []any{inactiveBefore, maxStartedBefore, limit}
	tenantFilter := ""
	if len(tenantIDs) > 0 && tenantIDs[0] > 0 {
		args = append(args, tenantIDs[0])
		tenantFilter = " AND e.tenant_id=$4"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.tenant_id, COALESCE(e.provider_id, 0), COALESCE(e.patient_name, ''),
		       COALESCE(e.started_at, e.created_at),
		       COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at),
		       e.ended_at, e.status, COALESCE(r.id::text, '')
		FROM encounters e
		LEFT JOIN emr_records r ON r.tenant_id=e.tenant_id AND r.encounter_id=e.id
		WHERE e.source_type='realtime' AND e.ended_at IS NULL
		  AND e.status NOT IN `+realtimeTerminalStatuses+`
		  AND (
		    COALESCE(e.realtime_last_activity_at, e.started_at, e.created_at) < $1
		    OR COALESCE(e.started_at, e.created_at) < $2
		  )
		  `+tenantFilter+`
		ORDER BY COALESCE(e.started_at, e.created_at) ASC, e.id ASC
		LIMIT $3
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list stale realtime sessions: %w", err)
	}
	defer rows.Close()
	items := make([]*RealtimeSessionState, 0)
	for rows.Next() {
		item := &RealtimeSessionState{}
		if err := rows.Scan(
			&item.EncounterID, &item.TenantID, &item.ProviderID, &item.PatientName,
			&item.StartedAt, &item.LastActivityAt, &item.EndedAt, &item.Status, &item.RecordID,
		); err != nil {
			return nil, fmt.Errorf("scan stale realtime session: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale realtime sessions: %w", err)
	}
	return items, nil
}

// EnsureRealtimeSession 在同一个事务里完成“同医生进行中检查 + encounter 创建”。
// 事务级 advisory lock 按 tenant+provider 串行化并发创建；第二个请求即使同时到达，
// 也会在锁释放后看到第一条进行中接诊并返回它，而不是新建 encounter。
func (s *Store) EnsureRealtimeSession(ctx context.Context, req encounter.RealtimeRequest, maxStartedAt, minLastActivity time.Time) (int64, *ActiveRealtimeSession, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("begin realtime session claim: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("emr_realtime_session:%d:%d", req.TenantID, req.ProviderID)); err != nil {
		return 0, nil, fmt.Errorf("lock realtime session claim: %w", err)
	}
	// 同一 client_request_id 的重试必须先返回原会话，不能被自己的进行中会话拦截。
	var existingID int64
	err = tx.QueryRow(ctx, `
		SELECT id FROM encounters
		WHERE tenant_id=$1 AND source_type='realtime' AND source_id=$2
	`, req.TenantID, encounter.RealtimeSourceID(req.ClientRequestID)).Scan(&existingID)
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return 0, nil, fmt.Errorf("commit existing realtime session: %w", err)
		}
		return existingID, nil, nil
	}
	if err != pgx.ErrNoRows {
		return 0, nil, fmt.Errorf("load existing realtime session: %w", err)
	}
	active, err := findActiveRealtimeSession(ctx, tx, req.TenantID, req.ProviderID, maxStartedAt, minLastActivity)
	if err != nil {
		return 0, nil, err
	}
	if active != nil {
		return 0, active, nil
	}
	encounterID, err := encounter.NewStore(s.pool).EnsureRealtimeTx(ctx, tx, req)
	if err != nil {
		return 0, nil, err
	}
	startedAt := req.StartedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	if _, err := tx.Exec(ctx, `
		UPDATE encounters
		SET realtime_last_activity_at=$3, realtime_last_activity_kind='start', updated_at=NOW()
		WHERE tenant_id=$1 AND id=$2
	`, req.TenantID, encounterID, startedAt); err != nil {
		return 0, nil, fmt.Errorf("initialize realtime session activity: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, fmt.Errorf("commit realtime session claim: %w", err)
	}
	return encounterID, nil, nil
}

// CloseRealtimeSession 把进行中的实时接诊收敛到终态，并在中断时把可编辑病历
// 标为“需补全”（现有等价状态，不是失败）。门禁以 ended_at IS NULL 为准，这里
// 先释放锁，后续录音/转写保存即使耗时也不会让医生继续被锁。
func (s *Store) CloseRealtimeSession(ctx context.Context, tenantID, encounterID int64, status, reason string, actorID int64, actorType string) (*ClosedRealtimeSession, error) {
	if status != "completed" && status != "interrupted" {
		return nil, fmt.Errorf("invalid realtime session close status: %s", status)
	}
	reason = strings.TrimSpace(reason)
	if len(reason) > 32 {
		reason = reason[:32]
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin close realtime session: %w", err)
	}
	defer tx.Rollback(ctx)
	closed := &ClosedRealtimeSession{EncounterID: encounterID, TenantID: tenantID, Status: status, Reason: reason}
	err = tx.QueryRow(ctx, `
		UPDATE encounters
		SET ended_at=NOW(),
		    status=$3,
		    realtime_ended_reason=$4,
		    updated_at=NOW()
		WHERE tenant_id=$1 AND id=$2 AND source_type='realtime' AND ended_at IS NULL
		RETURNING COALESCE(provider_id, 0), COALESCE(patient_name, ''),
		          COALESCE(started_at, created_at)
	`, tenantID, encounterID, status, reason).Scan(&closed.ProviderID, &closed.PatientName, &closed.StartedAt)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("close realtime session: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(id::text, '') FROM emr_records
		WHERE tenant_id=$1 AND encounter_id=$2
	`, tenantID, encounterID).Scan(&closed.RecordID); err != nil && err != pgx.ErrNoRows {
		return nil, fmt.Errorf("load closed realtime record: %w", err)
	}
	if status == "interrupted" {
		if _, err := tx.Exec(ctx, `
			UPDATE emr_records
			SET status='需补全', updated_at=NOW()
			WHERE tenant_id=$1 AND encounter_id=$2 AND status IN ('草稿','需补全','退回')
		`, tenantID, encounterID); err != nil {
			return nil, fmt.Errorf("mark interrupted realtime record: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit close realtime session: %w", err)
	}
	s.writeRealtimeSessionAudit(ctx, closed, actorID, actorType)
	return closed, nil
}

func (s *Store) writeRealtimeSessionAudit(ctx context.Context, closed *ClosedRealtimeSession, actorID int64, actorType string) {
	actionCode := "emr.realtime.session.completed"
	actionName := "实时接诊结束"
	if closed.Status == "interrupted" {
		actionCode = "emr.realtime.session.interrupted"
		actionName = "实时接诊中断"
	}
	summary, err := json.Marshal(map[string]any{
		"encounter_id":         closed.EncounterID,
		"provider_id":          closed.ProviderID,
		"record_id":            closed.RecordID,
		"patient_name":         closed.PatientName,
		"started_at":           closed.StartedAt,
		"ended_at":             time.Now().UTC(),
		"end_reason":           closed.Reason,
		"status":               closed.Status,
		"actor_type":           actorType,
		"actor_id":             actorID,
		"record_status_after":  "需补全",
		"record_status_change": closed.Status == "interrupted",
	})
	if err != nil {
		slog.Error("marshal realtime session audit summary", "tenant_id", closed.TenantID, "encounter_id", closed.EncounterID, "error", err)
		return
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO system_action_logs (
			tenant_id, actor_id, actor_role_code, log_type, action_code, action_name,
			object_type, object_id, object_name, result, request_summary, created_at
		) VALUES (
			$1, NULLIF($2::bigint, 0), NULLIF($3::text, ''), 'emr_realtime_session',
			$4, $5, 'encounter', $6, $7, 'success', $8::jsonb, NOW()
		)
	`, closed.TenantID, actorID, actorType, actionCode, actionName,
		fmt.Sprintf("%d", closed.EncounterID), closed.PatientName, string(summary))
	if err != nil {
		// 审计失败不回滚业务状态，但必须留下服务端日志。
		slog.Error("write realtime session audit failed",
			"tenant_id", closed.TenantID, "encounter_id", closed.EncounterID,
			"status", closed.Status, "reason", closed.Reason, "error", err)
	}
}

type badgeSessionRow struct {
	ID          uuid.UUID
	TenantID    int64
	EmployeeID  int64
	DeviceNo    string
	OrderNo     string
	CustomerID  *int64
	StartedAt   time.Time
	StoppedAt   *time.Time
	RecordingID *int64
	EncounterID int64
	Transcript  string
	Status      string
	State       string
	RecordID    string
}

func (s *Store) CreateBadgeSession(ctx context.Context, tenantID, employeeID int64, deviceNo string, customerID *int64) (*badgeSessionRow, error) {
	row := &badgeSessionRow{}
	orderNo := "emr-badge:" + uuid.NewString()
	err := s.pool.QueryRow(ctx, `
		INSERT INTO emr_badge_sessions (tenant_id, employee_id, device_no, order_no, customer_id, state)
		VALUES ($1, $2, $3, $4, $5, 'recording')
		RETURNING id, tenant_id, employee_id, device_no, order_no, customer_id, started_at, stopped_at, recording_id
	`, tenantID, employeeID, strings.TrimSpace(deviceNo), orderNo, customerID).Scan(
		&row.ID, &row.TenantID, &row.EmployeeID, &row.DeviceNo, &row.OrderNo, &row.CustomerID,
		&row.StartedAt, &row.StoppedAt, &row.RecordingID,
	)
	if err != nil {
		return nil, fmt.Errorf("创建工牌接诊会话失败：%w", err)
	}
	return row, nil
}

func (s *Store) StopBadgeSession(ctx context.Context, tenantID, employeeID int64, sessionID uuid.UUID) error {
	result, err := s.pool.Exec(ctx, `
		UPDATE emr_badge_sessions
		SET stopped_at=COALESCE(stopped_at, NOW()), state=CASE WHEN recording_id IS NULL THEN 'waiting_upload' ELSE state END, updated_at=NOW()
		WHERE id=$1 AND tenant_id=$2 AND employee_id=$3
	`, sessionID, tenantID, employeeID)
	if err != nil {
		return fmt.Errorf("结束工牌接诊会话失败：%w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("工牌接诊会话不存在")
	}
	return nil
}

func (s *Store) CancelBadgeSession(ctx context.Context, tenantID, employeeID int64, sessionID uuid.UUID) error {
	result, err := s.pool.Exec(ctx, `
		DELETE FROM emr_badge_sessions
		WHERE id=$1 AND tenant_id=$2 AND employee_id=$3 AND recording_id IS NULL
	`, sessionID, tenantID, employeeID)
	if err != nil {
		return fmt.Errorf("取消工牌接诊会话失败：%w", err)
	}
	if result.RowsAffected() == 0 {
		return fmt.Errorf("工牌接诊会话无法取消")
	}
	return nil
}

func (s *Store) GetBadgeSession(ctx context.Context, tenantID, employeeID int64, sessionID uuid.UUID) (*badgeSessionRow, error) {
	row := &badgeSessionRow{}
	var recordingID, encounterID sql.NullInt64
	err := s.pool.QueryRow(ctx, `
		SELECT s.id, s.tenant_id, s.employee_id, s.device_no, s.order_no, s.customer_id,
		       s.started_at, s.stopped_at, COALESCE(s.recording_id, r.id, exact_event.recording_id),
		       COALESCE(r.encounter_id, exact_recording.encounter_id, 0), COALESCE(r.transcription_text, exact_recording.transcription_text, ''),
		       s.state,
		       CASE WHEN COALESCE(r.cleaned_transcription_status, exact_recording.cleaned_transcription_status)='completed' OR COALESCE(r.transcription_status, exact_recording.transcription_status)='completed' THEN 'completed'
		            ELSE COALESCE(r.transcription_status, exact_recording.transcription_status, '') END,
		       COALESCE(er.id::text, exact_record.id::text, '')
		FROM emr_badge_sessions s
		LEFT JOIN recordings r ON r.tenant_id=s.tenant_id AND r.id=s.recording_id
		LEFT JOIN emr_records er ON er.tenant_id=s.tenant_id AND er.encounter_id=r.encounter_id
		LEFT JOIN LATERAL (
			SELECT sbae.recording_id
			FROM smart_badge_audio_events sbae
			WHERE sbae.device_no=s.device_no
			  AND sbae.order_no=s.order_no
			  AND sbae.recording_id IS NOT NULL
			ORDER BY sbae.created_at DESC
			LIMIT 1
		) exact_event ON TRUE
		LEFT JOIN recordings exact_recording ON exact_recording.tenant_id=s.tenant_id AND exact_recording.id=exact_event.recording_id
		LEFT JOIN emr_records exact_record ON exact_record.tenant_id=s.tenant_id AND exact_record.encounter_id=exact_recording.encounter_id
		WHERE s.id=$1 AND s.tenant_id=$2 AND s.employee_id=$3
	`, sessionID, tenantID, employeeID).Scan(
		&row.ID, &row.TenantID, &row.EmployeeID, &row.DeviceNo, &row.OrderNo, &row.CustomerID,
		&row.StartedAt, &row.StoppedAt, &recordingID, &encounterID,
		&row.Transcript, &row.State, &row.Status, &row.RecordID,
	)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("工牌接诊会话不存在")
	}
	if err != nil {
		return nil, fmt.Errorf("读取工牌接诊会话失败：%w", err)
	}
	if recordingID.Valid {
		row.RecordingID = &recordingID.Int64
		if _, err := s.pool.Exec(ctx, `
			UPDATE emr_badge_sessions
			SET recording_id=$1, state='uploaded', updated_at=NOW()
			WHERE id=$2 AND tenant_id=$3 AND employee_id=$4 AND recording_id IS NULL
		`, recordingID.Int64, sessionID, tenantID, employeeID); err != nil {
			return nil, fmt.Errorf("回写工牌录音会话失败：%w", err)
		}
		if err := s.BindBadgeRecordingByOrderNo(ctx, tenantID, row.OrderNo, recordingID.Int64); err != nil {
			return nil, err
		}
	}
	if encounterID.Valid {
		row.EncounterID = encounterID.Int64
	}
	return row, nil
}

func (s *Store) BindBadgeRecording(ctx context.Context, tenantID, employeeID int64, deviceNo string, recordingID int64, recordedAt *time.Time) error {
	if recordingID <= 0 {
		return nil
	}
	// This legacy method is retained only for callers that already have no order
	// number. New badge sessions must use BindBadgeRecordingByOrderNo below.
	_, err := s.pool.Exec(ctx, `
		UPDATE emr_badge_sessions
		SET recording_id=$1, state='uploaded', updated_at=NOW()
		WHERE tenant_id=$2 AND employee_id=$3 AND device_no=$4
		  AND recording_id IS NULL AND stopped_at IS NOT NULL
		  AND ($5::timestamptz IS NULL OR started_at <= $5::timestamptz + INTERVAL '2 minutes')
		  AND id = (SELECT id FROM emr_badge_sessions WHERE tenant_id=$2 AND employee_id=$3 AND device_no=$4 AND recording_id IS NULL AND stopped_at IS NOT NULL ORDER BY stopped_at DESC, created_at DESC LIMIT 1)
	`, recordingID, tenantID, employeeID, strings.TrimSpace(deviceNo), recordedAt)
	if err != nil {
		return fmt.Errorf("关联工牌录音会话失败：%w", err)
	}
	return nil
}

func (s *Store) BindBadgeRecordingByOrderNo(ctx context.Context, tenantID int64, orderNo string, recordingID int64) error {
	orderNo = strings.TrimSpace(orderNo)
	if orderNo == "" || recordingID <= 0 {
		return nil
	}
	result, err := s.pool.Exec(ctx, `
		UPDATE emr_badge_sessions
		SET recording_id=$1, state='uploaded', updated_at=NOW()
		WHERE tenant_id=$2 AND order_no=$3 AND recording_id IS NULL
	`, recordingID, tenantID, orderNo)
	if err != nil {
		return fmt.Errorf("按工牌订单号关联录音失败：%w", err)
	}
	if result.RowsAffected() == 0 {
		return nil
	}
	return nil
}

func (s *Store) BindWorkerResult(ctx context.Context, tenantID, recordingID, encounterID int64, recordID string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE emr_badge_sessions
		SET recording_id=$1, state='uploaded', updated_at=NOW()
		WHERE tenant_id=$2 AND recording_id IS NULL
		  AND employee_id=(SELECT provider_id FROM encounters WHERE id=$3 AND tenant_id=$2)
		  AND id = (
			SELECT id FROM emr_badge_sessions
			WHERE tenant_id=$2 AND recording_id IS NULL
			  AND stopped_at IS NOT NULL
			  AND employee_id=(SELECT provider_id FROM encounters WHERE id=$3 AND tenant_id=$2)
			ORDER BY stopped_at DESC, created_at DESC LIMIT 1
		  )
	`, recordingID, tenantID, encounterID)
	if err != nil {
		return fmt.Errorf("绑定 Worker 录音结果失败：%w", err)
	}
	return nil
}

func (s *Store) GetTranscriptCorrectionModel(ctx context.Context, tenantID int64) (*modelSelection, error) {
	item := &modelSelection{}
	err := s.pool.QueryRow(ctx, `
		SELECT provider, model_code
		FROM llm_model_configs
		WHERE function_type='realtime_transcript_correction'
		  AND COALESCE(is_active, true)
		  AND deleted_at IS NULL
		  AND (tenant_id=$1 OR tenant_id=0 OR tenant_id IS NULL)
		ORDER BY CASE WHEN tenant_id=$1 THEN 0 ELSE 1 END,
		         COALESCE(is_default, false) DESC, id DESC
		LIMIT 1
	`, tenantID).Scan(&item.Provider, &item.ModelCode)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("实时转写纠错模型尚未配置")
	}
	if err != nil {
		return nil, fmt.Errorf("load realtime transcript correction model: %w", err)
	}
	if strings.TrimSpace(item.Provider) == "" || strings.TrimSpace(item.ModelCode) == "" {
		return nil, fmt.Errorf("实时转写纠错模型配置不完整")
	}
	return item, nil
}

func (s *Store) GetTranscriptCorrectionPrompt(ctx context.Context, tenantID int64) (*realtimePrompt, error) {
	item := &realtimePrompt{}
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(system_prompt, ''), COALESCE(user_prompt_template, '')
		FROM recording_analysis_prompts
		WHERE code='realtime_transcript_correction_v1' AND is_active=true
		LIMIT 1
	`).Scan(&item.SystemPrompt, &item.UserPrompt)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("实时转写纠错提示词尚未配置")
	}
	if err != nil {
		return nil, fmt.Errorf("load realtime transcript correction prompt: %w", err)
	}
	if strings.TrimSpace(item.SystemPrompt) == "" || strings.TrimSpace(item.UserPrompt) == "" {
		return nil, fmt.Errorf("实时转写纠错提示词配置不完整")
	}
	return item, nil
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// ValidateDoctor enforces the same employee-role boundary as the EMR
// generation endpoint. Administrators may manage records, but they cannot
// start a realtime consultation that generates a medical record.
func (s *Store) ValidateDoctor(ctx context.Context, tenantID, employeeID int64) error {
	var roleCode, departmentCode string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE((
		           SELECT lower(trim(er.role_code))
		           FROM institution_employee_roles er
		           WHERE er.tenant_id=e.tenant_id AND er.employee_id=e.id
		           ORDER BY er.updated_at DESC NULLS LAST, er.created_at DESC, er.id DESC
		           LIMIT 1
		       ), ''),
		       COALESCE(NULLIF(e.medical_department_code, ''), '')
		FROM employees e
		WHERE e.id=$1 AND e.tenant_id=$2 AND e.deleted_at IS NULL
	`, employeeID, tenantID).Scan(&roleCode, &departmentCode)
	if err == pgx.ErrNoRows {
		return fmt.Errorf("租户内不存在员工：employee_id=%d", employeeID)
	}
	if err != nil {
		return fmt.Errorf("查询租户员工失败：%w", err)
	}
	if !strings.EqualFold(roleCode, "doctor") {
		return fmt.Errorf("员工不是医生：employee_id=%d，role_code=%s", employeeID, roleCode)
	}
	if strings.TrimSpace(departmentCode) == "" {
		return fmt.Errorf("医生没有配置医疗科室：employee_id=%d", employeeID)
	}
	return nil
}

func (s *Store) DoctorContext(ctx context.Context, tenantID, employeeID int64) (string, string, error) {
	var name, department string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(NULLIF(e.full_name, ''), 'unknown'), NULLIF(e.name, ''), NULLIF(e.username, ''), ''), COALESCE(NULLIF(e.medical_department_code, ''), '')
		FROM employees e WHERE e.id=$1 AND e.tenant_id=$2 AND e.deleted_at IS NULL
	`, employeeID, tenantID).Scan(&name, &department)
	if err != nil {
		return "", "", fmt.Errorf("查询医生信息失败：%w", err)
	}
	return name, department, nil
}

func (s *Store) GetRecordByEncounter(ctx context.Context, tenantID, encounterID int64) (string, error) {
	var recordID string
	err := s.pool.QueryRow(ctx, `
		SELECT id FROM emr_records WHERE tenant_id=$1 AND encounter_id=$2
	`, tenantID, encounterID).Scan(&recordID)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load realtime emr record: %w", err)
	}
	return recordID, nil
}

func (s *Store) BindCustomer(ctx context.Context, tenantID, encounterID int64, recordID string, patient *patientInfo) error {
	if patient == nil || patient.ID <= 0 {
		return fmt.Errorf("customer not found")
	}
	snapshot, err := json.Marshal(patientSnapshot(patient))
	if err != nil {
		return fmt.Errorf("marshal customer snapshot: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin bind customer: %w", err)
	}
	defer tx.Rollback(ctx)
	var status string
	if err := tx.QueryRow(ctx, `
		SELECT status FROM emr_records
		WHERE tenant_id=$1 AND id=$2 AND encounter_id=$3
		FOR UPDATE
	`, tenantID, recordID, encounterID).Scan(&status); err != nil {
		if err == pgx.ErrNoRows {
			return fmt.Errorf("realtime record not found")
		}
		return fmt.Errorf("lock realtime record: %w", err)
	}
	if status == "已完成" || status == "待归档" || status == "已归档" || status == "已作废" {
		return fmt.Errorf("当前病历状态不能修改患者")
	}
	if err := encounter.BindPatientTx(ctx, tx, tenantID, encounterID, &patient.ID, patient.Name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE emr_records
		SET customer_id=$1, patient_snapshot_json=$2::jsonb, updated_at=NOW()
		WHERE tenant_id=$3 AND id=$4 AND encounter_id=$5
	`, patient.ID, string(snapshot), tenantID, recordID, encounterID); err != nil {
		return fmt.Errorf("bind emr patient: %w", err)
	}
	// The Worker may have created the recording and encounter before the
	// physician confirms the same Customer in the editor. Keep all three
	// records on the same Customer ID and refresh the recording snapshot.
	if _, err := tx.Exec(ctx, `
		UPDATE recordings
		SET customer_id=$1, patient_id=$1,
		    updated_at=NOW()
		WHERE tenant_id=$3 AND encounter_id=$4 AND deleted_at IS NULL
	`, patient.ID, tenantID, encounterID); err != nil {
		return fmt.Errorf("bind recording customer: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit bind customer: %w", err)
	}
	return nil
}

func (s *Store) GetPatient(ctx context.Context, tenantID, customerID int64) (*patientInfo, error) {
	item := &patientInfo{ID: customerID}
	err := s.pool.QueryRow(ctx, `
		SELECT id, patient_id, COALESCE(name, ''), phone, gender, age, COALESCE(extra_data, '{}'::jsonb)
		FROM customers
		WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL
	`, tenantID, customerID).Scan(&item.ID, &item.PatientID, &item.Name, &item.Phone, &item.Gender, &item.Age, &item.ExtraData)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("customer not found")
	}
	if err != nil {
		return nil, fmt.Errorf("load customer: %w", err)
	}
	return item, nil
}

// EnsureAnonymousCustomer 为无患者的实时接诊自动建一个匿名占位客户，
// 与工牌录音的占位客户完全一致（统一使用 customer_id，不涉及 patient_id）。
func (s *Store) EnsureAnonymousCustomer(ctx context.Context, tenantID, employeeID int64, recordedAt time.Time) (*patientInfo, error) {
	employeeName := ""
	_ = s.pool.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(full_name, ''), NULLIF(name, ''), '')
		FROM employees
		WHERE id = $1 AND tenant_id = $2 AND deleted_at IS NULL
	`, employeeID, tenantID).Scan(&employeeName)
	employeeName = strings.TrimSpace(employeeName)
	if employeeName == "" {
		employeeName = "员工"
	}

	// 占位名里的时间是给医生看的，统一用北京时间（UTC+8，中国无夏令时）。
	cst := time.FixedZone("CST", 8*3600)
	name := fmt.Sprintf("[%s %s接待的客户]", recordedAt.In(cst).Format("01-02 15:04"), employeeName)
	extraData, err := json.Marshal(map[string]any{
		"source_type": "recording_auto_archive",
		"anonymous":   true,
	})
	if err != nil {
		return nil, fmt.Errorf("encode anonymous customer extra data: %w", err)
	}
	notes := "录音自动建匿名档：信息待补"

	var id int64
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO customers (
			tenant_id, name, source, lifecycle_stage, status, momentum, notes, extra_data, created_by, created_at, updated_at
		)
		VALUES ($1, $2, 'doctor_recording', 'unknown', 'lead', 50, $3, $4::jsonb, $5, NOW(), NOW())
		RETURNING id
	`, tenantID, name, notes, string(extraData), employeeID).Scan(&id); err != nil {
		return nil, fmt.Errorf("create anonymous customer: %w", err)
	}

	return &patientInfo{
		ID:   id,
		Name: name,
		ExtraData: map[string]any{
			"source_type": "doctor_recording",
			"anonymous":   true,
		},
	}, nil
}

func (s *Store) GetPublishedTemplateVersion(ctx context.Context, tenantID int64, versionID, documentType, visitType string) (string, string, error) {
	args := []any{tenantID}
	where := `t.status='published' AND t.is_current=true AND t.tenant_id IN (0,$1)`
	if strings.TrimSpace(versionID) != "" {
		args = append(args, strings.TrimSpace(versionID))
		where += fmt.Sprintf(" AND t.id=$%d", len(args))
	}
	if strings.TrimSpace(documentType) != "" {
		args = append(args, strings.TrimSpace(documentType))
		where += fmt.Sprintf(" AND t.document_type=$%d", len(args))
	}
	if strings.TrimSpace(visitType) != "" {
		args = append(args, strings.TrimSpace(visitType))
		where += fmt.Sprintf(" AND t.visit_type IN ($%d, '通用')", len(args))
	}
	var id, selectedDocumentType string
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`
		SELECT t.id, t.document_type
		FROM emr_templates t
		WHERE %s
		ORDER BY CASE WHEN t.tenant_id=$1 THEN 0 ELSE 1 END
		LIMIT 1
	`, where), args...).Scan(&id, &selectedDocumentType)
	if err == pgx.ErrNoRows {
		return "", "", fmt.Errorf("没有可用的已发布病历模板")
	}
	if err != nil {
		return "", "", fmt.Errorf("load realtime template: %w", err)
	}
	return id, selectedDocumentType, nil
}

func (s *Store) GetRealtimeModel(ctx context.Context, tenantID int64) (*modelSelection, error) {
	item := &modelSelection{}
	err := s.pool.QueryRow(ctx, `
		SELECT provider, model_code
		FROM llm_model_configs
		WHERE function_type='realtime_transcription'
		  AND COALESCE(is_active, true)
		  AND deleted_at IS NULL
		  AND (tenant_id=$1 OR tenant_id=0 OR tenant_id IS NULL)
		ORDER BY CASE WHEN tenant_id=$1 THEN 0 ELSE 1 END,
		         COALESCE(is_default, false) DESC, id DESC
		LIMIT 1
	`, tenantID).Scan(&item.Provider, &item.ModelCode)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("实时转写模型尚未配置")
	}
	if err != nil {
		return nil, fmt.Errorf("load realtime model: %w", err)
	}
	if strings.TrimSpace(item.Provider) == "" || strings.TrimSpace(item.ModelCode) == "" {
		return nil, fmt.Errorf("实时转写模型配置不完整")
	}
	return item, nil
}

func patientSnapshot(patient *patientInfo) map[string]any {
	if patient == nil {
		return map[string]any{}
	}
	snapshot := map[string]any{
		"customer_id": patient.ID,
		"patient_id":  patient.PatientID,
		"name":        patient.Name,
		"phone":       patient.Phone,
		"gender":      patient.Gender,
		"age":         patient.Age,
	}
	for key, value := range patient.ExtraData {
		snapshot[key] = value
	}
	return snapshot
}

// GetEncounterIDByRecordingID 按录音取就诊 ID（入库响应可能不含刚补建的 encounter）。
func (s *Store) GetEncounterIDByRecordingID(ctx context.Context, tenantID, recordingID int64) (int64, error) {
	var encounterID *int64
	err := s.pool.QueryRow(ctx, `
		SELECT encounter_id FROM recordings WHERE tenant_id=$1 AND id=$2
	`, tenantID, recordingID).Scan(&encounterID)
	if err == nil && encounterID != nil && *encounterID > 0 {
		return *encounterID, nil
	}
	var id int64
	err = s.pool.QueryRow(ctx, `
		SELECT id FROM encounters WHERE tenant_id=$1 AND source_type='recording' AND source_id=$2
	`, tenantID, recordingID).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("load encounter for recording %d: %w", recordingID, err)
	}
	return id, nil
}
