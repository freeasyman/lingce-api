package recording

// 标杆话术候选（唯一源 = 赢客专家新分析 golden_quotes）的 PostgreSQL 集成测试。
//
// 运行前置：测试库已执行迁移，设置
//
//	GOLDEN_QUOTES_TEST_DATABASE_URL='postgresql://yiliiang@127.0.0.1:5432/lingce_dev?sslmode=disable' \
//	  go test ./internal/recording/ -run GoldenQuotes -count=1 -v
//
// 未设置 URL 时跳过，不影响普通 go test ./...。测试只创建/清理自己的独立租户。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/jackc/pgx/v5/pgxpool"
)

const goldenQuotesRecordingTestJWTSecret = "golden-clips-test-secret"

func goldenQuotesRecordingTestPool(t *testing.T) *pgxpool.Pool {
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

type goldenQuotesRecordingFixture struct {
	pool       *pgxpool.Pool
	tenantID   int64
	employeeID int64
}

func newGoldenQuotesRecordingFixture(t *testing.T, pool *pgxpool.Pool) *goldenQuotesRecordingFixture {
	t.Helper()
	ctx := context.Background()
	code := fmt.Sprintf("golden-clips-test-%d", time.Now().UnixNano())
	var tenantID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO tenants (name, code, is_active) VALUES ($1, $2, 1) RETURNING id
	`, "标杆话术测试机构", code).Scan(&tenantID); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	f := &goldenQuotesRecordingFixture{pool: pool, tenantID: tenantID}
	t.Cleanup(func() { f.cleanupTenant(t, tenantID) })
	phone := fmt.Sprintf("197%08d", time.Now().UnixNano()%100000000)
	if err := pool.QueryRow(ctx, `
		INSERT INTO employees (tenant_id, name, full_name, phone, password_hash, role, is_primary, is_active)
		VALUES ($1, '测试咨询师', '测试咨询师', $2, 'x', 'consultant', false, 1)
		RETURNING id
	`, tenantID, phone).Scan(&f.employeeID); err != nil {
		t.Fatalf("create employee: %v", err)
	}
	return f
}

func (f *goldenQuotesRecordingFixture) cleanupTenant(t *testing.T, tenantID int64) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		`DELETE FROM benchmark_clips WHERE tenant_id = $1`,
		`DELETE FROM consultation_analyses WHERE tenant_id = $1`,
		`DELETE FROM sales_tasks WHERE tenant_id = $1`,
		`DELETE FROM recordings WHERE tenant_id = $1`,
		`DELETE FROM employees WHERE tenant_id = $1`,
		`DELETE FROM tenants WHERE id = $1`,
	} {
		if _, err := f.pool.Exec(ctx, stmt, tenantID); err != nil {
			t.Logf("cleanup golden clips fixture (%s): %v", stmt, err)
		}
	}
}

func (f *goldenQuotesRecordingFixture) addRecording(t *testing.T, legacy any, recordedAt time.Time) int64 {
	t.Helper()
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy analysis: %v", err)
	}
	var recordingID int64
	if err := f.pool.QueryRow(context.Background(), `
		INSERT INTO recordings (
			tenant_id, employee_id, file_url, file_name, business_scope,
			analysis_status, analysis_result, recorded_at, created_at, updated_at
		) VALUES ($1, $2, 'https://example.com/golden-clips-test.m4a', 'golden-clips-test.m4a', 'consultant',
		          'completed', $3::json, $4, NOW(), NOW())
		RETURNING id
	`, f.tenantID, f.employeeID, string(raw), recordedAt).Scan(&recordingID); err != nil {
		t.Fatalf("create recording: %v", err)
	}
	return recordingID
}

func (f *goldenQuotesRecordingFixture) addAnalysis(t *testing.T, recordingID int64, analysis any) {
	t.Helper()
	raw, err := json.Marshal(analysis)
	if err != nil {
		t.Fatalf("marshal consultation analysis: %v", err)
	}
	if _, err := f.pool.Exec(context.Background(), `
		INSERT INTO consultation_analyses (tenant_id, recording_id, status, analysis, analyzed_at)
		VALUES ($1, $2, 'analyzed', $3::jsonb, NOW())
	`, f.tenantID, recordingID, string(raw)); err != nil {
		t.Fatalf("create consultation analysis: %v", err)
	}
}

// replaceAnalysis 模拟同一录音被重新分析：覆盖既有 consultation_analyses 行。
func (f *goldenQuotesRecordingFixture) replaceAnalysis(t *testing.T, recordingID int64, analysis any) {
	t.Helper()
	raw, err := json.Marshal(analysis)
	if err != nil {
		t.Fatalf("marshal consultation analysis: %v", err)
	}
	if _, err := f.pool.Exec(context.Background(), `
		UPDATE consultation_analyses
		SET status = 'analyzed', analysis = $3::jsonb, analyzed_at = NOW(), updated_at = NOW()
		WHERE tenant_id = $1 AND recording_id = $2
	`, f.tenantID, recordingID, string(raw)); err != nil {
		t.Fatalf("replace consultation analysis: %v", err)
	}
}

// setLegacyAnalysis 模拟历史 A 源产物被删除/停用：清空 content_seeds。
func (f *goldenQuotesRecordingFixture) setLegacyAnalysis(t *testing.T, recordingID int64, legacy any) {
	t.Helper()
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy analysis: %v", err)
	}
	if _, err := f.pool.Exec(context.Background(), `
		UPDATE recordings SET analysis_result = $3::json, updated_at = NOW()
		WHERE tenant_id = $1 AND id = $2
	`, f.tenantID, recordingID, string(raw)); err != nil {
		t.Fatalf("update legacy analysis result: %v", err)
	}
}

// insertClip 直接落一条历史 benchmark_clips 记录，用来验证旧数据不被改动/重建。
func (f *goldenQuotesRecordingFixture) insertClip(t *testing.T, recordingID int64, dimension, clipText, status string) int64 {
	t.Helper()
	var id int64
	if err := f.pool.QueryRow(context.Background(), `
		INSERT INTO benchmark_clips (
			tenant_id, recording_id, employee_id, role_code, dimension, score,
			clip_text, source, status, confidence, created_at, updated_at
		) VALUES ($1, $2, $3, 'consultant', $4, 100, $5, 'auto', $6, 'high', NOW(), NOW())
		RETURNING id
	`, f.tenantID, recordingID, f.employeeID, dimension, clipText, status).Scan(&id); err != nil {
		t.Fatalf("insert benchmark clip: %v", err)
	}
	return id
}

type goldenClipRow struct {
	ID          int64
	RecordingID int64
	Dimension   string
	ClipText    string
	ContextText string
	UseWhen     string
	AIComment   string
	Source      string
	Status      string
	RoleCode    string
}

func (f *goldenQuotesRecordingFixture) listClips(t *testing.T) []goldenClipRow {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT id, recording_id, dimension, clip_text, COALESCE(context_text, ''),
		       COALESCE(use_when, ''), COALESCE(ai_comment, ''), source, status, role_code
		FROM benchmark_clips
		WHERE tenant_id = $1
		ORDER BY id
	`, f.tenantID)
	if err != nil {
		t.Fatalf("list benchmark clips: %v", err)
	}
	defer rows.Close()
	out := make([]goldenClipRow, 0)
	for rows.Next() {
		var row goldenClipRow
		if err := rows.Scan(
			&row.ID, &row.RecordingID, &row.Dimension, &row.ClipText, &row.ContextText,
			&row.UseWhen, &row.AIComment, &row.Source, &row.Status, &row.RoleCode,
		); err != nil {
			t.Fatalf("scan benchmark clip: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate benchmark clips: %v", err)
	}
	return out
}

func legacyGoldenSeed(text string) map[string]any {
	return map[string]any{
		"content_seeds": []any{
			map[string]any{
				"type":            "golden_quote",
				"topic":           "旧产物主题",
				"summary":         "旧产物摘要",
				"content_angle":   "旧产物角度",
				"patient_concern": "旧产物顾虑",
				"stage":           "帮人了解",
				"viral_potential": "中",
				"key_quotes": []any{
					map[string]any{"text": text, "speaker": "咨询师", "time": "00:00:30"},
				},
			},
		},
	}
}

func newGoldenQuote(text, summary, stage string) map[string]any {
	return map[string]any{
		"topic":           "新分析金句主题",
		"summary":         summary,
		"content_angle":   "新分析金句角度",
		"patient_concern": "新分析患者顾虑",
		"stage":           stage,
		"viral_potential": "高",
		"key_quotes": []any{
			map[string]any{"text": text, "speaker": "咨询师", "time": "00:01:50"},
		},
	}
}

func benchmarkClipHandler(svc *Service, secret string) *http.ServeMux {
	h := NewHandler(svc, false, RecordingOSSConfig{})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/recordings/benchmark-clips", middleware.Auth(secret)(http.HandlerFunc(h.ListBenchmarkClips)))
	mux.Handle("/api/v1/recordings/benchmark-clips/{id}/actions/accept", middleware.Auth(secret)(http.HandlerFunc(h.AcceptBenchmarkClip)))
	mux.Handle("/api/v1/recordings/benchmark-clips/{id}/actions/reject", middleware.Auth(secret)(http.HandlerFunc(h.RejectBenchmarkClip)))
	return mux
}

func TestGenerateBenchmarkCandidatesUsesOnlyGoldenQuotesAsPending(t *testing.T) {
	pool := goldenQuotesRecordingTestPool(t)
	f := newGoldenQuotesRecordingFixture(t, pool)
	ctx := context.Background()
	now := time.Now()

	// 有赢客专家新分析 golden_quotes 的录音；旧 A 源 content_seeds 随后删掉，
	// 用来证明候选不再依赖旧产物。
	newRecordingID := f.addRecording(t, legacyGoldenSeed("旧来源的这句话不该再被生成"), now)
	f.addAnalysis(t, newRecordingID, map[string]any{
		"headline": "新分析",
		"golden_quotes": []any{
			newGoldenQuote("就像上课发呆一样，眼睛保持不动就行", "用生活化指令替代术语", "建立信任"),
			newGoldenQuote("高跟鞋和牛仔裤的比喻最容易被记住", "生活化类比更容易记忆", "帮人了解"),
		},
	})
	f.setLegacyAnalysis(t, newRecordingID, map[string]any{"content_seeds": []any{}})

	// 只有旧 worker 产物、没有任何新分析的录音：不再产出候选。
	legacyRecordingID := f.addRecording(t, legacyGoldenSeed("只有旧产物的录音不该产出候选"), now.Add(-time.Hour))

	// 历史 benchmark_clips 数据：必须原样保留。
	historicalRecordingID := f.addRecording(t, map[string]any{}, now.Add(-2*time.Hour))
	historicalClipID := f.insertClip(t, historicalRecordingID, "golden_quote·1", "历史已收录的金句", "accepted")

	svc := &Service{store: &Store{pool: pool}}

	// 候选项查询触发候选生成：必须产出 pending，而不是 accepted。
	created, err := svc.GenerateBenchmarkCandidates(ctx, f.tenantID)
	if err != nil {
		t.Fatalf("GenerateBenchmarkCandidates: %v", err)
	}
	if created != 2 {
		t.Fatalf("created = %d, want 2", created)
	}

	clips := f.listClips(t)
	byRecording := map[int64][]goldenClipRow{}
	for _, clip := range clips {
		byRecording[clip.RecordingID] = append(byRecording[clip.RecordingID], clip)
	}
	newClips := byRecording[newRecordingID]
	if len(newClips) != 2 {
		t.Fatalf("new recording clips = %d, want 2", len(newClips))
	}
	for _, clip := range newClips {
		if clip.Status != "pending" || clip.Source != "auto_v2" || clip.RoleCode != "consultant" {
			t.Fatalf("new clip metadata = %+v, want pending/auto_v2/consultant", clip)
		}
		if clip.ClipText == "旧来源的这句话不该再被生成" {
			t.Fatalf("A 源 content_seeds 仍被读取: %+v", clip)
		}
	}
	if len(byRecording[legacyRecordingID]) != 0 {
		t.Fatalf("legacy recording should not generate candidates: %+v", byRecording[legacyRecordingID])
	}
	if len(byRecording[historicalRecordingID]) != 1 {
		t.Fatalf("historical recording clips = %d, want 1", len(byRecording[historicalRecordingID]))
	}
	historicalClips, ok := byRecording[historicalRecordingID]
	if !ok || len(historicalClips) != 1 {
		t.Fatalf("historical recording clips = %+v, want 1", historicalClips)
	}
	historical := historicalClips[0]
	if historical.ID != historicalClipID || historical.Status != "accepted" || historical.ClipText != "历史已收录的金句" {
		t.Fatalf("historical benchmark_clip changed: %+v", historical)
	}
	// 新分析字段映射到现有列。
	newByDim := map[string]goldenClipRow{}
	for _, clip := range newClips {
		newByDim[clip.Dimension] = clip
	}
	first, ok := newByDim["golden_quote·1"]
	if !ok {
		t.Fatalf("missing dimension golden_quote·1 in %+v", newClips)
	}
	if first.ContextText != "新分析患者顾虑" || first.UseWhen != "建立信任" || first.AIComment != "用生活化指令替代术语" {
		t.Fatalf("field mapping = %+v, want context/use_when/ai_comment from new analysis", first)
	}

	// 重复触发：不重复插入。
	createdAgain, err := svc.GenerateBenchmarkCandidates(ctx, f.tenantID)
	if err != nil {
		t.Fatalf("second GenerateBenchmarkCandidates: %v", err)
	}
	if createdAgain != 0 {
		t.Fatalf("second run created = %d, want 0", createdAgain)
	}

	// 重复分析（同一录音再次产出相同 golden_quotes）：仍不重复插入。
	f.replaceAnalysis(t, newRecordingID, map[string]any{
		"headline": "新分析",
		"golden_quotes": []any{
			newGoldenQuote("就像上课发呆一样，眼睛保持不动就行", "用生活化指令替代术语", "建立信任"),
			newGoldenQuote("高跟鞋和牛仔裤的比喻最容易被记住", "生活化类比更容易记忆", "帮人了解"),
		},
	})
	createdAfterReanalysis, err := svc.GenerateBenchmarkCandidates(ctx, f.tenantID)
	if err != nil {
		t.Fatalf("GenerateBenchmarkCandidates after re-analysis: %v", err)
	}
	if createdAfterReanalysis != 0 {
		t.Fatalf("after re-analysis created = %d, want 0", createdAfterReanalysis)
	}
	if got := len(f.listClips(t)); got != 3 {
		t.Fatalf("total benchmark clips = %d, want 3 (2 new + 1 historical)", got)
	}
}

func TestBenchmarkClipsHTTPCandidateAcceptRejectFlow(t *testing.T) {
	pool := goldenQuotesRecordingTestPool(t)
	f := newGoldenQuotesRecordingFixture(t, pool)
	now := time.Now()

	newRecordingID := f.addRecording(t, legacyGoldenSeed("旧来源的这句话不该再被生成"), now)
	f.addAnalysis(t, newRecordingID, map[string]any{
		"headline": "新分析",
		"golden_quotes": []any{
			newGoldenQuote("就像上课发呆一样，眼睛保持不动就行", "用生活化指令替代术语", "建立信任"),
			newGoldenQuote("高跟鞋和牛仔裤的比喻最容易被记住", "生活化类比更容易记忆", "帮人了解"),
		},
	})

	svc := &Service{store: &Store{pool: pool}}
	mux := benchmarkClipHandler(svc, goldenQuotesRecordingTestJWTSecret)
	token, _, err := auth.GenerateToken(goldenQuotesRecordingTestJWTSecret, 1, auth.UserTypeAdmin, &f.tenantID, 1, 1)
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}
	request := func(method, target string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	tenantQuery := "tenant_id=" + strconv.FormatInt(f.tenantID, 10)

	// 页面金句库读取候选列表（status=pending，默认 auto_generate）：应触发生成并返回 pending 候选。
	rec := request(http.MethodGet, "/api/v1/recordings/benchmark-clips?status=pending&"+tenantQuery)
	if rec.Code != http.StatusOK {
		t.Fatalf("list pending status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var listResp BenchmarkClipListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode pending list: %v (body=%s)", err, rec.Body.String())
	}
	if listResp.Total != 2 || len(listResp.Items) != 2 {
		t.Fatalf("pending list = %d items (total %d), want 2 (body=%s)", len(listResp.Items), listResp.Total, rec.Body.String())
	}
	for _, item := range listResp.Items {
		if item.Status != "pending" {
			t.Fatalf("pending list item status = %q, want pending", item.Status)
		}
	}
	if listResp.Items[0].RecordingID != newRecordingID {
		t.Fatalf("pending item recording_id = %d, want %d", listResp.Items[0].RecordingID, newRecordingID)
	}

	// 人工收录：pending -> accepted。
	acceptedID := listResp.Items[0].ID
	rec = request(http.MethodPost, fmt.Sprintf("/api/v1/recordings/benchmark-clips/%d/actions/accept?%s", acceptedID, tenantQuery))
	if rec.Code != http.StatusOK {
		t.Fatalf("accept status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var accepted BenchmarkClip
	if err := json.Unmarshal(rec.Body.Bytes(), &accepted); err != nil {
		t.Fatalf("decode accepted clip: %v", err)
	}
	if accepted.ID != acceptedID || accepted.Status != "accepted" {
		t.Fatalf("accepted = %+v, want id %d status accepted", accepted, acceptedID)
	}

	// 人工忽略：pending -> rejected。
	rejectedID := listResp.Items[1].ID
	rec = request(http.MethodPost, fmt.Sprintf("/api/v1/recordings/benchmark-clips/%d/actions/reject?%s", rejectedID, tenantQuery))
	if rec.Code != http.StatusOK {
		t.Fatalf("reject status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var rejected BenchmarkClip
	if err := json.Unmarshal(rec.Body.Bytes(), &rejected); err != nil {
		t.Fatalf("decode rejected clip: %v", err)
	}
	if rejected.ID != rejectedID || rejected.Status != "rejected" {
		t.Fatalf("rejected = %+v, want id %d status rejected", rejected, rejectedID)
	}

	// 候选列表清空；已收录进入 accepted，已忽略进入 rejected。
	rec = request(http.MethodGet, "/api/v1/recordings/benchmark-clips?status=pending&"+tenantQuery)
	if rec.Code != http.StatusOK {
		t.Fatalf("list pending after actions status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	listResp = BenchmarkClipListResponse{}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode pending list after actions: %v", err)
	}
	if listResp.Total != 0 {
		t.Fatalf("pending total after accept/reject = %d, want 0", listResp.Total)
	}

	// 再次触发生成不会把 accepted/rejected 重新变回 pending。
	if created, err := svc.GenerateBenchmarkCandidates(context.Background(), f.tenantID); err != nil || created != 0 {
		t.Fatalf("regenerate created=%d err=%v, want 0/nil", created, err)
	}
	clips := f.listClips(t)
	if len(clips) != 2 {
		t.Fatalf("clip count = %d, want 2", len(clips))
	}
	wantStatus := map[int64]string{acceptedID: "accepted", rejectedID: "rejected"}
	for _, clip := range clips {
		if want, ok := wantStatus[clip.ID]; ok {
			if clip.Status != want {
				t.Fatalf("clip %d status = %q, want %q", clip.ID, clip.Status, want)
			}
		}
	}
}

func TestGenerateBenchmarkCandidatesDoesNotRecreateAcceptedOrRejected(t *testing.T) {
	pool := goldenQuotesRecordingTestPool(t)
	f := newGoldenQuotesRecordingFixture(t, pool)
	now := time.Now()

	acceptedRecordingID := f.addRecording(t, map[string]any{}, now)
	f.addAnalysis(t, acceptedRecordingID, map[string]any{
		"headline":      "新分析",
		"golden_quotes": []any{newGoldenQuote("之前已经人工收录的金句不能被重建", "摘要", "建立信任")},
	})
	acceptedID := f.insertClip(t, acceptedRecordingID, "golden_quote·1", "之前已经人工收录的金句不能被重建", "accepted")

	rejectedRecordingID := f.addRecording(t, map[string]any{}, now.Add(-time.Hour))
	f.addAnalysis(t, rejectedRecordingID, map[string]any{
		"headline":      "新分析",
		"golden_quotes": []any{newGoldenQuote("之前已经人工忽略的金句不能被重建", "摘要", "建立信任")},
	})
	rejectedID := f.insertClip(t, rejectedRecordingID, "golden_quote·1", "之前已经人工忽略的金句不能被重建", "rejected")

	svc := &Service{store: &Store{pool: pool}}
	created, err := svc.GenerateBenchmarkCandidates(context.Background(), f.tenantID)
	if err != nil {
		t.Fatalf("GenerateBenchmarkCandidates: %v", err)
	}
	if created != 0 {
		t.Fatalf("created = %d, want 0 (accepted/rejected must not be rebuilt)", created)
	}
	clips := f.listClips(t)
	if len(clips) != 2 {
		t.Fatalf("clip count = %d, want 2", len(clips))
	}
	for _, clip := range clips {
		switch clip.ID {
		case acceptedID:
			if clip.Status != "accepted" || clip.ClipText != "之前已经人工收录的金句不能被重建" {
				t.Fatalf("accepted clip changed: %+v", clip)
			}
		case rejectedID:
			if clip.Status != "rejected" || clip.ClipText != "之前已经人工忽略的金句不能被重建" {
				t.Fatalf("rejected clip changed: %+v", clip)
			}
		default:
			t.Fatalf("unexpected rebuilt clip: %+v", clip)
		}
	}
}

func TestGenerateGoldenQuoteCandidatesForRecordingOnlyTouchesRequestedRecording(t *testing.T) {
	pool := goldenQuotesRecordingTestPool(t)
	f := newGoldenQuotesRecordingFixture(t, pool)
	now := time.Now()

	firstRecordingID := f.addRecording(t, map[string]any{}, now)
	f.addAnalysis(t, firstRecordingID, map[string]any{
		"headline":      "新分析",
		"golden_quotes": []any{newGoldenQuote("第一通录音的金句候选应该生成", "摘要", "建立信任")},
	})
	secondRecordingID := f.addRecording(t, map[string]any{}, now.Add(-time.Hour))
	f.addAnalysis(t, secondRecordingID, map[string]any{
		"headline":      "新分析",
		"golden_quotes": []any{newGoldenQuote("第二通录音的金句候选暂不生成", "摘要", "建立信任")},
	})

	svc := &Service{store: &Store{pool: pool}}
	created, err := svc.GenerateGoldenQuoteCandidatesForRecording(context.Background(), f.tenantID, firstRecordingID)
	if err != nil {
		t.Fatalf("GenerateGoldenQuoteCandidatesForRecording: %v", err)
	}
	if created != 1 {
		t.Fatalf("created = %d, want 1", created)
	}
	clips := f.listClips(t)
	if len(clips) != 1 || clips[0].RecordingID != firstRecordingID || clips[0].Status != "pending" {
		t.Fatalf("clips = %+v, want exactly one pending for recording %d", clips, firstRecordingID)
	}
	createdAgain, err := svc.GenerateGoldenQuoteCandidatesForRecording(context.Background(), f.tenantID, firstRecordingID)
	if err != nil {
		t.Fatalf("second GenerateGoldenQuoteCandidatesForRecording: %v", err)
	}
	if createdAgain != 0 {
		t.Fatalf("second per-recording run created = %d, want 0", createdAgain)
	}
}
