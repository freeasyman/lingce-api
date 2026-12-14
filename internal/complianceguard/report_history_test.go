package complianceguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestComplianceReportHistory 用真实 PostgreSQL 验证历史报告的写入、列表隔离与跨租户下载。
//
// 设置 TEST_DATABASE_URL（或 COMPLIANCE_REPORT_TEST_DATABASE_URL）后运行：
//
//	TEST_DATABASE_URL=postgres://... go test ./internal/complianceguard/ -run Report -count=1
func TestComplianceReportHistory(t *testing.T) {
	url := strings.TrimSpace(os.Getenv("COMPLIANCE_REPORT_TEST_DATABASE_URL"))
	if url == "" {
		url = strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	}
	if url == "" {
		t.Skip("set TEST_DATABASE_URL for PostgreSQL integration tests")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	defer pool.Close()
	service := NewService(pool, nil)

	const tenantA int64 = 990101
	const tenantB int64 = 990102
	cleanup := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM compliance_reports WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
	}
	cleanup()
	defer cleanup()

	docxReal := append([]byte("PK\x03\x04"), bytes.Repeat([]byte("real-docx"), 600)...)
	docxSample := append([]byte("PK\x03\x04"), bytes.Repeat([]byte("sample-docx"), 500)...)

	realID, err := service.SaveComplianceReport(ctx, tenantA, 1, "2026-12", "real", "某某医院合规月度报告", "灵医合规〔2026〕12 号", "合规月度报告-2026-12.docx", docxReal, nil)
	if err != nil {
		t.Fatalf("save real report: %v", err)
	}
	// 确保两次生成时间不同，列表倒序断言稳定。
	time.Sleep(2 * time.Millisecond)
	sampleID, err := service.SaveComplianceReport(ctx, tenantA, 1, "2026-11", "sample", "某某医院合规月度报告（示例）", "灵医合规〔2026〕11 号", "合规月度报告-示例-2026-11.docx", docxSample, nil)
	if err != nil {
		t.Fatalf("save sample report: %v", err)
	}
	if realID == "" || sampleID == "" || realID == sampleID {
		t.Fatalf("unexpected report ids: real=%q sample=%q", realID, sampleID)
	}

	// period/mode 必须按写入值保存，列表按时间倒序且不返回 content。
	list, err := service.ListComplianceReports(ctx, tenantA, "", 1, 20)
	if err != nil {
		t.Fatalf("list tenant A: %v", err)
	}
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("tenant A list = %+v, want 2 items", list)
	}
	if list.Items[0].ID != sampleID || list.Items[0].Mode != "sample" || list.Items[0].Period != "2026-11" {
		t.Fatalf("first item = %+v, want newest sample 2026-11", list.Items[0])
	}
	if list.Items[1].ID != realID || list.Items[1].Mode != "real" || list.Items[1].Period != "2026-12" {
		t.Fatalf("second item = %+v, want real 2026-12", list.Items[1])
	}
	if list.Items[0].Size != int64(len(docxSample)) || list.Items[1].Size != int64(len(docxReal)) {
		t.Fatalf("size = %d/%d, want %d/%d", list.Items[0].Size, list.Items[1].Size, len(docxSample), len(docxReal))
	}

	// period 过滤。
	filtered, err := service.ListComplianceReports(ctx, tenantA, "2026-12", 1, 20)
	if err != nil {
		t.Fatalf("list by period: %v", err)
	}
	if filtered.Total != 1 || filtered.Items[0].ID != realID {
		t.Fatalf("period filter = %+v, want only real report", filtered)
	}

	// 分页。
	paged, err := service.ListComplianceReports(ctx, tenantA, "", 2, 1)
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if paged.Total != 2 || len(paged.Items) != 1 || paged.Items[0].ID != realID {
		t.Fatalf("page 2 = %+v, want second item real report", paged)
	}

	// 列表租户隔离：B 看不到 A 的任何记录。
	listB, err := service.ListComplianceReports(ctx, tenantB, "", 1, 20)
	if err != nil {
		t.Fatalf("list tenant B: %v", err)
	}
	if listB.Total != 0 || len(listB.Items) != 0 {
		t.Fatalf("tenant B list = %+v, want empty", listB)
	}

	// 下载：本租户可读，跨租户 not found。
	content, filename, err := service.GetComplianceReportFile(ctx, tenantA, realID)
	if err != nil {
		t.Fatalf("download tenant A report: %v", err)
	}
	if !bytes.Equal(content, docxReal) || filename != "合规月度报告-2026-12.docx" {
		t.Fatalf("downloaded content/filename mismatch: len=%d filename=%q", len(content), filename)
	}
	if _, _, err := service.GetComplianceReportFile(ctx, tenantB, realID); !errors.Is(err, errComplianceReportNotFound) {
		t.Fatalf("cross-tenant download error = %v, want errComplianceReportNotFound", err)
	}

	// 正文 JSON：本租户可读（旧记录无 report_json → 空 sections），跨租户 not found。
	detail, err := service.GetComplianceReport(ctx, tenantA, realID)
	if err != nil {
		t.Fatalf("get report json tenant A: %v", err)
	}
	if detail.ID != realID || detail.Period != "2026-12" || detail.Mode != "real" || len(detail.Sections) != 0 {
		t.Fatalf("report json detail = %+v, want legacy empty sections", detail)
	}
	if _, err := service.GetComplianceReport(ctx, tenantB, realID); !errors.Is(err, errComplianceReportNotFound) {
		t.Fatalf("cross-tenant report json error = %v, want errComplianceReportNotFound", err)
	}

	// HTTP 层：正式路由未带 token 401；debug 别名跨租户下载 404。
	handler := NewHandler(service)
	handler.SetAppEnv("dev")
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, "compliance-test-secret", "compliance-test-internal-token")

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/reports", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("formal list without token = %d, want 401", recorder.Code)
	}

	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports/"+realID+"/download?tenant_id=990102", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant debug download = %d, want 404; body=%s", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports?tenant_id=990101", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("debug list = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	var payload ComplianceReportList
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode debug list: %v", err)
	}
	if payload.Total != 2 || len(payload.Items) != 2 {
		t.Fatalf("debug list payload = %+v, want 2 items", payload)
	}

	// 正文 JSON 的 debug 别名：本租户 200，跨租户 404。
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports/"+realID+"?tenant_id=990101", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("debug report json = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports/"+realID+"?tenant_id=990102", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant debug report json = %d, want 404; body=%s", recorder.Code, recorder.Body.String())
	}
}
