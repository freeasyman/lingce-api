package dealexpert

// 赢客专家新分析成功后「golden_quotes → benchmark_clips pending 候选」的 PostgreSQL 集成测试。
//
// 运行前置：测试库已执行迁移，设置
//
//	GOLDEN_QUOTES_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_dev?sslmode=disable' \
//	  go test ./internal/dealexpert/ -run GoldenQuotes -count=1 -v
//
// 未设置 URL 时跳过，不影响普通 go test ./...。测试只创建/清理自己的独立租户。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/recording"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5/pgxpool"
)

func goldenQuotesTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("GOLDEN_QUOTES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set GOLDEN_QUOTES_TEST_DATABASE_URL to run golden quotes PostgreSQL integration tests")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type fakeGoldenQuotesLLM struct {
	content string
}

func (f *fakeGoldenQuotesLLM) TextInference(_ context.Context, _ llmgateway.TextInferenceRequest) (*llmgateway.TextInferenceResponse, error) {
	return &llmgateway.TextInferenceResponse{Content: f.content}, nil
}

type goldenQuotesFixture struct {
	pool       *pgxpool.Pool
	tenantID   int64
	employeeID int64
}

func newGoldenQuotesFixture(t *testing.T, pool *pgxpool.Pool) *goldenQuotesFixture {
	t.Helper()
	ctx := context.Background()
	code := fmt.Sprintf("golden-quotes-test-%d", time.Now().UnixNano())
	var tenantID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenants (name, code, is_active) VALUES ($1, $2, 1) RETURNING id
	`, "金句测试机构", code).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	f := &goldenQuotesFixture{pool: pool, tenantID: tenantID}
	t.Cleanup(func() { f.cleanupTenant(t, tenantID) })
	phone := fmt.Sprintf("198%08d", time.Now().UnixNano()%100000000)
	if err := pool.QueryRow(ctx, `
		INSERT INTO employees (tenant_id, name, full_name, phone, password_hash, role, is_primary, is_active)
		VALUES ($1, '测试咨询师', '测试咨询师', $2, 'x', 'consultant', false, 1)
		RETURNING id
	`, tenantID, phone).Scan(&f.employeeID); err != nil {
		t.Fatalf("create employee: %v", err)
	}
	return f
}

func (f *goldenQuotesFixture) cleanupTenant(t *testing.T, tenantID int64) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM sales_tasks WHERE tenant_id = $1`,
		`DELETE FROM benchmark_clips WHERE tenant_id = $1`,
		`DELETE FROM consultation_analyses WHERE tenant_id = $1`,
		`DELETE FROM recordings WHERE tenant_id = $1`,
		`DELETE FROM employees WHERE tenant_id = $1`,
		`DELETE FROM tenants WHERE id = $1`,
	} {
		if _, err := f.pool.Exec(ctx, stmt, tenantID); err != nil {
			t.Logf("cleanup golden quotes fixture (%s): %v", stmt, err)
		}
	}
}

func (f *goldenQuotesFixture) addRecording(t *testing.T, recordedAt time.Time) int64 {
	t.Helper()
	legacy, err := json.Marshal(map[string]any{
		"content_seeds": []any{
			map[string]any{
				"type": "golden_quote",
				"key_quotes": []any{
					map[string]any{"text": "旧来源的这句话不该被候选使用", "speaker": "咨询师"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal legacy analysis: %v", err)
	}
	var recordingID int64
	if err := f.pool.QueryRow(context.Background(), `
		INSERT INTO recordings (
			tenant_id, employee_id, file_url, file_name, business_scope,
			transcription_text, analysis_status, analysis_result, recorded_at, created_at, updated_at
		) VALUES ($1, $2, 'https://example.com/golden-quotes-test.m4a', 'golden-quotes-test.m4a', 'consultant',
		          '咨询师：就像上课发呆一样，眼睛保持不动就行。', 'completed', $3::json, $4, NOW(), NOW())
		RETURNING id
	`, f.tenantID, f.employeeID, string(legacy), recordedAt).Scan(&recordingID); err != nil {
		t.Fatalf("create recording: %v", err)
	}
	return recordingID
}

func TestGoldenQuotesAnalysisWritesPendingCandidates(t *testing.T) {
	pool := goldenQuotesTestPool(t)
	ctx := context.Background()

	// Generate 需要提示词库里已存在赢客专家接待记录分析提示词（迁移种子）。
	var promptCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(1) FROM recording_analysis_prompts WHERE code = $1 AND is_active = true
	`, ConsultationAnalysisPromptCode).Scan(&promptCount); err != nil {
		t.Fatalf("check consultation analysis prompt: %v", err)
	}
	if promptCount == 0 {
		t.Skipf("prompt %q not seeded in test database", ConsultationAnalysisPromptCode)
	}

	f := newGoldenQuotesFixture(t, pool)
	recordingID := f.addRecording(t, time.Now())

	analysis := map[string]any{
		"headline":    "新分析",
		"deal_status": "意向明确未成交",
		"golden_quotes": []any{
			map[string]any{
				"topic":           "术中配合",
				"summary":         "用生活化指令替代术语",
				"content_angle":   "把“别动”讲成上课发呆",
				"patient_concern": "怕自己配合不好",
				"stage":           "建立信任",
				"viral_potential": "高",
				"key_quotes": []any{
					map[string]any{"text": "就像上课发呆一样，眼睛保持不动就行", "speaker": "咨询师", "time": "00:01:50"},
				},
			},
		},
	}
	content, err := json.Marshal(analysis)
	if err != nil {
		t.Fatalf("marshal analysis: %v", err)
	}

	gen := &ConsultationAnalysisGenerator{
		pool: pool,
		llm:  &fakeGoldenQuotesLLM{content: string(content)},
	}
	recSvc := recording.NewService(recording.NewStore(pool), nil, "", "", "", "", "", nil, nil)
	gen.SetGoldenQuoteCandidateHook(recSvc.GenerateGoldenQuoteCandidatesForRecording)

	if _, err := gen.Generate(ctx, f.tenantID, recordingID); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	var (
		status, source, clipText, dimension, roleCode, contextText, useWhen, aiComment string
	)
	if err := pool.QueryRow(ctx, `
		SELECT status, source, clip_text, dimension, role_code, context_text, use_when, ai_comment
		FROM benchmark_clips
		WHERE tenant_id = $1 AND recording_id = $2
	`, f.tenantID, recordingID).Scan(&status, &source, &clipText, &dimension, &roleCode, &contextText, &useWhen, &aiComment); err != nil {
		t.Fatalf("query benchmark clip: %v", err)
	}
	if status != "pending" {
		t.Fatalf("status = %q, want pending (new analysis must not auto-accept)", status)
	}
	if source != "auto_v2" || roleCode != "consultant" || dimension != "golden_quote·1" {
		t.Fatalf("metadata = source:%s role:%s dimension:%s, want auto_v2/consultant/golden_quote·1", source, roleCode, dimension)
	}
	if clipText != "就像上课发呆一样，眼睛保持不动就行" {
		t.Fatalf("clip_text = %q, want new analysis golden quote", clipText)
	}
	if contextText != "怕自己配合不好" || useWhen != "建立信任" || aiComment != "用生活化指令替代术语" {
		t.Fatalf("field mapping = context:%q use_when:%q ai_comment:%q", contextText, useWhen, aiComment)
	}

	var acceptedCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(1) FROM benchmark_clips WHERE tenant_id = $1 AND status = 'accepted'
	`, f.tenantID).Scan(&acceptedCount); err != nil {
		t.Fatalf("count accepted clips: %v", err)
	}
	if acceptedCount != 0 {
		t.Fatalf("accepted clips = %d, want 0", acceptedCount)
	}

	// 重复分析同一录音：不重复插入候选。
	if _, err := gen.Generate(ctx, f.tenantID, recordingID); err != nil {
		t.Fatalf("second Generate: %v", err)
	}
	var total int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(1) FROM benchmark_clips WHERE tenant_id = $1
	`, f.tenantID).Scan(&total); err != nil {
		t.Fatalf("count benchmark clips: %v", err)
	}
	if total != 1 {
		t.Fatalf("benchmark clips = %d, want 1 after repeated analysis", total)
	}
}
