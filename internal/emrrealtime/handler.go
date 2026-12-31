package emrrealtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrrecord"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type Handler struct {
	service         *Service
	permissions     *emrpermission.Service
	upgrader        websocket.Upgrader
	disconnectGrace time.Duration
}

const (
	realtimeMaxAudioBytes          = 150 * 1024 * 1024
	realtimeSessionEndedCode       = "REALTIME_SESSION_ENDED"
	realtimeDisconnectGraceDefault = 5 * time.Second
	realtimeHeartbeatInterval      = 20 * time.Second
)

func NewHandler(service *Service, permissions *emrpermission.Service) *Handler {
	return &Handler{
		service: service, permissions: permissions,
		upgrader:        websocket.Upgrader{ReadBufferSize: 16 * 1024, WriteBufferSize: 16 * 1024, CheckOrigin: allowedOrigin},
		disconnectGrace: realtimeDisconnectGraceDefault,
	}
}

// liveRealtimeRegistry 只做同一进程内的断线宽限和重连识别。真正的门禁状态
// 始终以数据库 ended_at 为准；这个注册表用于避免短时网络抖动把前端自动重连
// 误判为一次永久断线，同时防止“旧连接正在收尾、新连接又接入”的双写。
type liveRealtimeRegistry struct {
	mu      sync.Mutex
	entries map[int64]*liveRealtimeEntry
}

type liveRealtimeEntry struct {
	generation int
	finalizing bool
	changed    chan struct{}
	stops      map[int]func(reason string)
}

var liveRealtimeConnections = &liveRealtimeRegistry{entries: make(map[int64]*liveRealtimeEntry)}

func (r *liveRealtimeRegistry) attach(encounterID int64) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[encounterID]
	if entry == nil {
		entry = &liveRealtimeEntry{changed: make(chan struct{}), stops: make(map[int]func(string))}
		r.entries[encounterID] = entry
	}
	if entry.finalizing {
		return 0, false
	}
	entry.generation++
	close(entry.changed)
	entry.changed = make(chan struct{})
	return entry.generation, true
}

// waitOrFinalize 等待 disconnectGrace 允许前端自动重连；若期间有新连接接入，
// 当前连接放弃收尾（新连接继续使用同一会话）。到期后只有 generation 未变化
// 的旧连接才能进入收尾，并把 finalizing 置位拒绝后续接入。
func (r *liveRealtimeRegistry) waitOrFinalize(encounterID int64, generation int, grace time.Duration) bool {
	r.mu.Lock()
	entry := r.entries[encounterID]
	if entry == nil || entry.generation != generation {
		r.mu.Unlock()
		return false
	}
	changed := entry.changed
	r.mu.Unlock()
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-changed:
			return false
		case <-timer.C:
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry = r.entries[encounterID]
	if entry == nil || entry.generation != generation {
		return false
	}
	entry.finalizing = true
	return true
}

func (r *liveRealtimeRegistry) beginFinalize(encounterID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[encounterID]
	if entry == nil {
		entry = &liveRealtimeEntry{changed: make(chan struct{}), stops: make(map[int]func(string))}
		r.entries[encounterID] = entry
	}
	entry.finalizing = true
}

func (r *liveRealtimeRegistry) registerStop(encounterID int64, generation int, stop func(reason string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[encounterID]
	if entry == nil || entry.generation != generation || entry.stops == nil {
		return
	}
	entry.stops[generation] = stop
}

func (r *liveRealtimeRegistry) unregisterStop(encounterID int64, generation int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.entries[encounterID]; entry != nil && entry.stops != nil {
		delete(entry.stops, generation)
	}
}

// stopActive 是进程内兜底：失联清理和管理员强制结束时，通知仍在线的 WS 连接
// 立即退出并复用同一收尾入口保存已经收到的音频。跨实例时依赖数据库门禁兜底。
func (r *liveRealtimeRegistry) stopActive(encounterID int64, reason string) {
	r.mu.Lock()
	stops := make([]func(string), 0)
	if entry := r.entries[encounterID]; entry != nil {
		for _, stop := range entry.stops {
			stops = append(stops, stop)
		}
	}
	r.mu.Unlock()
	for _, stop := range stops {
		stop(reason)
	}
}

func (r *liveRealtimeRegistry) abortFinalize(encounterID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if entry := r.entries[encounterID]; entry != nil {
		entry.finalizing = false
	}
}

func (r *liveRealtimeRegistry) finish(encounterID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, encounterID)
}

type realtimeEndState struct {
	mu     sync.Mutex
	reason string
}

func (s *realtimeEndState) set(reason string) {
	if reason == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reason == "" {
		s.reason = reason
	}
}

func (s *realtimeEndState) get() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reason
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	router.Register(mux, []router.Route{
		{Method: "POST", Path: "/api/v1/emr/realtime/sessions", Handler: h.Start, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/realtime/{encounter_id}/force-end", Handler: h.ForceEnd, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/realtime/experimental/incremental-draft", Handler: h.ExperimentalIncrementalDraft, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PATCH", Path: "/api/v1/emr/realtime/{encounter_id}/customer", Handler: h.BindCustomer, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/realtime/badge/finalize", Handler: h.FinalizeBadge, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/realtime/badge/sessions", Handler: h.StartBadgeSession, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/realtime/badge/sessions/{session_id}/stop", Handler: h.StopBadgeSession, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/emr/realtime/badge/sessions/{session_id}", Handler: h.GetBadgeSession, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/emr/realtime/{encounter_id}", Handler: h.Proxy, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/emr/upload-consultations", Handler: h.UploadConsultation, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
	}, router.RouteDeps{JWTSecret: jwtSecret})
}

// ExperimentalIncrementalDraft is isolated from the production consultation
// route. It returns field-level draft updates and never replaces the full EMR
// record; the experiment page merges and auto-saves the returned patch.
func (h *Handler) ExperimentalIncrementalDraft(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if access == nil {
		http.Error(w, "无权使用实验病历功能", http.StatusForbidden)
		return
	}
	var req emrrecord.IncrementalDraftInput
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "请求内容无效", http.StatusBadRequest)
		return
	}
	if err := h.service.store.ValidateDoctor(r.Context(), tenantID, claims.UserID); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	result, err := h.service.GenerateIncrementalDraft(r.Context(), tenantID, claims.UserID, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) StartBadgeSession(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req StartBadgeSessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "请求内容无效", http.StatusBadRequest)
		return
	}
	result, err := h.service.StartBadgeSession(r.Context(), tenantID, claims.UserID, access, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) StopBadgeSession(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create"); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	sessionID, err := uuid.Parse(r.PathValue("session_id"))
	if err != nil {
		http.Error(w, "工牌接诊会话标识无效", http.StatusBadRequest)
		return
	}
	result, err := h.service.StopBadgeSession(r.Context(), tenantID, claims.UserID, sessionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) GetBadgeSession(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	sessionID, err := uuid.Parse(r.PathValue("session_id"))
	if err != nil {
		http.Error(w, "工牌接诊会话标识无效", http.StatusBadRequest)
		return
	}
	result, err := h.service.GetBadgeSession(r.Context(), tenantID, claims.UserID, access, sessionID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) FinalizeBadge(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req FinalizeBadgeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	result, err := h.service.FinalizeBadge(r.Context(), tenantID, claims.UserID, access, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) Start(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.create")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req StartRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.DepartmentID != nil && !access.CanRecord(claims.UserID, req.DepartmentID) {
		http.Error(w, "emr record access denied", http.StatusForbidden)
		return
	}
	result, err := h.service.Start(r.Context(), tenantID, claims.UserID, access, req)
	if err != nil {
		var activeErr *ActiveSessionError
		if errors.As(err, &activeErr) && activeErr.Session != nil {
			session := activeErr.Session
			httputil.WriteError(w, http.StatusConflict, "REALTIME_SESSION_ACTIVE", activeErr.Error(), map[string]any{
				"encounter_id": session.EncounterID,
				"record_id":    session.RecordID,
				"patient_name": session.PatientName,
				"started_at":   session.StartedAt,
			})
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

// ForceEnd 是管理员兜底：强制结束某医生进行中的实时接诊并释放门禁。
// 状态收敛与审计复用 Service.ForceEndRealtimeSession；重复调用幂等。
func (h *Handler) ForceEnd(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "未登录", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.edit")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if access == nil || (!access.Admin && !access.CanManagePermissions()) {
		http.Error(w, "仅管理员可以强制结束实时接诊", http.StatusForbidden)
		return
	}
	encounterID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("encounter_id")), 10, 64)
	if err != nil || encounterID <= 0 {
		http.Error(w, "invalid encounter_id", http.StatusBadRequest)
		return
	}
	result, err := h.service.ForceEndRealtimeSession(r.Context(), tenantID, encounterID, claims.UserID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) BindCustomer(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.edit")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	encounterID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("encounter_id")), 10, 64)
	if err != nil || encounterID <= 0 {
		http.Error(w, "invalid encounter_id", http.StatusBadRequest)
		return
	}
	recordID, err := h.service.RecordForEncounter(r.Context(), tenantID, encounterID, access)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req BindCustomerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CustomerID <= 0 {
		http.Error(w, "customer_id is required", http.StatusBadRequest)
		return
	}
	result, err := h.service.BindCustomer(r.Context(), tenantID, encounterID, recordID, req.CustomerID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"data": result})
}

func (h *Handler) Proxy(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	tenantID, err := tenancy.RequireTenantID(claims, r.URL.Query().Get("tenant_id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	access, err := h.permissions.Authorize(r.Context(), claims, tenantID, "record.edit")
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	encounterID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("encounter_id")), 10, 64)
	if err != nil || encounterID <= 0 {
		http.Error(w, "invalid encounter_id", http.StatusBadRequest)
		return
	}
	recordID, err := h.service.RecordForEncounter(r.Context(), tenantID, encounterID, access)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	// Existing consultation pages connect directly over WebSocket and do not
	// call POST /sessions. Enforce the same doctor-only generation boundary
	// here so that this entry point cannot bypass the rule.
	if err := h.service.store.ValidateDoctor(r.Context(), tenantID, claims.UserID); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	sessionState, err := h.service.store.GetRealtimeSession(r.Context(), tenantID, encounterID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if sessionState == nil {
		http.Error(w, "实时接诊不存在", http.StatusNotFound)
		return
	}
	client, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer client.Close()
	if !sessionState.Active() {
		writeProxyErrorCode(client, realtimeSessionEndedCode, "当前接诊已结束或已中断并保存，请刷新页面或到病历列表查看。")
		return
	}

	messageType, payload, err := client.ReadMessage()
	if err != nil || messageType != websocket.TextMessage {
		writeProxyError(client, "首条消息必须是 start")
		return
	}
	var start struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &start) != nil || start.Type != "start" {
		writeProxyError(client, "首条消息必须是 start")
		return
	}
	upstream, _, err := h.service.DialGateway(r.Context(), tenantID)
	if err != nil {
		writeProxyError(client, err.Error())
		return
	}
	defer upstream.Close()
	h.proxyWebSockets(client, upstream, tenantID, claims.UserID, encounterID, recordID, sessionState.StartedAt)
}

func (h *Handler) proxyWebSockets(client, upstream *websocket.Conn, tenantID, actorID, encounterID int64, recordID string, sessionStarted time.Time) {
	// 入口已检查过一次状态；这里在真正接入前再确认，避免“旧连接刚完成收尾、
	// 新连接拿着过期 active 结果接入”的极端竞态。
	if h.service != nil && h.service.store != nil {
		state, err := h.service.store.GetRealtimeSession(context.Background(), tenantID, encounterID)
		if err == nil && (state == nil || !state.Active()) {
			writeProxyErrorCode(client, realtimeSessionEndedCode, "当前接诊已结束或已中断并保存，请刷新页面或到病历列表查看。")
			return
		}
	}
	generation, attached := liveRealtimeConnections.attach(encounterID)
	if !attached {
		writeProxyErrorCode(client, realtimeSessionEndedCode, "当前接诊已结束或已中断并保存，请刷新页面或到病历列表查看。")
		return
	}
	var clientWriteMu sync.Mutex
	writeClient := func(messageType int, payload []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return client.WriteMessage(messageType, payload)
	}
	writeError := func(message string) {
		payload, _ := json.Marshal(map[string]any{"type": "error", "error": message})
		_ = writeClient(websocket.TextMessage, payload)
	}
	var upstreamWriteMu sync.Mutex
	writeUpstream := func(messageType int, payload []byte) error {
		upstreamWriteMu.Lock()
		defer upstreamWriteMu.Unlock()
		return upstream.WriteMessage(messageType, payload)
	}
	var transcriptMu sync.Mutex
	finalTranscript := make([]string, 0, 32)
	corrector := newRealtimeTranscriptCorrector(h.service, tenantID, encounterID, func(result realtimeTranscriptCorrection) {
		transcriptMu.Lock()
		finalTranscript = append(finalTranscript, result.CorrectedText)
		transcriptMu.Unlock()
		_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{
			"type":           "transcript_correction",
			"sequence":       result.Sequence,
			"original_text":  result.OriginalText,
			"corrected_text": result.CorrectedText,
			"start_time":     result.StartTime,
			"end_time":       result.EndTime,
			"status":         "completed",
		}))
	}, func(item realtimeASRResult, err error) {
		transcriptMu.Lock()
		finalTranscript = append(finalTranscript, item.Text)
		transcriptMu.Unlock()
		_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{
			"type":          "transcript_correction",
			"sequence":      item.Sequence,
			"original_text": item.Text,
			"status":        "failed",
			"error":         err.Error(),
		}))
	})
	done := make(chan struct{})
	upstreamDone := make(chan struct{})
	var stopOnce sync.Once
	var audio bytes.Buffer
	var endState realtimeEndState
	stop := func() { stopOnce.Do(func() { close(done); _ = client.Close(); _ = upstream.Close() }) }
	liveRealtimeConnections.registerStop(encounterID, generation, func(reason string) {
		if reason != "" {
			endState.set(reason)
		}
		stop()
	})
	defer liveRealtimeConnections.unregisterStop(encounterID, generation)
	var ending atomic.Bool
	heartbeatStop := make(chan struct{})
	var heartbeatStopOnce sync.Once
	stopHeartbeat := func() { heartbeatStopOnce.Do(func() { close(heartbeatStop) }) }

	// 连接存活信号：音频、转写纠错、服务端 ping 的 pong 任一都会刷新活动时间。
	// 心跳同时让网关保持读活跃，避免医生暂停麦克风超过 30 秒被网关读超时断开。
	var activityMu sync.Mutex
	var lastActivityTouch time.Time
	touchActivity := func(kind string) {
		activityMu.Lock()
		if !lastActivityTouch.IsZero() && time.Since(lastActivityTouch) < realtimeActivityTouchInterval {
			activityMu.Unlock()
			return
		}
		lastActivityTouch = time.Now()
		activityMu.Unlock()
		if h.service == nil || h.service.store == nil {
			return
		}
		_ = h.service.store.TouchRealtimeSessionActivity(context.Background(), tenantID, encounterID, kind, time.Now().UTC().Add(-realtimeActivityTouchInterval))
	}
	client.SetPongHandler(func(string) error {
		if !ending.Load() {
			touchActivity("heartbeat")
		}
		return nil
	})
	go func() {
		ticker := time.NewTicker(realtimeHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-heartbeatStop:
				return
			case <-ticker.C:
				if ending.Load() {
					return
				}
				if !sessionStarted.IsZero() && time.Since(sessionStarted) >= RealtimeSessionMaxDuration {
					endState.set("max_duration")
					stop()
					return
				}
				if err := client.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
					endState.set("client_disconnect")
					stop()
					return
				}
				if err := writeUpstream(websocket.BinaryMessage, nil); err != nil {
					endState.set("upstream_closed")
					stop()
					return
				}
			}
		}
	}()

	go func() {
		defer close(upstreamDone)
		for {
			messageType, payload, err := upstream.ReadMessage()
			if err != nil {
				endState.set("upstream_closed")
				stop()
				return
			}
			var message struct {
				Type string `json:"type"`
			}
			var result struct {
				Type   string             `json:"type"`
				Result *realtimeASRResult `json:"result"`
			}
			if messageType == websocket.TextMessage && json.Unmarshal(payload, &result) == nil && result.Type == "result" && result.Result != nil {
				if err := writeClient(messageType, payload); err != nil {
					endState.set("client_disconnect")
					stop()
					return
				}
				corrector.Add(*result.Result)
				continue
			}
			if messageType == websocket.TextMessage && json.Unmarshal(payload, &message) == nil && (message.Type == "end" || message.Type == "error") {
				if message.Type == "error" {
					_ = writeClient(messageType, payload)
					endState.set("upstream_error")
					stop()
				}
				return
			}
			if err := writeClient(messageType, payload); err != nil {
				endState.set("client_disconnect")
				stop()
				return
			}
		}
	}()

	var endPayload struct {
		Type            string `json:"type"`
		DurationSeconds int    `json:"duration_seconds"`
		MIMEType        string `json:"mime_type"`
		FileName        string `json:"file_name"`
	}
	normalEnd := false
mainLoop:
	for {
		select {
		case <-done:
			break mainLoop
		default:
		}
		messageType, payload, err := client.ReadMessage()
		if err != nil {
			endState.set("client_disconnect")
			stop()
			break mainLoop
		}
		if messageType == websocket.BinaryMessage {
			if audio.Len()+len(payload) > realtimeMaxAudioBytes {
				writeError("实时录音超过 150MB 限制")
				endState.set("audio_limit")
				stop()
				break mainLoop
			}
			_, _ = audio.Write(payload)
			touchActivity("audio")
			if err := writeUpstream(websocket.BinaryMessage, payload); err != nil {
				endState.set("upstream_closed")
				stop()
				break mainLoop
			}
			continue
		}
		if messageType != websocket.TextMessage {
			continue
		}
		var message struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(payload, &message) != nil {
			writeError("无效的实时会话消息")
			endState.set("invalid_message")
			stop()
			break mainLoop
		}
		if message.Type != "end" {
			continue
		}
		_ = json.Unmarshal(payload, &endPayload)
		ending.Store(true)
		stopHeartbeat()
		if err := writeUpstream(websocket.TextMessage, payload); err != nil {
			endState.set("upstream_closed")
			stop()
			normalEnd = true
			break mainLoop
		}
		select {
		case <-upstreamDone:
		case <-time.After(2 * time.Minute):
			endState.set("end_timeout")
			stop()
		}
		normalEnd = true
		break mainLoop
	}

	reason := endState.get()
	if normalEnd {
		reason = "normal_end"
		liveRealtimeConnections.beginFinalize(encounterID)
	} else {
		if reason == "" {
			reason = "client_disconnect"
		}
		if !liveRealtimeConnections.waitOrFinalize(encounterID, generation, h.disconnectGrace) {
			// 前端在宽限期内重连：当前连接丢弃本地缓冲，新连接继续同一场接诊。
			return
		}
	}
	ending.Store(true)
	stopHeartbeat()

	correctionContext, correctionCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	corrector.FlushContext(correctionContext)
	correctionCancel()
	transcriptMu.Lock()
	transcript := strings.TrimSpace(strings.Join(finalTranscript, "\n"))
	transcriptMu.Unlock()

	status := "interrupted"
	if normalEnd {
		status = "completed"
	}
	mimeType := endPayload.MIMEType
	fileName := endPayload.FileName
	durationSeconds := endPayload.DurationSeconds
	if !normalEnd {
		// 断线时没有前端 end 元数据；实时麦克风链路固定上传 16k PCM。
		mimeType = "audio/pcm"
		fileName = "realtime-consultation.pcm"
		if !sessionStarted.IsZero() {
			durationSeconds = int(time.Since(sessionStarted).Seconds())
		}
	}
	if durationSeconds < 0 {
		durationSeconds = 0
	}

	finalizeContext, finalizeCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	result, finishErr := h.service.FinishRealtimeSession(finalizeContext, FinishRealtimeSessionInput{
		TenantID: tenantID, ActorID: actorID, ActorType: "doctor",
		EncounterID: encounterID, RecordID: recordID,
		Audio: audio.Bytes(), MIMEType: mimeType, FileName: fileName,
		DurationSeconds: durationSeconds, RecordedAt: time.Now().UTC(),
		Transcript: transcript, Status: status, Reason: reason,
	})
	finalizeCancel()
	if finishErr != nil {
		slog.Error("finish realtime session failed", "tenant_id", tenantID, "encounter_id", encounterID, "reason", reason, "error", finishErr)
	}

	saveError := ""
	if finishErr != nil {
		saveError = finishErr.Error()
	} else if result != nil {
		saveError = result.SaveError
	}
	if normalEnd {
		if saveError != "" {
			_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{"type": "recording_save_error", "error": saveError}))
			_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{"type": "end", "recording_saved": false}))
		} else if result != nil && result.Finalize != nil {
			finalized := result.Finalize
			_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{"type": "recording_saved", "recording": finalized, "queue_error": finalized.QueueError}))
			_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{"type": "end", "recording_saved": true, "recording_id": finalized.RecordingID, "queue_error": finalized.QueueError}))
		} else {
			_ = writeClient(websocket.TextMessage, mustJSON(map[string]any{"type": "end", "recording_saved": false}))
		}
	}
	if finishErr != nil {
		liveRealtimeConnections.abortFinalize(encounterID)
	} else {
		liveRealtimeConnections.finish(encounterID)
	}
	stop()
}

func mustJSON(value any) []byte {
	payload, _ := json.Marshal(value)
	return payload
}

func writeProxyError(conn *websocket.Conn, message string) {
	_ = conn.WriteJSON(map[string]any{"type": "error", "error": message})
}

func writeProxyErrorCode(conn *websocket.Conn, code, message string) {
	_ = conn.WriteJSON(map[string]any{"type": "error", "code": code, "error": message})
}

func allowedOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	requestURL := r.Host
	if parsed.Host == requestURL {
		return true
	}
	originHost := strings.Split(parsed.Host, ":")[0]
	requestHost := strings.Split(requestURL, ":")[0]
	return (originHost == "localhost" || originHost == "127.0.0.1") && (requestHost == "localhost" || requestHost == "127.0.0.1")
}
