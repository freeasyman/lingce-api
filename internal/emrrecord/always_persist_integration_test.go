package emrrecord

// 真实 PostgreSQL 集成测试：创始人原则「接诊过就必须留档」。
//
// 运行方式：
//   EMR_ALWAYS_PERSIST_TEST_DATABASE_URL='postgresql://user:pass@127.0.0.1:5432/lingce_dev?sslmode=disable' \
//     go test ./internal/emrrecord -run 'TestAlwaysPersist|TestGenerationLogsAppend' -count=1 -v
//
// 测试只创建/删除自己的临时 schema，不读写 public 业务数据；模板、提示词、
// 模型配置都在临时 schema 内创建。未设置环境变量时自动跳过。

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

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/internal/emrprocess"
	"github.com/freeasyman/lingce-api/internal/emrtemplate"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	alwaysPersistTenantID   = int64(777)
	alwaysPersistEmployeeID = int64(888)
)

var alwaysPersistTables = []string{
	"tenants", "employees", "institution_employee_roles", "customers", "encounters",
	"emr_templates", "emr_fields", "emr_template_fields", "emr_records",
	"emr_record_snapshots", "emr_process_records", "recording_analysis_prompts",
	"llm_model_configs", "recordings",
}

const alwaysPersistJobTableDDL = `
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
);`

// generationLLMServer 是假网关：测试按用例切换它的 content / HTTP 状态。
type generationLLMServer struct {
	mu      sync.Mutex
	content string
	status  int
}

func (f *generationLLMServer) set(content string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content = content
	f.status = status
}

func (f *generationLLMServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	content, status := f.content, f.status
	f.mu.Unlock()
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	if status != http.StatusOK {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"code":"gateway_down","message":"simulated gateway failure"}}`))
		return
	}
	body, _ := json.Marshal(map[string]any{
		"request_id": "llm-test", "content": content, "provider": "fake", "model_code": "fake-model",
	})
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// idempotentBilling 复用 fakeBilling，但按幂等键去重，模拟真实计费器的幂等语义。
type idempotentBilling struct {
	fakeBilling
	seen map[string]struct{}
}

func newIdempotentBilling() *idempotentBilling {
	return &idempotentBilling{seen: map[string]struct{}{}}
}

func (f *idempotentBilling) Deduct(ctx context.Context, input billing.DeductInput) (*billing.DeductResult, error) {
	if _, exists := f.seen[input.IdempotencyKey]; exists {
		return nil, billing.ErrAlreadyDeducted
	}
	f.seen[input.IdempotencyKey] = struct{}{}
	return f.fakeBilling.Deduct(ctx, input)
}

func (f *idempotentBilling) IsDeducted(_ context.Context, _ int64, idempotencyKey string) (bool, error) {
	_, exists := f.seen[idempotencyKey]
	return exists, nil
}

type alwaysPersistEnv struct {
	ctx          context.Context
	pool         *pgxpool.Pool
	adminPool    *pgxpool.Pool
	schema       string
	store        *Store
	process      *emrprocess.Service
	service      *Service
	handler      *InternalHandler
	llm          *generationLLMServer
	billing      *idempotentBilling
	templateID   string
	debugLogPath string
	betaLogPath  string
}

func newAlwaysPersistEnv(t *testing.T) *alwaysPersistEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("EMR_ALWAYS_PERSIST_TEST_DATABASE_URL"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if dsn == "" {
		t.Skip("set EMR_ALWAYS_PERSIST_TEST_DATABASE_URL (or TEST_DATABASE_URL) for PostgreSQL integration tests")
	}
	ctx := context.Background()
	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect integration database: %v", err)
	}
	t.Cleanup(adminPool.Close)
	schema := fmt.Sprintf("emr_persist_test_%d", time.Now().UnixNano())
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
	for _, table := range alwaysPersistTables {
		stmt := fmt.Sprintf("CREATE TABLE %s.%s (LIKE public.%s INCLUDING ALL)", quotedSchema, table, table)
		if _, err := adminPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("clone table %s: %v", table, err)
		}
	}
	if _, err := adminPool.Exec(ctx, "SET search_path TO "+quotedSchema+", public; "+alwaysPersistJobTableDDL); err != nil {
		t.Fatalf("create doctor patient jobs table: %v", err)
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
	t.Cleanup(pool.Close)

	env := &alwaysPersistEnv{
		ctx: ctx, pool: pool, adminPool: adminPool, schema: schema,
		store: NewStore(pool), process: emrprocess.NewService(emrprocess.NewStore(pool)),
	}
	env.seed(t)
	env.service = NewService(env.store, env.process)

	llm := &generationLLMServer{}
	server := httptest.NewServer(llm)
	t.Cleanup(server.Close)
	env.llm = llm

	logDir := t.TempDir()
	t.Setenv("LINGCE_EMR_DEBUG_DIR", logDir)
	env.handler = NewInternalHandler(pool, llmgateway.NewClient(server.URL, "test"), env.process)
	env.billing = newIdempotentBilling()
	env.handler.billing = env.billing
	env.debugLogPath = env.handler.logPath
	env.betaLogPath = env.handler.betaLogPath

	return env
}

func (e *alwaysPersistEnv) seed(t *testing.T) {
	t.Helper()
	ctx := e.ctx
	if _, err := e.pool.Exec(ctx, `INSERT INTO tenants (id, name, code) VALUES ($1, 'EMR 留档集成测试', 'EMR-PERSIST-TEST')`, alwaysPersistTenantID); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO employees (id, tenant_id, name, phone, password_hash, full_name, medical_department_code)
		VALUES ($1, $2, '张医生', '', '', '张医生', 'internal_medicine')
	`, alwaysPersistEmployeeID, alwaysPersistTenantID); err != nil {
		t.Fatalf("seed employee: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO institution_employee_roles (tenant_id, employee_id, role_id, role_code)
		VALUES ($1, $2, 0, 'doctor')
	`, alwaysPersistTenantID, alwaysPersistEmployeeID); err != nil {
		t.Fatalf("seed employee role: %v", err)
	}
	if err := e.pool.QueryRow(ctx, `
		INSERT INTO emr_templates (tenant_id, code, name, version_no, document_type, visit_type, status, is_current)
		VALUES ($1, 'internal_medicine', '全科门诊病历', '1.0', '门诊病历', '初诊', 'published', true)
		RETURNING id
	`, alwaysPersistTenantID).Scan(&e.templateID); err != nil {
		t.Fatalf("seed template: %v", err)
	}
	type fieldSeed struct {
		code         string
		name         string
		category     string
		inputType    string
		structure    string
		displayOrder int
		isRequired   bool
	}
	fields := []fieldSeed{
		{code: "chief_complaint", name: "主诉", category: "病史", inputType: "长文本", structure: "{}", displayOrder: 1, isRequired: true},
		{code: "diagnosis", name: "西医诊断", category: "医疗判断", inputType: "结构化内容", structure: `{"items": ["diagnosis_name", "icd10_code", "basis"]}`, displayOrder: 2, isRequired: true},
		{code: "surgery_injury_site", name: "受伤/发病部位", category: "病史", inputType: "长文本", structure: "{}", displayOrder: 3, isRequired: false},
	}
	for _, field := range fields {
		var fieldID string
		if err := e.pool.QueryRow(ctx, `
			INSERT INTO emr_fields (tenant_id, code, name, content_category, input_type, structure_json)
			VALUES (0, $1, $2, $3, $4, $5::jsonb)
			RETURNING id
		`, field.code, field.name, field.category, field.inputType, field.structure).Scan(&fieldID); err != nil {
			t.Fatalf("seed field %s: %v", field.code, err)
		}
		if _, err := e.pool.Exec(ctx, `
			INSERT INTO emr_template_fields (tenant_id, template_id, field_id, display_order, is_visible, is_required)
			VALUES (0, $1, $2, $3, true, $4)
		`, e.templateID, fieldID, field.displayOrder, field.isRequired); err != nil {
			t.Fatalf("seed template field %s: %v", field.code, err)
		}
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO recording_analysis_prompts
			(id, code, name, category, system_prompt, user_prompt_template, version, is_active, usage_count)
		VALUES (999901, 'emr_working_draft_generation_v1', '病历生成', 'emr',
		        '你是病历生成助手，只返回 JSON。', '{{template_fields}}', '1', true, 0)
	`); err != nil {
		t.Fatalf("seed generation prompt: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO llm_model_configs (id, tenant_id, function_type, provider, model_code, is_active, is_default, model_params)
		VALUES (999901, $1, 'emr_candidate_generation', 'fake', 'fake-model', true, true, '{}'::json)
	`, alwaysPersistTenantID); err != nil {
		t.Fatalf("seed model config: %v", err)
	}
}

func (e *alwaysPersistEnv) payload(encounterID int64) EmrWorkerRequest {
	return EmrWorkerRequest{
		TenantID: alwaysPersistTenantID, RecordingID: encounterID + 100000, EncounterID: encounterID,
		EmployeeID: alwaysPersistEmployeeID, CustomerID: 0, CustomerName: "张三", DoctorName: "张医生",
		BusinessScope: "doctor", RoleCode: "doctor", RecordedAt: "2026-12-26T10:00:00+08:00",
		CleanedTranscript: "医生：哪里不舒服？患者：咳嗽三天。",
		PatientSnapshot:   map[string]any{"name": "张三"},
	}
}

func (e *alwaysPersistEnv) generate(t *testing.T, encounterID int64) (int, map[string]any) {
	t.Helper()
	body, err := json.Marshal(e.payload(encounterID))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/internal/emr/records/generate", strings.NewReader(string(body)))
	response := httptest.NewRecorder()
	e.handler.Generate(response, request)
	payload := map[string]any{}
	if response.Body.Len() > 0 {
		_ = json.Unmarshal(response.Body.Bytes(), &payload)
	}
	return response.Code, payload
}

func generationContent(chief string, diagnosisName string, surgerySite string, includeSurgery bool) string {
	working := map[string]any{
		"chief_complaint": chief,
		"diagnosis": map[string]any{
			"diagnosis_name": diagnosisName, "icd10_code": "", "basis": "主诉",
		},
	}
	if includeSurgery {
		working["surgery_injury_site"] = surgerySite
	}
	body, _ := json.Marshal(map[string]any{"working_content": working, "unresolved_items": []any{}})
	return string(body)
}

func TestAlwaysPersistGenerateIntegration(t *testing.T) {
	env := newAlwaysPersistEnv(t)
	cases := []struct {
		name           string
		content        string
		gatewayStatus  int
		wantStatus     string
		wantRecordStat string
		wantIssueField string
		wantIssueType  string
	}{
		{
			name:           "missing optional field",
			content:        generationContent("咳嗽", "急性支气管炎", "", false),
			wantStatus:     GenerationStatusIncomplete,
			wantRecordStat: "需补全",
			wantIssueField: "surgery_injury_site",
			wantIssueType:  GenerationIssueMissingOptional,
		},
		{
			name:           "missing required field",
			content:        `{"working_content":{"surgery_injury_site":"膝关节","diagnosis":{"diagnosis_name":"膝关节痛","icd10_code":"M25.9","basis":"主诉"}},"unresolved_items":[]}`,
			wantStatus:     GenerationStatusIncomplete,
			wantRecordStat: "需补全",
			wantIssueField: "chief_complaint",
			wantIssueType:  GenerationIssueMissingRequired,
		},
		{
			name:           "non JSON response",
			content:        "医生：哪里不舒服？患者：咳嗽三天。",
			wantStatus:     GenerationStatusFailed,
			wantRecordStat: "需补全",
			wantIssueType:  GenerationIssueUnparseable,
		},
		{
			name:           "empty response",
			content:        "   ",
			wantStatus:     GenerationStatusFailed,
			wantRecordStat: "需补全",
			wantIssueType:  GenerationIssueUnparseable,
		},
		{
			name:           "gateway failure",
			content:        "",
			gatewayStatus:  http.StatusInternalServerError,
			wantStatus:     GenerationStatusFailed,
			wantRecordStat: "需补全",
			wantIssueType:  GenerationIssueLLMFailed,
		},
		{
			name:           "valid generation",
			content:        generationContent("咳嗽", "急性支气管炎", "咽喉", true),
			wantStatus:     GenerationStatusValid,
			wantRecordStat: "草稿",
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.gatewayStatus
			if status == 0 {
				status = http.StatusOK
			}
			env.llm.set(tc.content, status)
			encounterID := int64(500000 + index)
			beforeDeductions := len(env.billing.deductions)
			httpStatus, payload := env.generate(t, encounterID)
			if httpStatus != http.StatusOK {
				t.Fatalf("HTTP status = %d, want 200; body=%#v", httpStatus, payload)
			}
			recordID, _ := payload["record_id"].(string)
			if strings.TrimSpace(recordID) == "" {
				t.Fatalf("response has no record_id: %#v", payload)
			}
			if got, _ := payload["generation_status"].(string); got != tc.wantStatus {
				t.Fatalf("response generation_status = %q, want %q", got, tc.wantStatus)
			}
			record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
			if err != nil || record == nil {
				t.Fatalf("load record: %v", err)
			}
			if record.GenerationStatus != tc.wantStatus {
				t.Fatalf("stored generation_status = %q, want %q", record.GenerationStatus, tc.wantStatus)
			}
			if record.Status != tc.wantRecordStat {
				t.Fatalf("stored status = %q, want %q", record.Status, tc.wantRecordStat)
			}
			for _, code := range []string{"chief_complaint", "diagnosis", "surgery_injury_site"} {
				if _, ok := record.WorkingContent[code]; !ok {
					t.Fatalf("record is missing placeholder field %s: %#v", code, record.WorkingContent)
				}
			}
			if tc.wantIssueField != "" {
				if !hasGenerationIssue(record.GenerationIssues, func(issue GenerationIssue) bool {
					return issue.FieldCode == tc.wantIssueField && issue.Type == tc.wantIssueType
				}) {
					t.Fatalf("missing expected issue field=%q type=%q in %#v", tc.wantIssueField, tc.wantIssueType, record.GenerationIssues)
				}
			}
			if tc.wantStatus == GenerationStatusFailed {
				if strings.TrimSpace(record.GenerationFailureReason) == "" {
					t.Fatal("failed generation must persist failure reason")
				}
				if record.WorkingContent["chief_complaint"] != "" {
					t.Fatalf("placeholder chief_complaint = %#v, want empty", record.WorkingContent["chief_complaint"])
				}
				if !hasGenerationIssue(record.GenerationIssues, func(issue GenerationIssue) bool { return issue.Type == tc.wantIssueType }) {
					t.Fatalf("expected failure issue type %q, got %#v", tc.wantIssueType, record.GenerationIssues)
				}
			}
			// 只要落库（包括生成失败占位）就扣 1 人次。
			if got := len(env.billing.deductions) - beforeDeductions; got != 1 {
				t.Fatalf("deductions = %d, want 1", got)
			}
			// 失败原因与问题清单必须能从操作日志追到。
			processes, err := env.process.List(env.ctx, alwaysPersistTenantID, recordID)
			if err != nil {
				t.Fatalf("list process records: %v", err)
			}
			wantActionResult := "成功"
			if tc.wantStatus == GenerationStatusFailed {
				wantActionResult = "失败"
			}
			foundProcess := false
			for _, item := range processes {
				if item.ActionType != "导入" || item.ActionResult != wantActionResult {
					continue
				}
				foundProcess = true
				if item.OutputInfo["generation_status"] != tc.wantStatus {
					t.Fatalf("process output generation_status = %#v, want %q", item.OutputInfo["generation_status"], tc.wantStatus)
				}
				if tc.wantStatus == GenerationStatusFailed {
					if strings.TrimSpace(item.FailureReason) == "" {
						t.Fatal("failed process record must carry failure_reason")
					}
					rawIssues, _ := item.OutputInfo["generation_issues"].([]any)
					if len(rawIssues) == 0 {
						t.Fatalf("failed process record must carry issue list: %#v", item.OutputInfo)
					}
				}
			}
			if !foundProcess {
				t.Fatalf("expected %s import process record for %s, got %#v", wantActionResult, tc.name, processes)
			}
		})
	}

	// 同一病历重复生成：幂等键 emr:record:<id>:draft 命中，不重复扣量。
	t.Run("repeat generation is idempotent", func(t *testing.T) {
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "咽喉", true), http.StatusOK)
		const encounterID = int64(600001)
		before := len(env.billing.deductions)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("first generation status = %d", status)
		}
		firstRecordID, _ := payload["record_id"].(string)
		if got := len(env.billing.deductions) - before; got != 1 {
			t.Fatalf("first generation deductions = %d, want 1", got)
		}
		status, payload = env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("repeat generation status = %d", status)
		}
		if repeatRecordID, _ := payload["record_id"].(string); repeatRecordID != firstRecordID {
			t.Fatalf("repeat generation created another record: %q -> %q", firstRecordID, repeatRecordID)
		}
		if got := len(env.billing.deductions) - before; got != 1 {
			t.Fatalf("repeat generation deductions = %d, want 1 (idempotent)", got)
		}
	})

	// 重新生成失败时，已有病历正文不能被空占位覆盖，但生成失败状态要落库。
	t.Run("failed regeneration preserves existing content", func(t *testing.T) {
		const encounterID = int64(600002)
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "咽喉", true), http.StatusOK)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("initial generation status = %d", status)
		}
		recordID, _ := payload["record_id"].(string)
		env.llm.set("not-json", http.StatusOK)
		beforeDeductions := len(env.billing.deductions)
		status, payload = env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("failed regeneration status = %d", status)
		}
		record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil || record == nil {
			t.Fatalf("load record: %v", err)
		}
		if record.GenerationStatus != GenerationStatusFailed {
			t.Fatalf("generation_status = %q, want %q", record.GenerationStatus, GenerationStatusFailed)
		}
		if record.WorkingContent["chief_complaint"] != "咳嗽" {
			t.Fatalf("existing content was overwritten: %#v", record.WorkingContent)
		}
		if got := len(env.billing.deductions) - beforeDeductions; got != 0 {
			t.Fatalf("failed regeneration deducted %d times, want 0 (already charged)", got)
		}
	})

	// 重新生成结果「需补全」时，如果已有正文，不能把更少的内容写回。
	t.Run("incomplete regeneration preserves existing content", func(t *testing.T) {
		const encounterID = int64(600003)
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "咽喉", true), http.StatusOK)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("initial generation status = %d", status)
		}
		recordID, _ := payload["record_id"].(string)
		beforeDeductions := len(env.billing.deductions)
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "", false), http.StatusOK)
		status, payload = env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("incomplete regeneration status = %d; payload=%#v", status, payload)
		}
		record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil || record == nil {
			t.Fatalf("load record: %v", err)
		}
		if record.WorkingContent["chief_complaint"] != "咳嗽" || record.WorkingContent["surgery_injury_site"] != "咽喉" {
			t.Fatalf("existing content was overwritten: %#v", record.WorkingContent)
		}
		if record.GenerationStatus != GenerationStatusIncomplete {
			t.Fatalf("generation_status = %q, want %q", record.GenerationStatus, GenerationStatusIncomplete)
		}
		if !hasGenerationIssue(record.GenerationIssues, func(issue GenerationIssue) bool {
			return issue.FieldCode == "surgery_injury_site" && issue.Type == GenerationIssueMissingOptional
		}) {
			t.Fatalf("missing new issue list after preserved regeneration: %#v", record.GenerationIssues)
		}
		if got, _ := payload["content_preserved"].(bool); !got {
			t.Fatalf("response content_preserved = %#v, want true", payload["content_preserved"])
		}
		if got := len(env.billing.deductions) - beforeDeductions; got != 0 {
			t.Fatalf("preserved regeneration deducted %d times, want 0", got)
		}
		processes, err := env.process.List(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil {
			t.Fatalf("list process records: %v", err)
		}
		foundPreserved := false
		for _, item := range processes {
			if item.OutputInfo["content_preserved"] == true && item.OutputInfo["generation_status"] == GenerationStatusIncomplete {
				foundPreserved = true
				if item.ActionNote == "" || !strings.Contains(item.ActionNote, "保留原病历正文") {
					t.Fatalf("process action note = %q, want preserved-content explanation", item.ActionNote)
				}
			}
		}
		if !foundPreserved {
			t.Fatalf("missing content_preserved process record: %#v", processes)
		}
	})

	// 已有正文且本次结果「合格」：保持原行为，正常覆盖。
	t.Run("valid regeneration still overwrites existing content", func(t *testing.T) {
		const encounterID = int64(600004)
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "咽喉", true), http.StatusOK)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("initial generation status = %d", status)
		}
		recordID, _ := payload["record_id"].(string)
		env.llm.set(generationContent("发热", "肺炎", "肺部", true), http.StatusOK)
		status, payload = env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("valid regeneration status = %d", status)
		}
		record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil || record == nil {
			t.Fatalf("load record: %v", err)
		}
		if record.WorkingContent["chief_complaint"] != "发热" || record.WorkingContent["surgery_injury_site"] != "肺部" {
			t.Fatalf("valid regeneration did not overwrite content: %#v", record.WorkingContent)
		}
		if record.GenerationStatus != GenerationStatusValid {
			t.Fatalf("generation_status = %q, want %q", record.GenerationStatus, GenerationStatusValid)
		}
		if got, _ := payload["content_preserved"].(bool); got {
			t.Fatalf("response content_preserved = %#v, want false", payload["content_preserved"])
		}
	})

	// 无正文（空占位草稿）时仍需按原逻辑写入；占位不算已有正文。
	t.Run("placeholder draft is not treated as existing content", func(t *testing.T) {
		const encounterID = int64(600005)
		env.llm.set("not-json", http.StatusOK)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("placeholder generation status = %d", status)
		}
		recordID, _ := payload["record_id"].(string)
		placeholder, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil || placeholder == nil {
			t.Fatalf("load placeholder record: %v", err)
		}
		if placeholder.GenerationStatus != GenerationStatusFailed {
			t.Fatalf("placeholder generation_status = %q, want %q", placeholder.GenerationStatus, GenerationStatusFailed)
		}
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "", false), http.StatusOK)
		status, payload = env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("incomplete regeneration over placeholder status = %d", status)
		}
		record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
		if err != nil || record == nil {
			t.Fatalf("load record: %v", err)
		}
		if record.WorkingContent["chief_complaint"] != "咳嗽" {
			t.Fatalf("incomplete result was not written over placeholder: %#v", record.WorkingContent)
		}
		if got, _ := payload["content_preserved"].(bool); got {
			t.Fatalf("response content_preserved = %#v, want false", payload["content_preserved"])
		}
	})

	// 已有正文但该病历尚未扣过（例如非生成链路创建）时，保留正文的重新生成
	// 也不能产生扣量。
	t.Run("preserved regeneration skips charge for uncharged contentful record", func(t *testing.T) {
		const encounterID = int64(600006)
		detail, err := env.store.GetPublishedTemplateVersion(env.ctx, alwaysPersistTenantID, env.templateID)
		if err != nil || detail == nil {
			t.Fatalf("load template version: %v", err)
		}
		outcome, err := env.store.SaveGeneratedWorkingDraft(env.ctx, alwaysPersistTenantID, GeneratedWorkingDraftRequest{
			EncounterID:     encounterID,
			PatientSnapshot: map[string]any{"name": "张三"},
			TemplateID:      env.templateID,
			DocumentType:    "门诊病历",
			VisitType:       "初诊",
			DoctorID:        alwaysPersistEmployeeID,
			StartedAt:       time.Now(),
			EncounterContext: map[string]any{
				"tenant_id": alwaysPersistTenantID, "encounter_id": encounterID,
				"employee_id": alwaysPersistEmployeeID, "medical_department_code": "internal_medicine",
			},
			SourceReferences: map[string]any{"source_kind": "test"},
			Content: map[string]any{
				"chief_complaint":     "咳嗽",
				"diagnosis":           map[string]any{"diagnosis_name": "急性支气管炎", "icd10_code": "", "basis": "主诉"},
				"surgery_injury_site": "咽喉",
			},
			GenerationStatus: GenerationStatusValid,
			CreatedBy:        alwaysPersistEmployeeID,
		})
		if err != nil || outcome == nil || outcome.Record == nil {
			t.Fatalf("seed contentful record: %v", err)
		}
		beforeDeductions := len(env.billing.deductions)
		env.llm.set(generationContent("咳嗽", "急性支气管炎", "", false), http.StatusOK)
		status, payload := env.generate(t, encounterID)
		if status != http.StatusOK {
			t.Fatalf("preserved regeneration status = %d; payload=%#v", status, payload)
		}
		record, err := env.store.Get(env.ctx, alwaysPersistTenantID, outcome.Record.ID)
		if err != nil || record == nil {
			t.Fatalf("load record: %v", err)
		}
		if record.WorkingContent["surgery_injury_site"] != "咽喉" {
			t.Fatalf("seed content was overwritten: %#v", record.WorkingContent)
		}
		if got, _ := payload["content_preserved"].(bool); !got {
			t.Fatalf("response content_preserved = %#v, want true", payload["content_preserved"])
		}
		if got := len(env.billing.deductions) - beforeDeductions; got != 0 {
			t.Fatalf("preserved regeneration charged %d times for uncharged record, want 0", got)
		}

		// 用户详情页走的是 RunRegeneration，同样要返回 content_preserved 且不覆盖正文。
		result, err := env.handler.RunRegeneration(env.ctx, env.payload(encounterID))
		if err != nil {
			t.Fatalf("RunRegeneration: %v", err)
		}
		if got, _ := result["content_preserved"].(bool); !got {
			t.Fatalf("RunRegeneration content_preserved = %#v, want true", result["content_preserved"])
		}
		if got, _ := result["generation_status"].(string); got != GenerationStatusIncomplete {
			t.Fatalf("RunRegeneration generation_status = %q, want %q", got, GenerationStatusIncomplete)
		}
		runRecord, err := env.store.Get(env.ctx, alwaysPersistTenantID, outcome.Record.ID)
		if err != nil || runRecord == nil {
			t.Fatalf("load record after RunRegeneration: %v", err)
		}
		if runRecord.WorkingContent["surgery_injury_site"] != "咽喉" {
			t.Fatalf("RunRegeneration overwrote content: %#v", runRecord.WorkingContent)
		}
		if got := len(env.billing.deductions) - beforeDeductions; got != 0 {
			t.Fatalf("RunRegeneration charged %d times, want 0", got)
		}
	})

	// 调试日志改为追加写：多次生成必须全部保留，失败时的缺失/非法栏位清单要完整写入。
	debugLog, err := os.ReadFile(env.debugLogPath)
	if err != nil {
		t.Fatalf("read debug log: %v", err)
	}
	if count := strings.Count(string(debugLog), "REQUEST:"); count < 2 {
		t.Fatalf("debug log was overwritten (REQUEST count=%d)", count)
	}
	if !strings.Contains(string(debugLog), "surgery_injury_site") {
		t.Fatal("debug log must record missing field names")
	}
}

func TestAlwaysPersistModelConfigFailureCreatesPlaceholder(t *testing.T) {
	env := newAlwaysPersistEnv(t)
	if _, err := env.pool.Exec(env.ctx, `UPDATE llm_model_configs SET is_active = false WHERE tenant_id = $1`, alwaysPersistTenantID); err != nil {
		t.Fatalf("disable model config: %v", err)
	}
	encounterID := int64(600030)
	status, payload := env.generate(t, encounterID)
	if status != http.StatusOK {
		t.Fatalf("HTTP status = %d, want 200; payload=%#v", status, payload)
	}
	recordID, _ := payload["record_id"].(string)
	record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
	if err != nil || record == nil {
		t.Fatalf("load record: %v", err)
	}
	if record.GenerationStatus != GenerationStatusFailed {
		t.Fatalf("generation_status = %q, want %q", record.GenerationStatus, GenerationStatusFailed)
	}
	if !strings.Contains(record.GenerationFailureReason, "加载电子病历模型配置失败") {
		t.Fatalf("failure reason = %q", record.GenerationFailureReason)
	}
	if _, ok := record.WorkingContent["chief_complaint"]; !ok {
		t.Fatalf("placeholder missing chief_complaint: %#v", record.WorkingContent)
	}
	if len(env.billing.deductions) != 1 {
		t.Fatalf("deductions = %d, want 1", len(env.billing.deductions))
	}
}

func TestAlwaysPersistWriteFailureDoesNotCharge(t *testing.T) {
	env := newAlwaysPersistEnv(t)
	detail, err := env.store.GetPublishedTemplateVersion(env.ctx, alwaysPersistTenantID, env.templateID)
	if err != nil || detail == nil {
		t.Fatalf("load template version: %v", err)
	}
	badVersion := *detail.Version
	badVersion.DocumentType = "非法文书类型"
	prepared := &preparedPrompt{
		Employee: map[string]any{"medical_department_code": "internal_medicine"},
		Template: &emrtemplate.PublishedVersionDetail{Version: &badVersion, Sections: detail.Sections},
	}
	result := &emrGenerationResult{
		Status:         GenerationStatusFailed,
		WorkingContent: placeholderGenerationContent(prepared.Template),
		Issues:         []GenerationIssue{{Type: GenerationIssueLLMFailed, Severity: GenerationIssueSeverityBlocking, Message: "模拟写库失败"}},
	}
	handler := &InternalHandler{pool: env.pool, recordStore: env.store, billing: env.billing}
	before := len(env.billing.deductions)
	outcome, saveErr := handler.saveAndChargeGeneratedDraft(
		env.ctx, env.payload(600010), "req-write-failure", prepared, nil, nil, result, time.Now(),
	)
	if saveErr == nil {
		t.Fatal("expected write failure")
	}
	if outcome != nil {
		t.Fatalf("write failure must not return an outcome: %#v", outcome)
	}
	if got := len(env.billing.deductions) - before; got != 0 {
		t.Fatalf("write failure deducted %d times, want 0", got)
	}
	recordID, err := env.store.FindIDByEncounter(env.ctx, alwaysPersistTenantID, 600010)
	if err != nil {
		t.Fatalf("find record: %v", err)
	}
	if recordID != "" {
		t.Fatalf("write failure left record %s", recordID)
	}
}

func TestAlwaysPersistIncompleteRecordCanBeEditedAndSubmitted(t *testing.T) {
	env := newAlwaysPersistEnv(t)
	env.llm.set(generationContent("咳嗽", "急性支气管炎", "", false), http.StatusOK)
	const encounterID = int64(600020)
	status, payload := env.generate(t, encounterID)
	if status != http.StatusOK {
		t.Fatalf("generation status = %d; payload=%#v", status, payload)
	}
	recordID, _ := payload["record_id"].(string)
	record, err := env.store.Get(env.ctx, alwaysPersistTenantID, recordID)
	if err != nil || record == nil {
		t.Fatalf("load record: %v", err)
	}
	if record.Status != "需补全" || record.GenerationStatus != GenerationStatusIncomplete {
		t.Fatalf("record status=%q generation_status=%q, want 需补全/需补全", record.Status, record.GenerationStatus)
	}
	content := map[string]any{}
	for key, value := range record.WorkingContent {
		content[key] = value
	}
	content["surgery_injury_site"] = "咽喉"
	if _, err := env.service.AutoSave(env.ctx, alwaysPersistTenantID, alwaysPersistEmployeeID, recordID, content, record.PatientSnapshot); err != nil {
		t.Fatalf("auto save of incomplete record: %v", err)
	}
	if _, err := env.service.ManualSave(env.ctx, alwaysPersistTenantID, alwaysPersistEmployeeID, recordID, ActionRequest{
		Content: content, PatientSnapshot: record.PatientSnapshot, Note: "医生补全受伤/发病部位",
	}); err != nil {
		t.Fatalf("manual save of incomplete record: %v", err)
	}
	updated, err := env.service.Submit(env.ctx, alwaysPersistTenantID, alwaysPersistEmployeeID, recordID, ActionRequest{
		Content: content, PatientSnapshot: record.PatientSnapshot, Note: "医生提交",
	})
	if err != nil {
		t.Fatalf("submit incomplete record: %v", err)
	}
	if updated.Record.Status != "已完成" {
		t.Fatalf("record status after submit = %q, want 已完成", updated.Record.Status)
	}
}

// 单元级验证：两条日志都使用追加写，后一条不能冲掉前一条。
func TestGenerationLogsAppend(t *testing.T) {
	dir := t.TempDir()
	handler := &InternalHandler{
		logPath:     dir + "/emr_worker_debug.log",
		betaLogPath: dir + "/emr_generation_beta.log",
	}
	if err := handler.appendDebugLog(map[string]any{"n": 1}, map[string]any{"r": 1}); err != nil {
		t.Fatal(err)
	}
	if err := handler.appendDebugLog(map[string]any{"n": 2}, map[string]any{"r": 2}); err != nil {
		t.Fatal(err)
	}
	debug, err := os.ReadFile(handler.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(debug), "REQUEST:"); got != 2 {
		t.Fatalf("debug log REQUEST count = %d, want 2", got)
	}
	if err := handler.appendBetaLog(map[string]any{"n": 1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := handler.appendBetaLog(map[string]any{"n": 2}, nil); err != nil {
		t.Fatal(err)
	}
	beta, err := os.ReadFile(handler.betaLogPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(beta), `"n": 1`); got != 1 {
		t.Fatalf("beta log first entry count = %d, want 1", got)
	}
	if got := strings.Count(string(beta), `"n": 2`); got != 1 {
		t.Fatalf("beta log second entry count = %d, want 1", got)
	}
}
