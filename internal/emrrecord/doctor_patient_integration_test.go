package emrrecord

// 真实 PostgreSQL 集成测试：覆盖
//   1) 已购听写病历 → 生成并落库 → /recordings/{id}/segue 能读到；
//   2) 未开通/过期 → 闸门拒绝，不调用模型；
//   3) 重复触发幂等，不重复调用/扣量；
//   4) 支持步失败后重试只重跑支持步（core 复用）；
//   5) 任务入队幂等。
//
// 运行方式：
//   EMR_DOCTOR_PATIENT_TEST_DATABASE_URL='postgresql://user:pass@127.0.0.1:5432/lingce_dev?sslmode=disable' \
//     go test ./internal/emrrecord -run TestDoctorPatientAnalysisIntegration -count=1
//
// 测试只创建/删除自己的临时 schema，不读写 public 业务数据；提示词行从 public
// 复制，用于验证现有提示词原样复用。未设置环境变量时自动跳过。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type doctorPatientIntegrationEnv struct {
	ctx       context.Context
	pool      *pgxpool.Pool
	adminPool *pgxpool.Pool
	schema    string
}

const doctorPatientJobTableDDL = `
CREATE TABLE IF NOT EXISTS emr_doctor_patient_jobs (
    tenant_id BIGINT NOT NULL,
    recording_id BIGINT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'running', 'completed', 'failed')),
    force BOOLEAN NOT NULL DEFAULT FALSE,
    attempt_count INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, recording_id)
);
CREATE INDEX IF NOT EXISTS idx_emr_doctor_patient_jobs_pending
    ON emr_doctor_patient_jobs(next_attempt_at) WHERE status = 'pending';
`

var doctorPatientIntegrationTables = []string{
	"tenants", "employees", "customers", "operations_admins", "smart_badge_audio_events",
	"recordings", "recording_analysis_prompts", "recording_analysis_tenant_configs",
	"llm_model_configs", "products", "recording_analysis_results",
	"recording_segue_scores", "recording_emr_drafts", "emr_records",
}

func newDoctorPatientIntegrationEnv(t *testing.T) *doctorPatientIntegrationEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("EMR_DOCTOR_PATIENT_TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("set EMR_DOCTOR_PATIENT_TEST_DATABASE_URL for PostgreSQL integration tests")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect integration database: %v", err)
	}
	t.Cleanup(func() { adminPool.Close() })
	schema := fmt.Sprintf("emr_dp_test_%d", time.Now().UnixNano())
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatalf("create test schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = adminPool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+quotedSchema+" CASCADE")
	})
	if _, err := adminPool.Exec(ctx, "SET search_path TO "+quotedSchema+", public"); err != nil {
		t.Fatalf("set search_path: %v", err)
	}
	for _, table := range doctorPatientIntegrationTables {
		stmt := fmt.Sprintf("CREATE TABLE %s.%s (LIKE public.%s INCLUDING ALL)", quotedSchema, table, table)
		if _, err := adminPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clone table %s: %v", table, err)
		}
	}
	if _, err := adminPool.Exec(ctx, "SET search_path TO "+quotedSchema+", public; "+doctorPatientJobTableDDL); err != nil {
		t.Fatalf("create doctor patient job table: %v", err)
	}
	// 提示词原样复用：从 public 复制当前激活的 core/supporting 行到临时 schema。
	if _, err := adminPool.Exec(ctx, fmt.Sprintf(`
		INSERT INTO %s.recording_analysis_prompts
		SELECT * FROM public.recording_analysis_prompts
		WHERE code IN ('%s', '%s')
	`, quotedSchema, doctorPatientCorePromptCode, doctorPatientSupportingPromptCode)); err != nil {
		t.Fatalf("copy prompts: %v", err)
	}
	var promptCount int
	if err := adminPool.QueryRow(ctx, fmt.Sprintf("SELECT count(*) FROM %s.recording_analysis_prompts", quotedSchema)).Scan(&promptCount); err != nil || promptCount == 0 {
		t.Skipf("integration database has no doctor_patient prompts: count=%d err=%v", promptCount, err)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse integration dsn: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+quotedSchema+", public")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create integration pool: %v", err)
	}
	t.Cleanup(func() { pool.Close() })
	env := &doctorPatientIntegrationEnv{ctx: ctx, pool: pool, adminPool: adminPool, schema: schema}

	// 最小业务数据：机构、医生、产品、模型配置、一条录音。
	for _, stmt := range []string{
		`INSERT INTO tenants (id, name, code) VALUES (777, '集成测试机构', 'EMR-DP-TEST')`,
		`INSERT INTO employees (id, tenant_id, name, phone, password_hash, full_name) VALUES (888, 777, '张医生', '', '', '张医生')`,
		`INSERT INTO products (id, tenant_id, name, price) VALUES (7001, 777, '近视手术', 10000)`,
		`INSERT INTO llm_model_configs (tenant_id, function_type, provider, model_code, is_active, is_default) VALUES (0, 'analysis', 'fake', 'fake-model', true, true)`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("seed integration data: %v", err)
		}
	}
	env.insertRecording(t, 900001)
	return env
}

func (e *doctorPatientIntegrationEnv) insertRecording(t *testing.T, id int64) {
	t.Helper()
	_, err := e.pool.Exec(e.ctx, `
		INSERT INTO recordings (
			id, tenant_id, employee_id, file_url, file_name, business_scope, duration,
			transcription_text, cleaned_transcription, analysis_result, analysis_display,
			analysis_status, resolved_pipeline_code, recorded_at, created_at, updated_at
		) VALUES ($1, 777, 888, 'test', 'test.wav', 'doctor', 60,
			'医生：你好，最近怎么样？', '{"text":"医生：你好，最近怎么样？"}'::jsonb,
			'{}'::json, '{}'::jsonb, 'completed', 'doctor_patient', NOW(), NOW(), NOW())
	`, id)
	if err != nil {
		t.Fatalf("insert recording %d: %v", id, err)
	}
}

type fakeDoctorPatientLLM struct {
	mu             sync.Mutex
	calls          []string
	failSupporting int
	coreJSON       string
	supportingJSON string
}

func (f *fakeDoctorPatientLLM) TextInference(_ context.Context, req llmgateway.TextInferenceRequest) (*llmgateway.TextInferenceResponse, error) {
	subject := ""
	if req.Billing != nil {
		subject = req.Billing.BillingSubject
	}
	f.mu.Lock()
	f.calls = append(f.calls, subject)
	fail := subject == doctorPatientSupportingPromptCode && f.failSupporting > 0
	if fail {
		f.failSupporting--
	}
	f.mu.Unlock()
	if fail {
		return nil, errors.New("temporary supporting failure")
	}
	content := f.coreJSON
	if subject == doctorPatientSupportingPromptCode {
		content = f.supportingJSON
	}
	return &llmgateway.TextInferenceResponse{
		RequestID: "fake-" + subject,
		Content:   content,
		Usage:     llmgateway.Usage{TotalTokens: 100},
		Cost:      llmgateway.Cost{TotalCost: 0.01},
	}, nil
}

func (f *fakeDoctorPatientLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeDoctorPatientLLM) callsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func doctorPatientCoreFixture() string {
	return `{
		"doctor_patient_view": {
			"patient_summary": "患者因近视来诊，最在意安全性和恢复时间。",
			"relationship_frame": "信任但仍有顾虑",
			"with_patient": {
				"patient_column": {"title": "他其实没底", "points": [{"label": "担心", "content": "担心术后恢复"}]},
				"doctor_column": {"title": "这次讲清了", "points": [{"label": "解释", "content": "把术式讲清楚了"}]},
				"relationship_column": {"title": "还会回来", "points": [{"label": "信任", "content": "愿意按约复诊"}]}
			}
		},
		"management_signals": {"patient_status": "跟进中", "risk_type": "顾虑未完全消除", "recommend_check": "术后复诊"},
		"scene_type": "retention",
		"scene_type_label": "复诊",
		"scene_reason": "患者复诊评估手术方案。",
		"pool_reason": "老患者复诊",
		"customer": {"name": "测试患者"},
		"customer_context_tags": ["近视", "手术"],
		"quality_review": {
			"framework": "SEGUE",
			"summary": "这次把关键风险讲清了，但患者最关心的恢复时间还可以再补一句。",
			"cards": [
				{"text": "把术式风险讲得很具体，患者听得明白。", "tone": "positive", "quote": "恢复期一般一到三天"},
				{"text": "没有回应患者对恢复时间的追问。", "tone": "improve", "quote": "术后多久能上班"}
			],
			"suggestions": [
				{"dimension_code": "G2", "dimension_label": "引出信息", "context": "患者追问恢复时间", "script": "您最担心的是恢复时间，我先把这段时间怎么安排讲清楚。"}
			],
			"dimensions": [
				{"code": "G1", "label": "建立接诊环境", "items": [{"item_code": "G1-1", "behavior": "开场叫名确认身份", "result": "Y", "detail": "医生叫了患者名字。"}]}
			]
		},
		"work_record": {"summary": "近视矫正术前评估。", "fields": [{"key": "chief_complaint", "value": "近视多年拟手术"}]}
	}`
}

func doctorPatientSupportingFixture() string {
	spans := []struct {
		group string
		from  int
		to    int
	}{{"G1", 1, 5}, {"G2", 6, 15}, {"G3", 16, 19}, {"G4", 20, 23}, {"G5", 24, 25}, {"G6", 26, 32}}
	items := make([]map[string]any, 0, 32)
	for _, span := range spans {
		for n := span.from; n <= span.to; n++ {
			code := fmt.Sprintf("%s-%d", span.group, n)
			result := "Y"
			if n == 17 || n == 27 {
				result = "N"
			}
			if n == 25 {
				result = "U"
			}
			items = append(items, map[string]any{
				"code": code, "group": span.group, "label": "行为" + code, "result": result,
				"score": 1, "evidence": "医生：你好", "note": "这次的具体表现",
				"impact_on_communication": "让患者更安心",
			})
		}
	}
	payload := map[string]any{
		"quality_review": map[string]any{"items": items},
		"work_record": map[string]any{
			"record_type": "emr",
			"fields": []any{
				map[string]any{"key": "chief_complaint", "value": "近视多年拟手术"},
				map[string]any{"key": "treatment_plan", "value": "拟行屈光手术"},
			},
			"summary": "近视矫正术前评估。",
		},
		"content_seeds":   []any{},
		"follow_up_tasks": []any{},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func newDoctorPatientIntegrationHandler(pool *pgxpool.Pool, llm *fakeDoctorPatientLLM, bill *fakeBilling) *InternalHandler {
	return &InternalHandler{pool: pool, doctorPatientLLM: llm, billing: bill}
}

func loadRecordingAnalysisResult(t *testing.T, pool *pgxpool.Pool, recordingID int64) map[string]any {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT analysis_result FROM recordings WHERE id = $1`, recordingID).Scan(&raw); err != nil {
		t.Fatalf("load analysis_result: %v", err)
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("decode analysis_result: %v", err)
	}
	return result
}

func TestDoctorPatientAnalysisIntegration(t *testing.T) {
	env := newDoctorPatientIntegrationEnv(t)
	llm := &fakeDoctorPatientLLM{
		coreJSON:       doctorPatientCoreFixture(),
		supportingJSON: doctorPatientSupportingFixture(),
	}
	bill := &fakeBilling{}
	h := newDoctorPatientIntegrationHandler(env.pool, llm, bill)

	outcome, err := h.RunDoctorPatientAnalysis(env.ctx, 777, 900001, false)
	if err != nil {
		t.Fatalf("RunDoctorPatientAnalysis: %v", err)
	}
	if outcome.Status != "completed" {
		t.Fatalf("outcome = %#v", outcome)
	}
	if got := llm.callsSnapshot(); len(got) != 2 || got[0] != doctorPatientCorePromptCode || got[1] != doctorPatientSupportingPromptCode {
		t.Fatalf("llm calls = %#v", got)
	}
	if len(bill.deductions) != 0 {
		t.Fatalf("doctor patient analysis must not deduct, got %#v", bill.deductions)
	}

	analysis := loadRecordingAnalysisResult(t, env.pool, 900001)
	if len(doctorPatientMap(analysis["doctor_patient_view"])) == 0 {
		t.Fatal("doctor_patient_view missing from analysis_result")
	}
	quality := doctorPatientMap(analysis["quality_review"])
	if len(doctorPatientAnySlice(quality["items"])) != 32 {
		t.Fatalf("quality_review.items = %d, want 32", len(doctorPatientAnySlice(quality["items"])))
	}
	if len(doctorPatientMapSlice(quality["dimensions"])) == 0 {
		t.Fatal("core dimensions lost")
	}
	if len(doctorPatientAnySlice(doctorPatientMap(analysis["segue"])["items"])) != 32 {
		t.Fatalf("segue.items missing: %#v", analysis["segue"])
	}
	if doctorPatientMap(analysis["segue_scores"])["overall"] == nil {
		t.Fatalf("segue_scores missing: %#v", analysis["segue_scores"])
	}
	if doctorPatientString(doctorPatientMap(analysis["doctor_patient_analysis"])["status"]) != "completed" {
		t.Fatalf("marker = %#v", analysis["doctor_patient_analysis"])
	}

	var activeRows int
	if err := env.pool.QueryRow(env.ctx, `
		SELECT count(*) FROM recording_analysis_results
		WHERE recording_id = 900001 AND is_active = true
		  AND prompt_code IN ('doctor_patient_core_v1','doctor_patient_supporting_details_v1')
	`).Scan(&activeRows); err != nil {
		t.Fatalf("count analysis rows: %v", err)
	}
	if activeRows != 2 {
		t.Fatalf("active prompt rows = %d, want 2", activeRows)
	}
	var segueBundle string
	var segueCriticalGap bool
	var segueCriticalMissing []byte
	if err := env.pool.QueryRow(env.ctx, `
		SELECT prompt_bundle_version, critical_gap, critical_missing_items
		FROM recording_segue_scores WHERE recording_id = 900001
	`).Scan(&segueBundle, &segueCriticalGap, &segueCriticalMissing); err != nil {
		t.Fatalf("query recording_segue_scores: %v", err)
	}
	if segueBundle != doctorPatientBundleVersion {
		t.Fatalf("segue bundle = %q", segueBundle)
	}
	if !segueCriticalGap {
		t.Fatalf("recording_segue_scores critical_gap = false, missing=%s", segueCriticalMissing)
	}
	if !strings.Contains(string(segueCriticalMissing), "G3-17") || !strings.Contains(string(segueCriticalMissing), "G6-27") {
		t.Fatalf("recording_segue_scores critical_missing_items = %s", segueCriticalMissing)
	}

	// 重复触发：已完成结果直接跳过，不再调用模型。
	outcome, err = h.RunDoctorPatientAnalysis(env.ctx, 777, 900001, false)
	if err != nil {
		t.Fatalf("repeat RunDoctorPatientAnalysis: %v", err)
	}
	if outcome.Status != "skipped" {
		t.Fatalf("repeat outcome = %#v", outcome)
	}
	if llm.callCount() != 2 {
		t.Fatalf("repeat trigger called model again: %#v", llm.callsSnapshot())
	}

	// /recordings/{id}/segue 真实接口读取：用 JWT 中间件 + recording.Handler。
	secret := "doctor-patient-test-secret"
	token, _, err := auth.GenerateToken(secret, 1, auth.UserTypeAdmin, nil, 1, 1)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	store := recording.NewStore(env.pool)
	service := recording.NewService(store, nil, "", "", "", "", "", nil, nil)
	handler := recording.NewHandler(service, false, recording.RecordingOSSConfig{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/recordings/{id}/segue", handler.GetMedicalRecordingSegue)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/recordings/900001/segue", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	middleware.Auth(secret)(mux).ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("/segue status = %d body=%s", response.Code, response.Body.String())
	}
	var segueResponse map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &segueResponse); err != nil {
		t.Fatalf("decode /segue: %v", err)
	}
	if len(doctorPatientMapSlice(doctorPatientMap(segueResponse["segue_detail"])["items"])) != 32 {
		t.Fatalf("/segue segue_detail items missing: %#v", segueResponse["segue_detail"])
	}
	if doctorPatientMap(segueResponse["segue_scores"])["overall"] == nil {
		t.Fatalf("/segue segue_scores incomplete: %#v", segueResponse["segue_scores"])
	}
	if len(doctorPatientMap(doctorPatientMap(segueResponse["analysis_result"])["doctor_patient_view"])) == 0 {
		t.Fatal("/segue analysis_result lost doctor_patient_view")
	}

	// 页面主接口 GET /recordings/{id} 走同一个 Service.GetRecording；确认三栏/质量复盘/DTO 字段可读。
	detail, err := service.GetRecording(env.ctx, 900001)
	if err != nil {
		t.Fatalf("GetRecording: %v", err)
	}
	if detail.AnalysisResult == nil {
		t.Fatal("GetRecording analysis_result is nil")
	}
	view := doctorPatientMap(detail.AnalysisResult["doctor_patient_view"])
	if len(doctorPatientMap(doctorPatientMap(view["with_patient"])["patient_column"])) == 0 {
		t.Fatalf("GetRecording patient_column missing: %#v", view)
	}
	if len(doctorPatientMapSlice(doctorPatientMap(detail.AnalysisResult["quality_review"])["items"])) != 32 {
		t.Fatalf("GetRecording quality_review items missing")
	}
	if detail.SegueScore == nil || detail.CriticalGap == nil {
		t.Fatalf("GetRecording segue_score/critical_gap not populated: %#v", detail)
	}

	// 闸门拒绝：未开通/过期时不得调用模型。
	env.insertRecording(t, 900002)
	blockedLLM := &fakeDoctorPatientLLM{coreJSON: doctorPatientCoreFixture(), supportingJSON: doctorPatientSupportingFixture()}
	blockedBill := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateRejected, Reason: billing.GateReasonNotOpened}}
	blockedHandler := newDoctorPatientIntegrationHandler(env.pool, blockedLLM, blockedBill)
	if _, err := blockedHandler.RunDoctorPatientAnalysis(env.ctx, 777, 900002, false); err == nil {
		t.Fatal("not opened gate should block")
	}
	if blockedLLM.callCount() != 0 {
		t.Fatalf("gate rejection called model: %#v", blockedLLM.callsSnapshot())
	}
	if blockedBill.gateReq.ActionCode != billingGateActionVisit {
		t.Fatalf("gate action = %q, want emr.visit", blockedBill.gateReq.ActionCode)
	}
	if len(blockedBill.deductions) != 0 {
		t.Fatalf("gate rejection deducted: %#v", blockedBill.deductions)
	}
	analysis = loadRecordingAnalysisResult(t, env.pool, 900002)
	if len(analysis) != 0 {
		t.Fatalf("blocked recording must not be written: %#v", analysis)
	}

	// 支持步失败 → 保存 core、返回错误；重试复用 core，只重跑 supporting。
	env.insertRecording(t, 900003)
	retryLLM := &fakeDoctorPatientLLM{
		coreJSON:       doctorPatientCoreFixture(),
		supportingJSON: doctorPatientSupportingFixture(),
		failSupporting: 2, // 每次调用内部会即时重试一次
	}
	retryHandler := newDoctorPatientIntegrationHandler(env.pool, retryLLM, &fakeBilling{})
	if _, err := retryHandler.RunDoctorPatientAnalysis(env.ctx, 777, 900003, false); err == nil {
		t.Fatal("supporting failure should be retried by job layer")
	}
	if got := retryLLM.callsSnapshot(); len(got) < 3 || got[0] != doctorPatientCorePromptCode {
		t.Fatalf("first failure calls = %#v", got)
	}
	coreOnly := loadRecordingAnalysisResult(t, env.pool, 900003)
	if doctorPatientString(doctorPatientMap(coreOnly["doctor_patient_analysis"])["status"]) != "core_only" {
		t.Fatalf("core-only marker = %#v", coreOnly["doctor_patient_analysis"])
	}
	var coreRows int
	if err := env.pool.QueryRow(env.ctx, `
		SELECT count(*) FROM recording_analysis_results
		WHERE recording_id = 900003 AND prompt_code = 'doctor_patient_core_v1' AND is_active = true
	`).Scan(&coreRows); err != nil {
		t.Fatalf("count core row: %v", err)
	}
	if coreRows != 1 {
		t.Fatalf("core rows = %d, want 1", coreRows)
	}
	retryLLM.failSupporting = 0
	before := retryLLM.callCount()
	outcome, err = retryHandler.RunDoctorPatientAnalysis(env.ctx, 777, 900003, false)
	if err != nil {
		t.Fatalf("retry after supporting failure: %v", err)
	}
	if outcome.Status != "completed" || !outcome.CoreReused {
		t.Fatalf("retry outcome = %#v", outcome)
	}
	calls := retryLLM.callsSnapshot()[before:]
	if len(calls) != 1 || calls[0] != doctorPatientSupportingPromptCode {
		t.Fatalf("retry calls = %#v, want only supporting", calls)
	}

	// 任务轮询：pending 任务被后台循环认领并完成（真实触发路径）。
	env.insertRecording(t, 900005)
	if _, err := env.pool.Exec(env.ctx, `
		INSERT INTO emr_doctor_patient_jobs (tenant_id, recording_id, status, force, next_attempt_at)
		VALUES (777, 900005, 'pending', false, NOW())
	`); err != nil {
		t.Fatalf("insert pending job: %v", err)
	}
	beforePollerCalls := llm.callCount()
	h.processDoctorPatientJobs(env.ctx)
	if llm.callCount() != beforePollerCalls+2 {
		t.Fatalf("poller calls = %#v, want core+supporting", llm.callsSnapshot()[beforePollerCalls:])
	}
	var jobStatus string
	if err := env.pool.QueryRow(env.ctx, `SELECT status FROM emr_doctor_patient_jobs WHERE recording_id = 900005`).Scan(&jobStatus); err != nil || jobStatus != "completed" {
		t.Fatalf("poller job status = %q, err=%v", jobStatus, err)
	}
	if marker := doctorPatientMap(loadRecordingAnalysisResult(t, env.pool, 900005)["doctor_patient_analysis"]); doctorPatientString(marker["status"]) != "completed" {
		t.Fatalf("poller result marker = %#v", marker)
	}

	// 模拟 Worker 重放把 analysis_result 覆盖成瘦身最小结果：任务表已完成但结果丢了。
	// 新的 EMR 触发应重新入队；分析器复用核心/支持步，不重复调用模型。
	if _, err := env.pool.Exec(env.ctx, `
		UPDATE recordings SET analysis_result = '{"analysis_mode":"main_chain_slimmed_v1"}'::json
		WHERE id = 900005
	`); err != nil {
		t.Fatalf("simulate worker overwrite: %v", err)
	}
	callsBeforeRestore := llm.callCount()
	if queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900005, false); err != nil || !queued {
		t.Fatalf("requeue after overwrite = %v, %v", queued, err)
	}
	h.processDoctorPatientJobs(env.ctx)
	if llm.callCount() != callsBeforeRestore {
		t.Fatalf("restore after overwrite called model again: %#v", llm.callsSnapshot()[callsBeforeRestore:])
	}
	if marker := doctorPatientMap(loadRecordingAnalysisResult(t, env.pool, 900005)["doctor_patient_analysis"]); doctorPatientString(marker["status"]) != "completed" {
		t.Fatalf("restored result marker = %#v", marker)
	}

	// 明确路由到 doctor 管线的录音：自动入队/非 force 分析都不碰，避免改写别的管线结果。
	env.insertRecording(t, 900006)
	if _, err := env.pool.Exec(env.ctx, `UPDATE recordings SET resolved_pipeline_code = 'doctor' WHERE id = 900006`); err != nil {
		t.Fatalf("set doctor pipeline: %v", err)
	}
	callsBeforeGuard := llm.callCount()
	if queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900006, false); err != nil || queued {
		t.Fatalf("doctor pipeline enqueue = %v, %v", queued, err)
	}
	guardOutcome, err := h.RunDoctorPatientAnalysis(env.ctx, 777, 900006, false)
	if err != nil {
		t.Fatalf("doctor pipeline Run: %v", err)
	}
	if guardOutcome.Status != "skipped" || llm.callCount() != callsBeforeGuard {
		t.Fatalf("doctor pipeline should be untouched: outcome=%#v calls=%#v", guardOutcome, llm.callsSnapshot()[callsBeforeGuard:])
	}

	// 任务入队幂等 + 完成态不被普通触发重置。
	env.insertRecording(t, 900004)
	queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900004, false)
	if err != nil || !queued {
		t.Fatalf("first enqueue = %v, %v", queued, err)
	}
	if queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900004, false); err != nil || queued {
		t.Fatalf("duplicate enqueue = %v, %v", queued, err)
	}
	var jobCount int
	if err := env.pool.QueryRow(env.ctx, `SELECT count(*) FROM emr_doctor_patient_jobs WHERE recording_id = 900004`).Scan(&jobCount); err != nil || jobCount != 1 {
		t.Fatalf("job rows = %d, err=%v", jobCount, err)
	}
	// 先写入一个完整结果，再标记任务 completed：普通触发因结果完整保持完成态。
	if _, err := env.pool.Exec(env.ctx, `
		UPDATE recordings
		SET analysis_result = (SELECT analysis_result FROM recordings WHERE id = 900005)
		WHERE id = 900004
	`); err != nil {
		t.Fatalf("copy complete result to 900004: %v", err)
	}
	if _, err := env.pool.Exec(env.ctx, `UPDATE emr_doctor_patient_jobs SET status='completed' WHERE recording_id = 900004`); err != nil {
		t.Fatalf("mark job completed: %v", err)
	}
	if queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900004, false); err != nil || queued {
		t.Fatalf("completed job requeued without force: %v, %v", queued, err)
	}
	if queued, err := h.enqueueDoctorPatientAnalysis(env.ctx, 777, 900004, true); err != nil || !queued {
		t.Fatalf("completed job force requeue: %v, %v", queued, err)
	}
}
