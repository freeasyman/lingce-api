package emrrealtime

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrinput"
	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrrecord"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/freeasyman/lingce-api/internal/encounter"
	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	ossutil "github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

var realtimeTranscriptProtectedTokenPattern = regexp.MustCompile(`\d+(?:[.．:：/／-]\d+)*|[零〇一二三四五六七八九十百千万两]+`)

const (
	// RealtimeSessionInactivityTimeout 是实时会话最近一次活动后的存活窗口。
	RealtimeSessionInactivityTimeout = 10 * time.Minute
	// RealtimeSessionMaxDuration 是实时会话的最大时长，超过后由 WS 处理或清理任务收尾。
	RealtimeSessionMaxDuration    = 4 * time.Hour
	realtimeSessionSweepInterval  = time.Minute
	realtimeActivityTouchInterval = 15 * time.Second
)

// ActiveSessionError 表示当前医生已有一场进行中的实时接诊，需要先结束或继续。
type ActiveSessionError struct {
	Session *ActiveRealtimeSession
}

func (e *ActiveSessionError) Error() string {
	if e == nil || e.Session == nil {
		return "当前有进行中的接诊，请先结束或继续该接诊"
	}
	name := strings.TrimSpace(e.Session.PatientName)
	if name == "" {
		return "当前有进行中的接诊，请先结束或继续该接诊"
	}
	return fmt.Sprintf("当前有进行中的接诊（%s），请先结束或继续该接诊", name)
}

type audioStorage interface {
	UploadBytes(ctx context.Context, objectKey string, data []byte, opts *ossutil.UploadOptions) (string, error)
	DeleteFile(ctx context.Context, objectKey string) error
}

type Service struct {
	store        *Store
	encounters   *encounter.Store
	records      *emrrecord.Service
	recordings   *recording.Service
	permissions  *emrpermission.Service
	gatewayURL   string
	gatewayKey   string
	llmClient    *llmgateway.Client
	ossClient    audioStorage
	sweeperOnce  sync.Once
	emrGenerator interface {
		GenerateDirect(context.Context, emrrecord.EmrWorkerRequest) (map[string]any, error)
	}
	incrementalGenerator interface {
		GenerateIncrementalDraft(context.Context, int64, int64, emrrecord.IncrementalDraftInput) (*emrrecord.IncrementalDraftResult, error)
	}
	followupAPIURL   string
	internalToken    string
	complianceAPIURL string
}

func NewService(pool *pgxpool.Pool, records *emrrecord.Service, recordings *recording.Service, permissions *emrpermission.Service, gatewayURL, gatewayKey string, llmClient *llmgateway.Client, ossClient audioStorage, generators ...interface {
	GenerateDirect(context.Context, emrrecord.EmrWorkerRequest) (map[string]any, error)
}) *Service {
	var generator interface {
		GenerateDirect(context.Context, emrrecord.EmrWorkerRequest) (map[string]any, error)
	}
	var incrementalGenerator interface {
		GenerateIncrementalDraft(context.Context, int64, int64, emrrecord.IncrementalDraftInput) (*emrrecord.IncrementalDraftResult, error)
	}
	if len(generators) > 0 {
		generator = generators[0]
		if candidate, ok := generators[0].(interface {
			GenerateIncrementalDraft(context.Context, int64, int64, emrrecord.IncrementalDraftInput) (*emrrecord.IncrementalDraftResult, error)
		}); ok {
			incrementalGenerator = candidate
		}
	}
	service := &Service{
		store: NewStore(pool), encounters: encounter.NewStore(pool), records: records, recordings: recordings, permissions: permissions,
		gatewayURL: strings.TrimRight(strings.TrimSpace(gatewayURL), "/"), gatewayKey: gatewayKey,
		llmClient: llmClient, ossClient: ossClient, emrGenerator: generator, incrementalGenerator: incrementalGenerator,
	}
	return service
}

// ConfigureFollowupDelivery must run during startup, before accepting requests.
func (s *Service) ConfigureFollowupDelivery(baseURL, token string) {
	s.followupAPIURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	s.internalToken = strings.TrimSpace(token)
	s.startFollowupRetryLoop()
}

// ConfigureComplianceDelivery configures the internal compliance submission
// used only by realtime recordings that intentionally skip Worker dispatch.
func (s *Service) ConfigureComplianceDelivery(baseURL, token string) {
	s.complianceAPIURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	s.internalToken = strings.TrimSpace(token)
}

func (s *Service) GenerateIncrementalDraft(ctx context.Context, tenantID, employeeID int64, input emrrecord.IncrementalDraftInput) (*emrrecord.IncrementalDraftResult, error) {
	if s.incrementalGenerator == nil {
		return nil, fmt.Errorf("实验病历生成器未配置")
	}
	return s.incrementalGenerator.GenerateIncrementalDraft(ctx, tenantID, employeeID, input)
}

func (s *Service) StartBadgeSession(ctx context.Context, tenantID, actorID int64, access *emrpermission.Access, req StartBadgeSessionRequest) (*BadgeSessionResponse, error) {
	if err := s.store.ValidateDoctor(ctx, tenantID, actorID); err != nil {
		return nil, err
	}
	deviceNo := strings.TrimSpace(req.DeviceNo)
	if deviceNo == "" {
		return nil, fmt.Errorf("智能工牌编号不能为空")
	}
	if req.CustomerID != nil {
		if _, err := s.store.GetPatient(ctx, tenantID, *req.CustomerID); err != nil {
			return nil, err
		}
	}
	row, err := s.store.CreateBadgeSession(ctx, tenantID, actorID, deviceNo, req.CustomerID)
	if err != nil {
		return nil, err
	}
	return badgeSessionResponse(row), nil
}

func (s *Service) BindBadgeRecordingByOrderNo(ctx context.Context, tenantID int64, orderNo string, recordingID int64) error {
	return s.store.BindBadgeRecordingByOrderNo(ctx, tenantID, orderNo, recordingID)
}

func (s *Service) BindBadgeRecording(ctx context.Context, tenantID, employeeID int64, deviceNo string, recordingID int64) error {
	return s.store.BindBadgeRecording(ctx, tenantID, employeeID, deviceNo, recordingID, nil)
}

// BindWorkerResult binds the authoritative Worker result to the workbench.
func (s *Service) BindWorkerResult(ctx context.Context, tenantID, recordingID, encounterID int64, recordID string) error {
	if recordingID <= 0 || encounterID <= 0 || strings.TrimSpace(recordID) == "" {
		return fmt.Errorf("Worker 返回的录音、接诊或病历标识无效")
	}
	return s.store.BindWorkerResult(ctx, tenantID, recordingID, encounterID, recordID)
}

func (s *Service) StopBadgeSession(ctx context.Context, tenantID, actorID int64, sessionID uuid.UUID) (*BadgeSessionResponse, error) {
	if err := s.store.StopBadgeSession(ctx, tenantID, actorID, sessionID); err != nil {
		return nil, err
	}
	return s.GetBadgeSession(ctx, tenantID, actorID, nil, sessionID)
}

func (s *Service) GetBadgeSession(ctx context.Context, tenantID, actorID int64, access *emrpermission.Access, sessionID uuid.UUID) (*BadgeSessionResponse, error) {
	row, err := s.store.GetBadgeSession(ctx, tenantID, actorID, sessionID)
	if err != nil {
		return nil, err
	}
	result := badgeSessionResponse(row)
	if row.RecordingID == nil {
		if row.State == "recording" {
			result.Status = "recording"
		} else {
			result.Status = "waiting_upload"
			result.Message = "工牌录音已停止，正在等待录音回传"
		}
		return result, nil
	}
	if row.EncounterID <= 0 {
		result.Status = "uploaded"
		result.Message = "录音已回传，正在等待接诊记录"
		return result, nil
	}
	if row.Status != "completed" || strings.TrimSpace(row.Transcript) == "" {
		result.Status = "transcribing"
		result.Message = "录音已回传，正在等待转写完成"
		return result, nil
	}
	if row.RecordID == "" {
		result.Status = "generating"
		result.Message = "转写已完成，正在生成病历"
		return result, nil
	}
	record, err := s.records.Get(ctx, tenantID, row.RecordID)
	if err != nil || record == nil || !generatedBadgeDraft(record, *row.RecordingID) {
		result.Status = "generating"
		result.Message = "正在生成病历"
		return result, nil
	}
	if access != nil {
		ok, err := s.permissions.CanAccessRecord(ctx, access, row.RecordID)
		if err != nil || !ok {
			return nil, fmt.Errorf("无权访问当前病历")
		}
	}
	if row.CustomerID != nil && (record.PatientID == nil || *record.PatientID != *row.CustomerID) {
		if _, err := s.BindCustomer(ctx, tenantID, row.EncounterID, row.RecordID, *row.CustomerID); err != nil {
			return nil, err
		}
	}
	result.Status = "generated"
	result.Message = "病历已生成"
	return result, nil
}

func badgeSessionResponse(row *badgeSessionRow) *BadgeSessionResponse {
	result := &BadgeSessionResponse{ID: row.ID, OrderNo: row.OrderNo, Status: row.State, DeviceNo: row.DeviceNo, CustomerID: row.CustomerID, StartedAt: row.StartedAt, StoppedAt: row.StoppedAt}
	if row.RecordingID != nil {
		result.RecordingID = *row.RecordingID
	}
	result.EncounterID = row.EncounterID
	result.RecordID = row.RecordID
	return result
}

func (s *Service) FinalizeRecording(ctx context.Context, tenantID, actorID, encounterID int64, recordID string, audio []byte, mimeType, fileName string, durationSeconds int, recordedAt time.Time, finalTranscript string, triggerSources ...string) (*FinalizeResponse, error) {
	triggerSource := "realtime_end"
	if len(triggerSources) > 0 && strings.TrimSpace(triggerSources[0]) != "" {
		triggerSource = strings.TrimSpace(triggerSources[0])
	}
	if s.recordings == nil {
		return nil, fmt.Errorf("录音服务未配置")
	}
	if encounterID <= 0 || strings.TrimSpace(recordID) == "" {
		return nil, fmt.Errorf("实时接诊标识无效")
	}
	if len(audio) == 0 {
		return nil, fmt.Errorf("没有收到录音内容")
	}
	if s.ossClient == nil {
		return nil, fmt.Errorf("录音存储未配置")
	}
	record, err := s.records.Get(ctx, tenantID, recordID)
	if err != nil || record == nil || record.EncounterID != encounterID {
		return nil, fmt.Errorf("实时病历与接诊不匹配")
	}
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "audio/webm"
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = fmt.Sprintf("realtime-%d.webm", encounterID)
	}
	if isRealtimePCM(mimeType, fileName) {
		audio = pcmToWAV(audio, 16000, 1, 16)
		mimeType = "audio/wav"
		fileName = strings.TrimSuffix(fileName, filepath.Ext(fileName)) + ".wav"
	}
	if durationSeconds <= 0 && !record.StartedAt.IsZero() {
		durationSeconds = int(time.Since(record.StartedAt).Seconds())
	}
	if durationSeconds < 0 {
		durationSeconds = 0
	}
	startAt := record.StartedAt
	if startAt.IsZero() {
		startAt = recordedAt
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))
	if ext == "" {
		switch strings.ToLower(strings.TrimSpace(mimeType)) {
		case "audio/ogg", "audio/opus":
			ext = ".ogg"
		case "audio/mp4", "audio/m4a":
			ext = ".m4a"
		default:
			ext = ".webm"
		}
	}
	ossKey := fmt.Sprintf("recordings/%d/realtime/%d%s", tenantID, encounterID, ext)
	fileURL, err := s.ossClient.UploadBytes(ctx, ossKey, audio, &ossutil.UploadOptions{
		ContentType: mimeType,
		Metadata: map[string]string{
			"source":       "emr-realtime",
			"encounter-id": fmt.Sprintf("%d", encounterID),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("上传实时录音失败: %w", err)
	}
	var customerID, patientID *int64
	// Record.PatientID maps to emr_records.customer_id in the current schema.
	// Prefer this durable identity; JSON snapshots may decode IDs as int64 or float64.
	if record.PatientID != nil && *record.PatientID > 0 {
		value := *record.PatientID
		customerID = &value
	}
	if value, ok := record.PatientSnapshot["customer_id"].(float64); ok && int64(value) > 0 {
		value := int64(value)
		customerID = &value
	}
	patientID = record.PatientID
	orderNo := fmt.Sprintf("realtime:%d", encounterID)
	result, created, err := s.recordings.IngestOwnedAudioAndEnqueue(ctx, recording.OwnedAudioIngestRequest{
		TenantID: tenantID, EmployeeID: actorID, EncounterID: &encounterID, CustomerID: customerID, PatientID: patientID,
		FileURL: fileURL, FileName: fileName, MIMEType: mimeType, DurationSeconds: durationSeconds, RecordedAt: &startAt,
		OrderNo: orderNo, OSSKey: ossKey, Source: "realtime", BusinessScope: "doctor", Scene: "consultation", TriggerSource: triggerSource, SkipWorkerEnqueue: true,
	})
	if err != nil {
		if result != nil && result.ID > 0 {
			return &FinalizeResponse{
				EncounterID: encounterID,
				RecordID:    recordID,
				RecordingID: result.ID,
				Queued:      false,
				QueueError:  err.Error(),
			}, nil
		}
		_ = s.ossClient.DeleteFile(ctx, ossKey)
		return nil, err
	}
	if err := s.persistRealtimeFollowup(ctx, tenantID, actorID, encounterID, result.ID, finalTranscript); err != nil {
		return &FinalizeResponse{EncounterID: encounterID, RecordID: recordID, RecordingID: result.ID, QueueError: "实时转写及随访投递任务保存失败: " + err.Error()}, nil
	}
	if err := s.submitRealtimeComplianceCheck(ctx, tenantID, actorID, encounterID, result.ID, record, startAt, finalTranscript); err != nil {
		// Compliance is auxiliary analysis. Never block recording or EMR
		// persistence when its endpoint is unavailable or rejects input.
		slog.Warn("realtime compliance submission failed", "tenant_id", tenantID, "recording_id", result.ID, "encounter_id", encounterID, "error", err)
	}
	if created && s.emrGenerator != nil && strings.TrimSpace(finalTranscript) != "" {
		_, genErr := s.emrGenerator.GenerateDirect(ctx, emrrecord.EmrWorkerRequest{
			TenantID: tenantID, RecordingID: result.ID, EncounterID: encounterID, EmployeeID: actorID,
			CustomerID: derefInt64(customerID), CustomerName: patientNameFromSnapshot(record.PatientSnapshot), BusinessScope: "doctor", RoleCode: "doctor",
			RecordedAt: startAt.Format(time.RFC3339), CleanedTranscript: finalTranscript, PatientSnapshot: record.PatientSnapshot,
		})
		if genErr != nil {
			_ = s.recordings.MarkRealtimeCompleted(ctx, result.ID, finalTranscript, false)
			return &FinalizeResponse{EncounterID: encounterID, RecordID: recordID, RecordingID: result.ID, QueueError: "实时病历生成失败: " + genErr.Error()}, nil
		}
		_ = s.recordings.MarkRealtimeCompleted(ctx, result.ID, finalTranscript, true)
	} else if created {
		_ = s.recordings.MarkRealtimeCompleted(ctx, result.ID, finalTranscript, false)
	}
	return &FinalizeResponse{EncounterID: encounterID, RecordID: recordID, RecordingID: result.ID, Queued: false}, nil
}

// FinishRealtimeSessionInput 是正常结束、断线收尾、失联清理共用的收尾输入。
type FinishRealtimeSessionInput struct {
	TenantID        int64
	ActorID         int64
	ActorType       string
	EncounterID     int64
	RecordID        string
	Audio           []byte
	MIMEType        string
	FileName        string
	DurationSeconds int
	RecordedAt      time.Time
	Transcript      string
	Status          string
	Reason          string
}

// FinishRealtimeSessionResult 返回状态收敛结果和录音保存结果。
type FinishRealtimeSessionResult struct {
	Closed       *ClosedRealtimeSession
	AlreadyEnded bool
	Finalize     *FinalizeResponse
	SaveError    string
}

// FinishRealtimeSession 是实时接诊的唯一收尾入口：
// 先收敛 encounter/门禁状态，再复用 FinalizeRecording 保存已有音频与转写。
// 断线、上游关闭、超过最大时长以及清理任务都走这里，避免复制保存逻辑。
func (s *Service) FinishRealtimeSession(ctx context.Context, input FinishRealtimeSessionInput) (*FinishRealtimeSessionResult, error) {
	if input.EncounterID <= 0 {
		return nil, fmt.Errorf("实时接诊标识无效")
	}
	if input.RecordedAt.IsZero() {
		input.RecordedAt = time.Now().UTC()
	}
	closed, err := s.store.CloseRealtimeSession(ctx, input.TenantID, input.EncounterID, input.Status, input.Reason, input.ActorID, input.ActorType)
	if err != nil {
		return nil, err
	}
	result := &FinishRealtimeSessionResult{Closed: closed, AlreadyEnded: closed == nil}
	// 异常中断且完全没有音频时没有可保存的录音；仍然保留上面已经完成的状态收敛。
	if input.Status != "completed" && len(input.Audio) == 0 {
		return result, nil
	}
	triggerSource := "realtime_interrupted"
	if input.Status == "completed" {
		triggerSource = "realtime_end"
	}
	finalized, finalizeErr := s.FinalizeRecording(
		ctx, input.TenantID, input.ActorID, input.EncounterID, input.RecordID,
		input.Audio, input.MIMEType, input.FileName, input.DurationSeconds, input.RecordedAt,
		input.Transcript, triggerSource,
	)
	result.Finalize = finalized
	if finalizeErr != nil {
		result.SaveError = finalizeErr.Error()
	}
	return result, nil
}

// ForceEndRealtimeSession 是管理员兜底的强制结束（带审计）。幂等：
// 已经结束的接诊返回 already_ended=true，不重复写状态。
type ForceEndRealtimeSessionResponse struct {
	EncounterID  int64  `json:"encounter_id"`
	RecordID     string `json:"record_id"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	AlreadyEnded bool   `json:"already_ended"`
}

func (s *Service) ForceEndRealtimeSession(ctx context.Context, tenantID, encounterID, actorID int64) (*ForceEndRealtimeSessionResponse, error) {
	session, err := s.store.GetRealtimeSession(ctx, tenantID, encounterID)
	if err != nil {
		return nil, err
	}
	if session == nil {
		return nil, fmt.Errorf("实时接诊不存在")
	}
	result, err := s.FinishRealtimeSession(ctx, FinishRealtimeSessionInput{
		TenantID: tenantID, ActorID: actorID, ActorType: "admin",
		EncounterID: encounterID, RecordID: session.RecordID,
		Status: "interrupted", Reason: "admin_force",
	})
	if err != nil {
		return nil, err
	}
	if result.Closed == nil {
		return &ForceEndRealtimeSessionResponse{
			EncounterID: session.EncounterID, RecordID: session.RecordID,
			Status: session.Status, Reason: "already_ended", AlreadyEnded: true,
		}, nil
	}
	liveRealtimeConnections.stopActive(encounterID, "admin_force")
	return &ForceEndRealtimeSessionResponse{
		EncounterID: result.Closed.EncounterID, RecordID: result.Closed.RecordID,
		Status: result.Closed.Status, Reason: result.Closed.Reason, AlreadyEnded: false,
	}, nil
}

// SweepStaleRealtimeSessions 收敛所有超过无活动阈值或最大时长仍标记为进行中的
// 实时接诊。历史上没有活动字段的残留（例如生产 #520/#521）会按 started_at 判定。
func (s *Service) SweepStaleRealtimeSessions(ctx context.Context) (int, error) {
	return s.sweepStaleRealtimeSessions(ctx, 0)
}

// sweepStaleRealtimeSessions 的 tenantID 仅用于测试隔离；正式清理传 0 表示全量。
func (s *Service) sweepStaleRealtimeSessions(ctx context.Context, tenantID int64) (int, error) {
	now := time.Now().UTC()
	var items []*RealtimeSessionState
	var err error
	if tenantID > 0 {
		items, err = s.store.ListStaleRealtimeSessions(
			ctx, now.Add(-RealtimeSessionInactivityTimeout), now.Add(-RealtimeSessionMaxDuration), 100, tenantID)
	} else {
		items, err = s.store.ListStaleRealtimeSessions(
			ctx, now.Add(-RealtimeSessionInactivityTimeout), now.Add(-RealtimeSessionMaxDuration), 100)
	}
	if err != nil {
		return 0, err
	}
	released := 0
	for _, item := range items {
		reason := "inactive"
		if !item.StartedAt.IsZero() && item.StartedAt.Before(now.Add(-RealtimeSessionMaxDuration)) {
			reason = "max_duration"
		}
		itemCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		result, finishErr := s.FinishRealtimeSession(itemCtx, FinishRealtimeSessionInput{
			TenantID: item.TenantID, ActorType: "system",
			EncounterID: item.EncounterID, RecordID: item.RecordID,
			Status: "interrupted", Reason: reason,
		})
		cancel()
		if finishErr != nil {
			slog.Error("release stale realtime session failed",
				"tenant_id", item.TenantID, "encounter_id", item.EncounterID, "error", finishErr)
			continue
		}
		if result != nil && result.Closed != nil {
			released++
			liveRealtimeConnections.stopActive(item.EncounterID, reason)
			slog.Info("released stale realtime session",
				"tenant_id", item.TenantID, "encounter_id", item.EncounterID,
				"provider_id", item.ProviderID, "reason", reason, "started_at", item.StartedAt)
		}
	}
	return released, nil
}

// StartRealtimeSessionSweeper 启动后台清理。首次清理同步执行，保证发布后
// 历史残留不会在第一个 tick 之前继续占用门禁；之后每分钟扫描一次。
func (s *Service) StartRealtimeSessionSweeper(ctx context.Context) {
	s.sweeperOnce.Do(func() {
		initialCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if count, err := s.SweepStaleRealtimeSessions(initialCtx); err != nil {
			slog.Error("initial realtime session sweep failed", "error", err)
		} else if count > 0 {
			slog.Info("initial realtime session sweep released stale sessions", "count", count)
		}
		cancel()
		go func() {
			ticker := time.NewTicker(realtimeSessionSweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if count, err := s.SweepStaleRealtimeSessions(ctx); err != nil {
						slog.Error("realtime session sweep failed", "error", err)
					} else if count > 0 {
						slog.Info("realtime session sweep released sessions", "count", count)
					}
				}
			}
		}()
	})
}

func derefInt64(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}

func patientNameFromSnapshot(snapshot map[string]any) string {
	if value, ok := snapshot["name"].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func isRealtimePCM(mimeType, fileName string) bool {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(fileName)))
	return mimeType == "audio/pcm" || mimeType == "audio/l16" || ext == ".pcm"
}

func pcmToWAV(pcm []byte, sampleRate, channels, bitsPerSample int) []byte {
	if len(pcm)%2 != 0 {
		pcm = pcm[:len(pcm)-1]
	}
	blockAlign := channels * bitsPerSample / 8
	byteRate := sampleRate * blockAlign
	dataSize := len(pcm)
	output := make([]byte, 44+dataSize)
	copy(output[0:4], []byte("RIFF"))
	binary.LittleEndian.PutUint32(output[4:8], uint32(36+dataSize))
	copy(output[8:12], []byte("WAVE"))
	copy(output[12:16], []byte("fmt "))
	binary.LittleEndian.PutUint32(output[16:20], 16)
	binary.LittleEndian.PutUint16(output[20:22], 1)
	binary.LittleEndian.PutUint16(output[22:24], uint16(channels))
	binary.LittleEndian.PutUint32(output[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(output[28:32], uint32(byteRate))
	binary.LittleEndian.PutUint16(output[32:34], uint16(blockAlign))
	binary.LittleEndian.PutUint16(output[34:36], uint16(bitsPerSample))
	copy(output[36:40], []byte("data"))
	binary.LittleEndian.PutUint32(output[40:44], uint32(dataSize))
	copy(output[44:], pcm)
	return output
}

func (s *Service) CorrectRealtimeTranscript(ctx context.Context, tenantID, encounterID int64, item realtimeASRResult, previous string) (*realtimeTranscriptCorrection, error) {
	original := strings.TrimSpace(item.Text)
	if original == "" {
		return nil, fmt.Errorf("实时转写纠错输入为空")
	}
	// 转写纠错调用是实时会话存活信号之一；即使纠错失败或模型未配置，也先刷新活动时间。
	if s.store != nil {
		_ = s.store.TouchRealtimeSessionActivity(ctx, tenantID, encounterID, "correction", time.Now().UTC().Add(-realtimeActivityTouchInterval))
	}
	if s.llmClient == nil {
		return nil, fmt.Errorf("实时转写纠错网关未配置")
	}
	model, err := s.store.GetTranscriptCorrectionModel(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	prompt, err := s.store.GetTranscriptCorrectionPrompt(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	userPrompt := strings.ReplaceAll(prompt.UserPrompt, "{{transcript}}", original)
	if previous = strings.TrimSpace(previous); previous != "" {
		if len([]rune(previous)) > 300 {
			previous = string([]rune(previous)[len([]rune(previous))-300:])
		}
		userPrompt += "\n\n上一句仅作断句参考，不得把其中内容添加到当前文字：\n" + previous
	}
	if !strings.Contains(userPrompt, original) {
		userPrompt += "\n\n原始 ASR 文字：\n" + original
	}
	traceID := uuid.NewString()
	resp, err := s.llmClient.TextInference(ctx, llmgateway.TextInferenceRequest{
		TenantID: tenantID, CallerService: "lingce-api", CallerModule: "emr.realtime_transcript_correction",
		TraceID: traceID, FunctionType: "realtime_transcript_correction", Provider: model.Provider, ModelCode: model.ModelCode,
		Billing:  &llmgateway.BillingMetadata{BusinessDomain: "emr", BusinessObjectType: "encounter", BusinessObjectID: encounterID, BillingSubject: "realtime_transcript_correction", BillingScene: "realtime", CostLayer: "product"},
		Messages: []llmgateway.Message{{Role: "system", Content: prompt.SystemPrompt}, {Role: "user", Content: userPrompt}},
		Params:   &llmgateway.Params{Temperature: 0, MaxTokens: 500, TimeoutSeconds: 15, ResponseFormat: "json"},
	})
	if err != nil {
		return nil, fmt.Errorf("调用实时转写纠错网关失败: %w", err)
	}
	corrected, err := parseTranscriptCorrectionJSON(resp.Content)
	if err != nil {
		return nil, err
	}
	if !preservesRealtimeTranscriptProtectedTokens(original, corrected) {
		return nil, fmt.Errorf("实时转写纠错结果修改了数字或中文数值")
	}
	return &realtimeTranscriptCorrection{
		Sequence: item.Sequence, OriginalText: original, CorrectedText: corrected,
		StartTime: item.StartTime, EndTime: item.EndTime,
	}, nil
}

func parseTranscriptCorrectionJSON(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimPrefix(raw, "```json")
	raw = strings.TrimPrefix(raw, "```")
	raw = strings.TrimSuffix(raw, "```")
	raw = strings.TrimSpace(raw)
	var result struct {
		CorrectedText string `json:"corrected_text"`
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return "", fmt.Errorf("实时转写纠错结果不是合法 JSON: %w", err)
	}
	corrected := strings.TrimSpace(result.CorrectedText)
	if corrected == "" {
		return "", fmt.Errorf("实时转写纠错结果为空")
	}
	return corrected, nil
}

func preservesRealtimeTranscriptProtectedTokens(original, corrected string) bool {
	originalTokens := realtimeTranscriptProtectedTokenPattern.FindAllString(original, -1)
	correctedTokens := realtimeTranscriptProtectedTokenPattern.FindAllString(corrected, -1)
	if len(originalTokens) != len(correctedTokens) {
		return false
	}
	for index, token := range originalTokens {
		if token != correctedTokens[index] {
			return false
		}
	}
	return true
}

func (s *Service) Start(ctx context.Context, tenantID, actorID int64, access *emrpermission.Access, req StartRequest) (*SessionResponse, error) {
	if err := s.store.ValidateDoctor(ctx, tenantID, actorID); err != nil {
		return nil, err
	}
	// 允许不绑定患者直接开始录音（极简录音：桌面端先录、回看时再关联患者）。
	// 仅在显式传了非法 customer_id 时报错。
	if req.CustomerID != nil && *req.CustomerID <= 0 {
		return nil, fmt.Errorf("customer_id 无效")
	}
	doctorName, departmentCode, err := s.store.DoctorContext(ctx, tenantID, actorID)
	if err != nil {
		return nil, err
	}
	req.ClientRequestID = strings.TrimSpace(req.ClientRequestID)
	if req.ClientRequestID == "" {
		return nil, fmt.Errorf("client_request_id is required")
	}
	if len(req.ClientRequestID) > 128 {
		return nil, fmt.Errorf("client_request_id is too long")
	}
	if req.VisitType == "" {
		req.VisitType = "初诊"
	}
	if req.DocumentType == "" {
		req.DocumentType = "门诊病历"
	}
	if req.DepartmentID != nil && !access.CanRecord(actorID, req.DepartmentID) {
		return nil, fmt.Errorf("emr record access denied")
	}

	encounterID, found, err := s.encounters.GetRealtimeByRequestID(ctx, tenantID, req.ClientRequestID)
	if err != nil {
		return nil, err
	}
	if found {
		if existing, loadErr := s.loadExistingSession(ctx, tenantID, encounterID, access); loadErr == nil {
			return existing, nil
		}
	}

	startedAt := time.Now().UTC()
	if !found {
		// 同一医生（tenant + provider）同一时间只允许一场进行中的实时接诊。
		// 存活窗口外的历史残留不在这里拦截，由清理任务收敛，避免上线即锁死。
		active, activeErr := s.store.FindActiveRealtimeSession(
			ctx, tenantID, actorID,
			startedAt.Add(-RealtimeSessionMaxDuration),
			startedAt.Add(-RealtimeSessionInactivityTimeout),
		)
		if activeErr != nil {
			return nil, activeErr
		}
		if active != nil {
			return nil, &ActiveSessionError{Session: active}
		}
	}

	var patient *patientInfo
	var patientErr error
	if req.CustomerID != nil && *req.CustomerID > 0 {
		patient, patientErr = s.store.GetPatient(ctx, tenantID, *req.CustomerID)
		if patientErr != nil {
			return nil, patientErr
		}
	} else {
		// 无患者：自动建匿名占位客户（与工牌一致，统一使用 customer_id）。
		patient, patientErr = s.store.EnsureAnonymousCustomer(ctx, tenantID, actorID, startedAt)
		if patientErr != nil {
			return nil, patientErr
		}
		req.CustomerID = &patient.ID
	}
	var templateVersionID, documentType string
	if strings.TrimSpace(req.TemplateVersionID) != "" {
		// 调用方显式指定模板（历史病案/指定版本）时沿用原逻辑。
		templateVersionID, documentType, err = s.store.GetPublishedTemplateVersion(ctx, tenantID, req.TemplateVersionID, req.DocumentType, req.VisitType)
		if err != nil {
			return nil, err
		}
	} else {
		// 未指定时按医生科室统一解析：租户 → 平台 → 标准门诊兜底。
		resolved, resolveErr := emrtemplate.ResolveCurrentTemplate(ctx, s.store.pool, tenantID, departmentCode, req.DocumentType, req.VisitType)
		if resolveErr != nil {
			return nil, resolveErr
		}
		templateVersionID = resolved.ID
		documentType = resolved.DocumentType
	}
	if !found {
		// 并发创建的最后防线：检查与 encounter 创建在同一事务 + advisory lock 中完成。
		var active *ActiveRealtimeSession
		encounterID, active, err = s.store.EnsureRealtimeSession(ctx, encounter.RealtimeRequest{
			TenantID: tenantID, ProviderID: actorID, DepartmentID: req.DepartmentID,
			ClientRequestID: req.ClientRequestID, PatientID: patientID(patient), PatientName: patientName(patient), StartedAt: startedAt,
		}, startedAt.Add(-RealtimeSessionMaxDuration), startedAt.Add(-RealtimeSessionInactivityTimeout))
		if err != nil {
			return nil, err
		}
		if active != nil {
			return nil, &ActiveSessionError{Session: active}
		}
	}
	departmentID := req.DepartmentID
	standardInput := emrinput.NewRealtimeInput(
		req.ClientRequestID,
		tenantID,
		&encounterID,
		nil,
		&emrinput.Patient{
			CustomerID: req.CustomerID,
			PatientID:  patientID(patient),
			Name:       patientName(patient),
			Phone:      patientPhone(patient),
			Gender:     patientGender(patient),
			Age:        patientAge(patient),
		},
		"",
		"",
		nil,
		req.ClientRequestID,
		req.ClientRequestID,
		map[string]any{"source_type": "realtime", "channel": "realtime", "visit_type": req.VisitType, "doctor_name": doctorName, "medical_department_code": departmentCode},
		startedAt,
	)
	result, err := s.records.Create(ctx, tenantID, actorID, emrrecord.CreateRequest{
		EncounterID:       encounterID,
		PatientID:         patientID(patient),
		PatientSnapshot:   patientSnapshot(patient),
		TemplateVersionID: templateVersionID,
		DocumentType:      documentType,
		VisitType:         req.VisitType,
		DepartmentID:      departmentID,
		DoctorID:          &actorID,
		StartedAt:         &startedAt,
		EncounterContext:  standardInput.EncounterContext(),
		SourceReferences:  standardInput.SourceReferences(),
		StandardInput:     standardInput.StandardInput(),
		Content:           map[string]any{},
	})
	if err != nil {
		if existingRecordID, lookupErr := s.store.GetRecordByEncounter(ctx, tenantID, encounterID); lookupErr == nil && existingRecordID != "" {
			return s.loadExistingSession(ctx, tenantID, encounterID, access)
		}
		return nil, err
	}
	return &SessionResponse{
		EncounterID: encounterID, RecordID: result.ID, TemplateVersionID: result.TemplateVersionID,
		PatientID: patientID(patient), PatientSnapshot: patientSnapshot(patient), StartedAt: startedAt,
	}, nil
}

func patientID(patient *patientInfo) *int64 {
	if patient == nil {
		return nil
	}
	// 内部患者主键统一为 customers.id；外部 HIS 患者号保留在 patientSnapshot.patient_id。
	return &patient.ID
}

func patientName(patient *patientInfo) string {
	if patient == nil {
		return ""
	}
	return patient.Name
}

func patientPhone(patient *patientInfo) *string {
	if patient == nil || patient.Phone == nil {
		return nil
	}
	value := strings.TrimSpace(*patient.Phone)
	if value == "" {
		return nil
	}
	return &value
}

func patientGender(patient *patientInfo) *string {
	if patient == nil || patient.Gender == nil {
		return nil
	}
	value := strings.TrimSpace(*patient.Gender)
	if value == "" {
		return nil
	}
	return &value
}

func patientAge(patient *patientInfo) *int {
	if patient == nil || patient.Age == nil || *patient.Age < 0 {
		return nil
	}
	value := *patient.Age
	return &value
}

func (s *Service) loadExistingSession(ctx context.Context, tenantID, encounterID int64, access *emrpermission.Access) (*SessionResponse, error) {
	recordID, err := s.store.GetRecordByEncounter(ctx, tenantID, encounterID)
	if err != nil {
		return nil, err
	}
	if recordID == "" {
		return nil, fmt.Errorf("实时接诊已创建但病历尚未建立，请稍后重试")
	}
	ok, err := s.permissions.CanAccessRecord(ctx, access, recordID)
	if err != nil || !ok {
		return nil, fmt.Errorf("emr record access denied")
	}
	record, err := s.records.Get(ctx, tenantID, recordID)
	if err != nil || record == nil {
		return nil, fmt.Errorf("实时病历不存在")
	}
	return &SessionResponse{
		EncounterID: encounterID, RecordID: record.ID, TemplateVersionID: record.TemplateVersionID,
		PatientID: record.PatientID, PatientSnapshot: record.PatientSnapshot, StartedAt: record.StartedAt,
	}, nil
}

func (s *Service) RecordForEncounter(ctx context.Context, tenantID, encounterID int64, access *emrpermission.Access) (string, error) {
	recordID, err := s.store.GetRecordByEncounter(ctx, tenantID, encounterID)
	if err != nil {
		return "", err
	}
	if recordID == "" {
		return "", fmt.Errorf("realtime record not found")
	}
	ok, err := s.permissions.CanAccessRecord(ctx, access, recordID)
	if err != nil || !ok {
		return "", fmt.Errorf("emr record access denied")
	}
	return recordID, nil
}

func (s *Service) BindCustomer(ctx context.Context, tenantID, encounterID int64, recordID string, customerID int64) (*SessionResponse, error) {
	patient, err := s.store.GetPatient(ctx, tenantID, customerID)
	if err != nil {
		return nil, err
	}
	if err := s.store.BindCustomer(ctx, tenantID, encounterID, recordID, patient); err != nil {
		return nil, err
	}
	return &SessionResponse{
		EncounterID:     encounterID,
		RecordID:        recordID,
		PatientID:       patient.PatientID,
		PatientSnapshot: patientSnapshot(patient),
	}, nil
}

func (s *Service) FinalizeBadge(ctx context.Context, tenantID, actorID int64, access *emrpermission.Access, req FinalizeBadgeRequest) (*FinalizeBadgeResponse, error) {
	if strings.TrimSpace(req.SessionID) != "" {
		sessionID, err := uuid.Parse(strings.TrimSpace(req.SessionID))
		if err != nil {
			return nil, fmt.Errorf("工牌接诊会话标识无效")
		}
		result, err := s.GetBadgeSession(ctx, tenantID, actorID, access, sessionID)
		if err != nil {
			return nil, err
		}
		return &FinalizeBadgeResponse{Status: result.Status, RecordingID: result.RecordingID, EncounterID: result.EncounterID, RecordID: result.RecordID, Message: result.Message}, nil
	}
	return &FinalizeBadgeResponse{Status: "pending", Message: "缺少工牌接诊会话"}, nil
}

func generatedBadgeDraft(record *emrrecord.Record, recordingID int64) bool {
	if record == nil || recordingID <= 0 {
		return false
	}
	requestID, _ := record.SourceReferences["llm_request_id"].(string)
	if strings.TrimSpace(requestID) == "" {
		return false
	}
	// JSON reads use float64; in-memory references can use integer types.
	return fmt.Sprint(record.SourceReferences["recording_id"]) == fmt.Sprint(recordingID)
}

func (s *Service) DialGateway(ctx context.Context, tenantID int64) (*websocket.Conn, string, error) {
	if strings.TrimSpace(s.gatewayURL) == "" || strings.TrimSpace(s.gatewayKey) == "" {
		return nil, "", fmt.Errorf("实时转写网关未配置")
	}
	model, err := s.store.GetRealtimeModel(ctx, tenantID)
	if err != nil {
		return nil, "", err
	}
	traceID := uuid.NewString()
	requestID := uuid.NewString()
	url := gatewayWebSocketURL(s.gatewayURL) + "/v1/inference/realtime"
	header := make(map[string][]string)
	header["Authorization"] = []string{"Bearer " + s.gatewayKey}
	conn, _, err := (&websocket.Dialer{}).DialContext(ctx, url, header)
	if err != nil {
		return nil, "", fmt.Errorf("连接实时转写网关失败: %w", err)
	}
	start := map[string]any{
		"type": "start",
		"request": map[string]any{
			"tenant_id": tenantID, "caller_service": "lingce-api", "caller_module": "emr_realtime",
			"trace_id": traceID, "function_type": "realtime_transcription", "provider": model.Provider,
			"model_code": model.ModelCode, "language": "zh",
		},
	}
	if err := conn.WriteJSON(start); err != nil {
		_ = conn.Close()
		return nil, "", fmt.Errorf("初始化实时转写会话失败: %w", err)
	}
	return conn, requestID, nil
}

func gatewayWebSocketURL(base string) string {
	if strings.HasPrefix(base, "https://") {
		return "wss://" + strings.TrimPrefix(base, "https://")
	}
	if strings.HasPrefix(base, "http://") {
		return "ws://" + strings.TrimPrefix(base, "http://")
	}
	return base
}
