package emrrealtime

// 真实 PostgreSQL 集成测试：单医生单实时接诊锁、失联/历史残留释放、断线保存。
//
// 运行方式：
//   EMR_REALTIME_TEST_DATABASE_URL='postgresql://user:pass@127.0.0.1:5432/lingce_dev?sslmode=disable' \
//     go test ./internal/emrrealtime -run 'TestRealtime' -count=1 -v
//
// 每个用例创建独立租户/医生，结束后按租户清理；不读写其他业务数据。
// 未设置环境变量时自动跳过。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/emrpermission"
	"github.com/freeasyman/lingce-api/internal/emrprocess"
	"github.com/freeasyman/lingce-api/internal/emrrecord"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/pkg/auth"
	ossutil "github.com/freeasyman/lingce-api/pkg/oss"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

const realtimeTestJWTSecret = "realtime-lock-test-secret"

type fakeRealtimeOSS struct {
	mu      sync.Mutex
	uploads int
	lastKey string
	lastLen int
}

func (f *fakeRealtimeOSS) UploadBytes(_ context.Context, objectKey string, data []byte, _ *ossutil.UploadOptions) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads++
	f.lastKey = objectKey
	f.lastLen = len(data)
	return "https://fake-oss.invalid/" + objectKey, nil
}

func (f *fakeRealtimeOSS) DeleteFile(context.Context, string) error { return nil }

type realtimeTestEnv struct {
	pool       *pgxpool.Pool
	tenantID   int64
	doctorID   int64
	doctor2ID  int64
	service    *Service
	handler    *Handler
	fakeOSS    *fakeRealtimeOSS
	token1     string
	token2     string
	cleanupRun sync.Once
}

func newRealtimeTestEnv(t *testing.T) *realtimeTestEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("EMR_REALTIME_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set EMR_REALTIME_TEST_DATABASE_URL (or TEST_DATABASE_URL) for realtime PostgreSQL integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	env := &realtimeTestEnv{pool: pool}
	t.Cleanup(func() {
		env.cleanup()
	})

	now := time.Now().UnixNano()
	name := fmt.Sprintf("realtime-lock-test-%d", now)
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenants (name, code, is_active) VALUES ($1, $2, 1) RETURNING id
	`, name, name).Scan(&env.tenantID); err != nil {
		t.Fatalf("create test tenant: %v", err)
	}
	doctorSeq := int64(0)
	createDoctor := func(label string) (int64, string) {
		doctorSeq++
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO employees (tenant_id, name, full_name, phone, password_hash, role, medical_department_code, is_admin, is_primary)
			VALUES ($1, $2::varchar, $2::text, $3, 'test-password-hash', 'doctor', 'general_outpatient', TRUE, FALSE)
			RETURNING id
		`, env.tenantID, label, fmt.Sprintf("138%08d", (now/1000+doctorSeq)%100000000)).Scan(&id); err != nil {
			t.Fatalf("create test doctor %s: %v", label, err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO institution_employee_roles (employee_id, role_id, tenant_id, role_code, source)
			VALUES ($1, 0, $2, 'doctor', 'realtime-test')
		`, id, env.tenantID); err != nil {
			t.Fatalf("create doctor role: %v", err)
		}
		tenantID := env.tenantID
		token, _, err := auth.GenerateToken(realtimeTestJWTSecret, id, auth.UserTypeEmployee, &tenantID, 1, 24)
		if err != nil {
			t.Fatalf("generate test token: %v", err)
		}
		return id, token
	}
	env.doctorID, env.token1 = createDoctor("实时接诊测试医生A")
	env.doctor2ID, env.token2 = createDoctor("实时接诊测试医生B")

	env.fakeOSS = &fakeRealtimeOSS{}
	records := emrrecord.NewService(emrrecord.NewStore(pool), emrprocess.NewService(emrprocess.NewStore(pool)))
	recordings := recording.NewService(recording.NewStore(pool), nil, "", "", "", "", "", nil, nil)
	permissions := emrpermission.NewService(emrpermission.NewStore(pool))
	env.service = NewService(pool, records, recordings, permissions, "http://127.0.0.1:1", "test-key", nil, env.fakeOSS)
	env.handler = NewHandler(env.service, permissions)
	return env
}

func (e *realtimeTestEnv) cleanup() {
	e.cleanupRun.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		queries := []string{
			`DELETE FROM system_action_logs WHERE tenant_id=$1`,
			`DELETE FROM emr_followup_deliveries WHERE tenant_id=$1`,
			`DELETE FROM recordings WHERE tenant_id=$1`,
			`DELETE FROM emr_process_records WHERE tenant_id=$1`,
			`DELETE FROM emr_records WHERE tenant_id=$1`,
			`DELETE FROM encounters WHERE tenant_id=$1`,
			`DELETE FROM customers WHERE tenant_id=$1`,
			`DELETE FROM institution_employee_roles WHERE tenant_id=$1`,
			`DELETE FROM employees WHERE tenant_id=$1`,
			`DELETE FROM tenants WHERE id=$1`,
		}
		for _, query := range queries {
			if _, err := e.pool.Exec(ctx, query, e.tenantID); err != nil {
				// 测试库可能缺少部分可选表；记录但不阻断清理。
				_ = err
			}
		}
		e.pool.Close()
	})
}

func (e *realtimeTestEnv) startHTTP(t *testing.T, token, clientRequestID string) *httptest.ResponseRecorder {
	t.Helper()
	handler := middleware.Auth(realtimeTestJWTSecret)(http.HandlerFunc(e.handler.Start))
	body := fmt.Sprintf(`{"client_request_id":%q}`, clientRequestID)
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/v1/emr/realtime/sessions?tenant_id=%d", e.tenantID),
		strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func (e *realtimeTestEnv) forceEndHTTP(t *testing.T, token string, encounterID int64) *httptest.ResponseRecorder {
	t.Helper()
	handler := middleware.Auth(realtimeTestJWTSecret)(http.HandlerFunc(e.handler.ForceEnd))
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/api/v1/emr/realtime/%d/force-end?tenant_id=%d", encounterID, e.tenantID),
		strings.NewReader(`{}`))
	req.SetPathValue("encounter_id", fmt.Sprintf("%d", encounterID))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

type realtimeSessionResponse struct {
	Data struct {
		EncounterID int64  `json:"encounter_id"`
		RecordID    string `json:"record_id"`
		PatientName string `json:"-"`
	} `json:"data"`
}

type realtimeErrorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details struct {
		EncounterID int64     `json:"encounter_id"`
		RecordID    string    `json:"record_id"`
		PatientName string    `json:"patient_name"`
		StartedAt   time.Time `json:"started_at"`
	} `json:"details"`
}

func decodeRealtimeError(t *testing.T, rec *httptest.ResponseRecorder) realtimeErrorResponse {
	t.Helper()
	var body realtimeErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response %q: %v", rec.Body.String(), err)
	}
	return body
}

func (e *realtimeTestEnv) encounterState(t *testing.T, encounterID int64) (status string, endedAt *time.Time, reason string) {
	t.Helper()
	if err := e.pool.QueryRow(context.Background(), `
		SELECT status, ended_at, realtime_ended_reason FROM encounters
		WHERE tenant_id=$1 AND id=$2
	`, e.tenantID, encounterID).Scan(&status, &endedAt, &reason); err != nil {
		t.Fatalf("load encounter state: %v", err)
	}
	return
}

func (e *realtimeTestEnv) recordStatus(t *testing.T, encounterID int64) string {
	t.Helper()
	var status string
	if err := e.pool.QueryRow(context.Background(), `
		SELECT status FROM emr_records WHERE tenant_id=$1 AND encounter_id=$2
	`, e.tenantID, encounterID).Scan(&status); err != nil {
		t.Fatalf("load record status: %v", err)
	}
	return status
}

func (e *realtimeTestEnv) countRows(t *testing.T, query string, args ...any) int {
	t.Helper()
	var count int
	if err := e.pool.QueryRow(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return count
}

func waitForRealtime(t *testing.T, timeout time.Duration, description string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", description)
}

func TestRealtimeSessionLockRejectsSecondSession(t *testing.T) {
	env := newRealtimeTestEnv(t)
	ctx := context.Background()

	// source_type 非 realtime 的进行中就诊（录音/工牌等）不参与本门禁。
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO encounters (
			tenant_id, source_type, source_id, patient_name, provider_id,
			channel, visit_type, started_at, status
		) VALUES ($1, 'recording', $2, '非实时患者', $3, 'store', 'consultation', NOW(), 'new')
	`, env.tenantID, time.Now().UnixNano(), env.doctorID); err != nil {
		t.Fatalf("insert non-realtime encounter: %v", err)
	}

	first := env.startHTTP(t, env.token1, "lock-first")
	if first.Code != http.StatusOK {
		t.Fatalf("first start status=%d body=%s", first.Code, first.Body.String())
	}
	var session realtimeSessionResponse
	if err := json.Unmarshal(first.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode first session: %v", err)
	}
	if session.Data.EncounterID <= 0 || session.Data.RecordID == "" {
		t.Fatalf("first session missing ids: %+v", session)
	}

	second := env.startHTTP(t, env.token1, "lock-second")
	if second.Code != http.StatusConflict {
		t.Fatalf("second start status=%d body=%s, want 409", second.Code, second.Body.String())
	}
	conflict := decodeRealtimeError(t, second)
	if conflict.Code != "REALTIME_SESSION_ACTIVE" {
		t.Fatalf("unexpected code: %+v", conflict)
	}
	if conflict.Details.EncounterID != session.Data.EncounterID || conflict.Details.RecordID != session.Data.RecordID {
		t.Fatalf("conflict must identify active session: %+v", conflict)
	}
	if strings.TrimSpace(conflict.Details.PatientName) == "" {
		t.Fatal("conflict must include patient name")
	}
	if !strings.Contains(conflict.Message, "当前有进行中的接诊") || !strings.Contains(conflict.Message, conflict.Details.PatientName) {
		t.Fatalf("conflict message must be actionable and name the patient: %q", conflict.Message)
	}
	if got := env.countRows(t, `SELECT count(*) FROM encounters WHERE tenant_id=$1 AND provider_id=$2 AND source_type='realtime'`, env.tenantID, env.doctorID); got != 1 {
		t.Fatalf("second session must not create encounter, got %d", got)
	}

	// 不同医生不受当前医生锁影响。
	other := env.startHTTP(t, env.token2, "lock-other-doctor")
	if other.Code != http.StatusOK {
		t.Fatalf("different doctor start status=%d body=%s", other.Code, other.Body.String())
	}
	var otherSession realtimeSessionResponse
	if err := json.Unmarshal(other.Body.Bytes(), &otherSession); err != nil {
		t.Fatalf("decode other session: %v", err)
	}

	// 管理员强制结束后，该医生可重新开始；重复强制结束幂等。
	forced := env.forceEndHTTP(t, env.token1, otherSession.Data.EncounterID)
	if forced.Code != http.StatusOK {
		t.Fatalf("force end status=%d body=%s", forced.Code, forced.Body.String())
	}
	repeated := env.forceEndHTTP(t, env.token1, otherSession.Data.EncounterID)
	if repeated.Code != http.StatusOK {
		t.Fatalf("repeat force end status=%d body=%s", repeated.Code, repeated.Body.String())
	}
	var forcedBody struct {
		Data struct {
			AlreadyEnded bool   `json:"already_ended"`
			Status       string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(repeated.Body.Bytes(), &forcedBody); err != nil {
		t.Fatalf("decode force end body: %v", err)
	}
	if !forcedBody.Data.AlreadyEnded {
		t.Fatalf("repeat force end must be idempotent: %s", repeated.Body.String())
	}

	// 正常结束当前医生会话后，同医生可以再开。
	finished, err := env.service.FinishRealtimeSession(ctx, FinishRealtimeSessionInput{
		TenantID: env.tenantID, ActorID: env.doctorID, ActorType: "doctor",
		EncounterID: session.Data.EncounterID, RecordID: session.Data.RecordID,
		Status: "completed", Reason: "normal_end",
	})
	if err != nil || finished == nil || finished.Closed == nil {
		t.Fatalf("finish current session: result=%+v err=%v", finished, err)
	}
	reopened := env.startHTTP(t, env.token1, "lock-after-end")
	if reopened.Code != http.StatusOK {
		t.Fatalf("restart after end status=%d body=%s", reopened.Code, reopened.Body.String())
	}
	if got := env.countRows(t, `SELECT count(*) FROM encounters WHERE tenant_id=$1 AND provider_id=$2 AND source_type='realtime'`, env.tenantID, env.doctorID); got != 2 {
		t.Fatalf("expected two encounters for doctor after end+restart, got %d", got)
	}
}

func TestRealtimeSessionLockSerializesConcurrentStarts(t *testing.T) {
	env := newRealtimeTestEnv(t)
	const attempts = 2
	results := make(chan *httptest.ResponseRecorder, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results <- env.startHTTP(t, env.token1, fmt.Sprintf("concurrent-%d", index))
		}(i)
	}
	wg.Wait()
	close(results)
	statuses := map[int]int{}
	for rec := range results {
		statuses[rec.Code]++
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("expected exactly one 200 and one 409, got %#v", statuses)
	}
	if got := env.countRows(t, `SELECT count(*) FROM encounters WHERE tenant_id=$1 AND provider_id=$2 AND source_type='realtime'`, env.tenantID, env.doctorID); got != 1 {
		t.Fatalf("concurrent starts must create one encounter, got %d", got)
	}
}

func TestRealtimeStaleSessionDoesNotBlockBeforeSweep(t *testing.T) {
	env := newRealtimeTestEnv(t)
	ctx := context.Background()
	first := env.startHTTP(t, env.token1, "stale-before-sweep-first")
	if first.Code != http.StatusOK {
		t.Fatalf("first start status=%d body=%s", first.Code, first.Body.String())
	}
	var firstSession realtimeSessionResponse
	if err := json.Unmarshal(first.Body.Bytes(), &firstSession); err != nil {
		t.Fatalf("decode first session: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		UPDATE encounters SET realtime_last_activity_at=NOW() - INTERVAL '11 minutes' WHERE tenant_id=$1 AND id=$2
	`, env.tenantID, firstSession.Data.EncounterID); err != nil {
		t.Fatalf("backdate stale session: %v", err)
	}
	// 清理任务还没跑时，存活窗口外的历史残留也不应把医生锁死。
	second := env.startHTTP(t, env.token1, "stale-before-sweep-second")
	if second.Code != http.StatusOK {
		t.Fatalf("start with stale residual status=%d body=%s", second.Code, second.Body.String())
	}
	var secondSession realtimeSessionResponse
	if err := json.Unmarshal(second.Body.Bytes(), &secondSession); err != nil {
		t.Fatalf("decode second session: %v", err)
	}
	released, err := env.service.sweepStaleRealtimeSessions(ctx, env.tenantID)
	if err != nil {
		t.Fatalf("sweep stale sessions: %v", err)
	}
	if released != 1 {
		t.Fatalf("expected only the stale session to be swept, got %d", released)
	}
	if status, endedAt, _ := env.encounterState(t, firstSession.Data.EncounterID); status != "interrupted" || endedAt == nil {
		t.Fatalf("stale session must be closed, status=%q ended_at=%v", status, endedAt)
	}
	if status, endedAt, _ := env.encounterState(t, secondSession.Data.EncounterID); status != "new" || endedAt != nil {
		t.Fatalf("fresh session must remain active, status=%q ended_at=%v", status, endedAt)
	}
}

func TestRealtimeSweeperReleasesInactiveAndLegacySessions(t *testing.T) {
	env := newRealtimeTestEnv(t)
	ctx := context.Background()

	start := env.startHTTP(t, env.token1, "sweep-active")
	if start.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", start.Code, start.Body.String())
	}
	var session realtimeSessionResponse
	if err := json.Unmarshal(start.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if _, err := env.pool.Exec(ctx, `
		UPDATE encounters SET realtime_last_activity_at=NOW() - INTERVAL '11 minutes' WHERE tenant_id=$1 AND id=$2
	`, env.tenantID, session.Data.EncounterID); err != nil {
		t.Fatalf("backdate active session: %v", err)
	}

	// 模拟生产 #520/#521：同医生两条 ended_at IS NULL、started_at 超过 1 天的残留。
	legacyEncounters := make([]int64, 0, 2)
	for i := 0; i < 2; i++ {
		var legacyID int64
		if err := env.pool.QueryRow(ctx, `
			INSERT INTO encounters (
				tenant_id, source_type, source_id, patient_id, patient_name, provider_id,
				channel, visit_type, started_at, status
			) VALUES ($1, 'realtime', $2, NULL, $3, $4, 'online', 'consultation', NOW() - INTERVAL '2 days', 'new')
			RETURNING id
		`, env.tenantID, time.Now().UnixNano()+int64(i), fmt.Sprintf("历史残留患者%d", i+1), env.doctorID).Scan(&legacyID); err != nil {
			t.Fatalf("insert legacy encounter: %v", err)
		}
		legacyEncounters = append(legacyEncounters, legacyID)
		if _, err := env.pool.Exec(ctx, `
			INSERT INTO emr_records (
				tenant_id, encounter_id, customer_id, patient_snapshot_json, template_id,
				document_type, visit_type, department_id, doctor_id, started_at, status, created_by
			)
			SELECT tenant_id, $2, customer_id, patient_snapshot_json, template_id,
			       document_type, visit_type, department_id, doctor_id, started_at, '草稿', created_by
			FROM emr_records WHERE tenant_id=$1 AND id=$3
		`, env.tenantID, legacyID, session.Data.RecordID); err != nil {
			t.Fatalf("insert legacy record: %v", err)
		}
	}

	released, err := env.service.sweepStaleRealtimeSessions(ctx, env.tenantID)
	if err != nil {
		t.Fatalf("sweep stale sessions: %v", err)
	}
	if released < 3 {
		t.Fatalf("expected at least 3 released sessions, got %d", released)
	}

	for _, item := range []struct {
		id     int64
		reason string
	}{
		{session.Data.EncounterID, "inactive"},
		{legacyEncounters[0], "max_duration"},
		{legacyEncounters[1], "max_duration"},
	} {
		status, endedAt, reason := env.encounterState(t, item.id)
		if status != "interrupted" || endedAt == nil || reason != item.reason {
			t.Fatalf("encounter %d state status=%q ended_at=%v reason=%q, want interrupted/%s", item.id, status, endedAt, reason, item.reason)
		}
		if got := env.recordStatus(t, item.id); got != "需补全" {
			t.Fatalf("encounter %d record status=%q, want 需补全", item.id, got)
		}
	}
	if got := env.countRows(t, `
		SELECT count(*) FROM system_action_logs
		WHERE tenant_id=$1 AND action_code='emr.realtime.session.interrupted'
	`, env.tenantID); got < 3 {
		t.Fatalf("expected interruption audit rows, got %d", got)
	}

	// 释放后同医生可以正常开始新会话。
	again := env.startHTTP(t, env.token1, "sweep-restart")
	if again.Code != http.StatusOK {
		t.Fatalf("restart after sweep status=%d body=%s", again.Code, again.Body.String())
	}
}

func websocketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	serverConn := make(chan *websocket.Conn, 1)
	errCh := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			errCh <- err
			return
		}
		serverConn <- conn
	}))
	t.Cleanup(server.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial test websocket: %v", err)
	}
	select {
	case conn := <-serverConn:
		return conn, client
	case err := <-errCh:
		t.Fatalf("upgrade test websocket: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for test websocket")
	}
	return nil, nil
}

// startDisconnectFixture 建立一场实时会话，并启动代理的上下游连接。
func startDisconnectFixture(t *testing.T, env *realtimeTestEnv) (encounterID int64, recordID string, clientDialer, upstreamDialer *websocket.Conn, done <-chan struct{}) {
	t.Helper()
	start := env.startHTTP(t, env.token1, "disconnect-session")
	if start.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", start.Code, start.Body.String())
	}
	var session realtimeSessionResponse
	if err := json.Unmarshal(start.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	serverClient, clientDialer := websocketPair(t)
	serverUpstream, upstreamDialer := websocketPair(t)
	t.Cleanup(func() {
		_ = clientDialer.Close()
		_ = upstreamDialer.Close()
	})
	finished := make(chan struct{})
	env.handler.disconnectGrace = 150 * time.Millisecond
	go func() {
		defer close(finished)
		env.handler.proxyWebSockets(serverClient, serverUpstream, env.tenantID, env.doctorID, session.Data.EncounterID, session.Data.RecordID, time.Now().UTC())
	}()
	return session.Data.EncounterID, session.Data.RecordID, clientDialer, upstreamDialer, finished
}

func sendRealtimeResult(t *testing.T, upstream *websocket.Conn, text string) {
	t.Helper()
	if err := upstream.WriteJSON(map[string]any{
		"type": "result",
		"result": map[string]any{
			"sequence": 1, "text": text, "final": true, "start_time": 0, "end_time": 2,
		},
	}); err != nil {
		t.Fatalf("send fake ASR result: %v", err)
	}
}

func waitForTranscriptCorrection(t *testing.T, client *websocket.Conn) {
	t.Helper()
	_ = client.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		_, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read transcript correction: %v", err)
		}
		var message struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		if json.Unmarshal(payload, &message) == nil && message.Type == "transcript_correction" {
			return
		}
	}
}

func TestRealtimeDisconnectSavesRecordingAndMarksInterrupted(t *testing.T) {
	env := newRealtimeTestEnv(t)
	encounterID, _, client, upstream, done := startDisconnectFixture(t, env)

	// 假网关持续读取代理心跳/音频；本用例不发送 end，模拟直接断线。
	go func() {
		for {
			if _, _, err := upstream.ReadMessage(); err != nil {
				return
			}
		}
	}()
	if err := client.WriteMessage(websocket.BinaryMessage, make([]byte, 32000)); err != nil {
		t.Fatalf("send audio: %v", err)
	}
	sendRealtimeResult(t, upstream, "患者主诉头痛三天")
	// 等到纠错结果消息出现，确认代理已处理完 ASR 结果并写入 finalTranscript。
	waitForTranscriptCorrection(t, client)
	_ = client.Close()

	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for disconnect finalization")
	}

	status, endedAt, reason := env.encounterState(t, encounterID)
	if status != "interrupted" || endedAt == nil || reason != "client_disconnect" {
		t.Fatalf("disconnect state status=%q ended_at=%v reason=%q", status, endedAt, reason)
	}
	if got := env.recordStatus(t, encounterID); got != "需补全" {
		t.Fatalf("interrupted record status=%q, want 需补全", got)
	}
	var recordingID int64
	var transcript string
	if err := env.pool.QueryRow(context.Background(), `
		SELECT id, COALESCE(transcription_text, '') FROM recordings
		WHERE tenant_id=$1 AND encounter_id=$2 AND source='realtime'
		ORDER BY id DESC LIMIT 1
	`, env.tenantID, encounterID).Scan(&recordingID, &transcript); err != nil {
		t.Fatalf("disconnect must save a realtime recording: %v", err)
	}
	if !strings.Contains(transcript, "患者主诉头痛三天") {
		t.Fatalf("saved transcript = %q", transcript)
	}
	if env.fakeOSS.uploads == 0 {
		t.Fatal("disconnect must upload buffered audio via the shared finalize path")
	}
	if got := env.countRows(t, `
		SELECT count(*) FROM system_action_logs
		WHERE tenant_id=$1 AND action_code='emr.realtime.session.interrupted'
	`, env.tenantID); got != 1 {
		t.Fatalf("expected one interruption audit row, got %d", got)
	}
}

func TestRealtimeSweeperStopsActiveHandlerAndSavesAudio(t *testing.T) {
	env := newRealtimeTestEnv(t)
	encounterID, _, client, upstream, done := startDisconnectFixture(t, env)
	go func() {
		for {
			if _, _, err := upstream.ReadMessage(); err != nil {
				return
			}
		}
	}()
	if err := client.WriteMessage(websocket.BinaryMessage, make([]byte, 32000)); err != nil {
		t.Fatalf("send audio: %v", err)
	}
	sendRealtimeResult(t, upstream, "失联清理转写")
	waitForTranscriptCorrection(t, client)
	if _, err := env.pool.Exec(context.Background(), `
		UPDATE encounters SET realtime_last_activity_at=NOW() - INTERVAL '11 minutes' WHERE tenant_id=$1 AND id=$2
	`, env.tenantID, encounterID); err != nil {
		t.Fatalf("backdate live session: %v", err)
	}
	released, err := env.service.sweepStaleRealtimeSessions(context.Background(), env.tenantID)
	if err != nil {
		t.Fatalf("sweep live stale session: %v", err)
	}
	if released != 1 {
		t.Fatalf("expected sweeper to release one session, got %d", released)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for sweeper-triggered handler finalization")
	}
	status, endedAt, reason := env.encounterState(t, encounterID)
	if status != "interrupted" || endedAt == nil || reason != "inactive" {
		t.Fatalf("sweeper state status=%q ended_at=%v reason=%q", status, endedAt, reason)
	}
	var transcript string
	if err := env.pool.QueryRow(context.Background(), `
		SELECT COALESCE(transcription_text, '') FROM recordings
		WHERE tenant_id=$1 AND encounter_id=$2 AND source='realtime'
		ORDER BY id DESC LIMIT 1
	`, env.tenantID, encounterID).Scan(&transcript); err != nil {
		t.Fatalf("sweeper must trigger saving the active handler audio: %v", err)
	}
	if !strings.Contains(transcript, "失联清理转写") {
		t.Fatalf("saved transcript = %q", transcript)
	}
}

func TestRealtimeNormalEndStillSavesCompleted(t *testing.T) {
	env := newRealtimeTestEnv(t)
	encounterID, _, client, upstream, done := startDisconnectFixture(t, env)

	go func() {
		for {
			messageType, payload, err := upstream.ReadMessage()
			if err != nil {
				return
			}
			if messageType != websocket.TextMessage {
				continue
			}
			var message struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(payload, &message) == nil && message.Type == "end" {
				_ = upstream.WriteJSON(map[string]any{"type": "end"})
			}
		}
	}()
	if err := client.WriteMessage(websocket.BinaryMessage, make([]byte, 32000)); err != nil {
		t.Fatalf("send audio: %v", err)
	}
	sendRealtimeResult(t, upstream, "正常结束转写")
	waitForTranscriptCorrection(t, client)
	if err := client.WriteJSON(map[string]any{
		"type": "end", "duration_seconds": 1, "mime_type": "audio/pcm", "file_name": "realtime-consultation.pcm",
	}); err != nil {
		t.Fatalf("send end: %v", err)
	}
	_ = client.SetReadDeadline(time.Now().Add(20 * time.Second))
	var saved bool
	for {
		_, payload, err := client.ReadMessage()
		if err != nil {
			t.Fatalf("read end acknowledgement: %v", err)
		}
		var message struct {
			Type           string `json:"type"`
			RecordingSaved bool   `json:"recording_saved"`
		}
		if json.Unmarshal(payload, &message) == nil && message.Type == "end" {
			saved = message.RecordingSaved
			break
		}
	}
	if !saved {
		t.Fatal("normal end must acknowledge recording_saved=true")
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("timeout waiting for normal end finalization")
	}
	status, endedAt, reason := env.encounterState(t, encounterID)
	if status != "completed" || endedAt == nil || reason != "normal_end" {
		t.Fatalf("normal end state status=%q ended_at=%v reason=%q", status, endedAt, reason)
	}
	if got := env.recordStatus(t, encounterID); got != "草稿" {
		t.Fatalf("normal end must not change record status, got %q", got)
	}
	var transcript string
	if err := env.pool.QueryRow(context.Background(), `
		SELECT COALESCE(transcription_text, '') FROM recordings
		WHERE tenant_id=$1 AND encounter_id=$2 AND source='realtime'
		ORDER BY id DESC LIMIT 1
	`, env.tenantID, encounterID).Scan(&transcript); err != nil {
		t.Fatalf("normal end must save a realtime recording: %v", err)
	}
	if !strings.Contains(transcript, "正常结束转写") {
		t.Fatalf("saved transcript = %q", transcript)
	}
}
