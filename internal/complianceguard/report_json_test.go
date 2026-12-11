package complianceguard

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/pkg/llmgateway"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestComplianceReportExportStoresReportJSON 用真实 PostgreSQL + 假 LLM 网关验证：
//   - 真实模式导出成功后 report_json 非空且 sections 有内容；
//   - 入库 JSON 与 docx 正文一致（同一份内容，禁用词已归一化）；
//   - 示例模式导出同样落结构化 JSON；
//   - 正文 JSON 读取按租户隔离，跨租户 404。
//
// 设置 TEST_DATABASE_URL（或 COMPLIANCE_REPORT_TEST_DATABASE_URL）后运行。
func TestComplianceReportExportStoresReportJSON(t *testing.T) {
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

	// 假 LLM 网关：直接返回一份固定报告 JSON，段落里故意混入禁用词验证归一化。
	fakeReport := llmReport{
		Title:      "某某医院合规月度报告",
		DocNo:      "灵医合规〔2026〕10 号",
		PeriodLine: "",
		Sections: []ReportSection{
			{
				Heading:    "一、总体情况",
				Paragraphs: []string{"本月共核查接诊 128 次，发现合规问题 12 项，其中重大风险 2 项、一般风险 7 项、培训建议 3 项；存在问题的接诊 9 次，重点行为合规率 92.97%。"},
				Table:      &ReportTable{Columns: []string{"指标", "数值"}, Rows: [][]string{{"核查接诊", "128 次"}, {"发现合规问题", "12 项"}, {"其中重大风险", "2 项"}, {"重点行为合规率", "92.97%"}}},
			},
			{
				Heading:    "二、主要问题",
				Paragraphs: []string{"录音与约谈环节需当面沟通，杜绝短信外联与家机构口径混乱。"},
				Table:      &ReportTable{Columns: []string{"规则", "条数"}, Rows: [][]string{{"无法核验的数据引用", "5"}, {"绝对化表述", "4"}}},
			},
			{Heading: "三、科室分布", Paragraphs: []string{"问题集中在接待中心与医疗部。"}},
		},
	}
	fakeContent, err := json.Marshal(fakeReport)
	if err != nil {
		t.Fatalf("marshal fake report: %v", err)
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inference/text" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"content": string(fakeContent)})
	}))
	defer gateway.Close()

	// 提示词行必须 active；结束后恢复原状（行不存在则删除插入的测试行）。
	var promptActive bool
	err = pool.QueryRow(ctx, `SELECT is_active FROM recording_analysis_prompts WHERE code = $1`, reportPromptCode).Scan(&promptActive)
	promptExists := err == nil
	_, err = pool.Exec(ctx, `
		INSERT INTO recording_analysis_prompts
			(code, name, category, system_prompt, user_prompt_template, output_schema, version, is_active, usage_count)
		VALUES ($1, '合规月度报告测试', 'compliance', 'system', 'user {{report_input_json}}', '{}'::json, 'test-v1', true, 0)
		ON CONFLICT (code) DO UPDATE SET is_active = true
	`, reportPromptCode)
	if err != nil {
		t.Fatalf("upsert report prompt: %v", err)
	}
	defer func() {
		if promptExists {
			_, _ = pool.Exec(ctx, `UPDATE recording_analysis_prompts SET is_active = $1 WHERE code = $2`, promptActive, reportPromptCode)
		} else {
			_, _ = pool.Exec(ctx, `DELETE FROM recording_analysis_prompts WHERE code = $1`, reportPromptCode)
		}
	}()

	service := NewService(pool, llmgateway.NewClient(gateway.URL, "test-key"))
	const tenantA int64 = 990201
	const tenantB int64 = 990202
	cleanup := func() {
		_, _ = pool.Exec(ctx, `DELETE FROM compliance_reports WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
	}
	cleanup()
	defer cleanup()

	in := ReportInput{
		TenantID: tenantA,
		Tenant:   "某某医院",
		Period:   "2026-10",
		Range:    "2026-10-01 至 2026-10-31",
		DocNo:    "灵医合规〔2026〕10 号",
		Org:      "医务科",
		DateLine: "2026年10月31日",
		Stats: ReportStats{
			Recordings:   128,
			Findings:     12,
			Fatal:        2,
			Talk:         7,
			Train:        3,
			WithFindings: 9,
			Compliance:   92.97,
		},
	}

	doc, err := service.ExportMonthlyReportDocument(ctx, in)
	if err != nil {
		t.Fatalf("export real report: %v", err)
	}
	if doc.Mode != "llm" {
		t.Fatalf("export mode = %q, want llm", doc.Mode)
	}
	if len(doc.ReportJSON) == 0 || !json.Valid(doc.ReportJSON) {
		t.Fatalf("report json empty or invalid: %q", string(doc.ReportJSON))
	}

	// 前端导出时 period 传展示串（“2026 年 10 月”），落库应归一化为 YYYY-MM，
	// 保证预览按 period=2026-10 查询历史能命中。
	id, err := service.SaveComplianceReport(ctx, tenantA, 1, "2026 年 10 月", "real", doc.Title, doc.DocNo, "合规月度报告-2026-10.docx", doc.Content, doc.ReportJSON)
	if err != nil {
		t.Fatalf("save real report: %v", err)
	}

	detail, err := service.GetComplianceReport(ctx, tenantA, id)
	if err != nil {
		t.Fatalf("get report json: %v", err)
	}
	if len(detail.Sections) == 0 {
		t.Fatalf("report json sections empty, want content")
	}
	if detail.Period != "2026-10" || detail.Mode != "real" || detail.Title == "" || detail.DocNo == "" {
		t.Fatalf("report json metadata = %+v", detail)
	}
	if detail.PeriodLine == "" || !strings.Contains(detail.PeriodLine, "统计周期") {
		t.Fatalf("report json period_line = %q", detail.PeriodLine)
	}

	// 口径断言：存储 JSON 不出现禁用词。
	for _, sec := range detail.Sections {
		for _, paragraph := range sec.Paragraphs {
			for _, banned := range []string{"录音", "约谈", "家机构", "短信"} {
				if strings.Contains(paragraph, banned) {
					t.Fatalf("banned wording %q in stored paragraph: %q", banned, paragraph)
				}
			}
		}
		if sec.Table != nil {
			for _, row := range sec.Table.Rows {
				for _, cell := range row {
					for _, banned := range []string{"录音", "约谈", "家机构", "短信"} {
						if strings.Contains(cell, banned) {
							t.Fatalf("banned wording %q in stored table cell: %q", banned, cell)
						}
					}
				}
			}
		}
	}

	// docx 与 JSON 同源：document.xml 里必须包含 JSON 段落的归一化文本。
	documentXML := docxDocumentXML(t, doc.Content)
	for _, sec := range detail.Sections {
		for _, paragraph := range sec.Paragraphs {
			if paragraph == "" {
				continue
			}
			if !strings.Contains(documentXML, xmlEsc(paragraph)) {
				t.Fatalf("docx document.xml missing paragraph %q", paragraph)
			}
		}
	}

	// 跨租户读正文 JSON → not found。
	if _, err := service.GetComplianceReport(ctx, tenantB, id); !errors.Is(err, errComplianceReportNotFound) {
		t.Fatalf("cross-tenant report json error = %v, want errComplianceReportNotFound", err)
	}

	// 示例模式：同样落结构化 JSON（脱敏模板），读取 sections 非空。
	maskedIn := in
	maskedIn.Masked = true
	maskedDoc, err := service.ExportMonthlyReportDocument(ctx, maskedIn)
	if err != nil {
		t.Fatalf("export sample report: %v", err)
	}
	if maskedDoc.Mode != "masked" || len(maskedDoc.ReportJSON) == 0 {
		t.Fatalf("sample report json missing: mode=%q json=%q", maskedDoc.Mode, string(maskedDoc.ReportJSON))
	}
	maskedID, err := service.SaveComplianceReport(ctx, tenantA, 1, "2026-10", "sample", maskedDoc.Title, maskedDoc.DocNo, "合规月度报告-示例-2026-10.docx", maskedDoc.Content, maskedDoc.ReportJSON)
	if err != nil {
		t.Fatalf("save sample report: %v", err)
	}
	maskedDetail, err := service.GetComplianceReport(ctx, tenantA, maskedID)
	if err != nil {
		t.Fatalf("get sample report json: %v", err)
	}
	if len(maskedDetail.Sections) == 0 || maskedDetail.Mode != "sample" {
		t.Fatalf("sample report json = %+v, want sections and sample mode", maskedDetail)
	}

	// HTTP 层：debug 别名本租户 200 且返回 sections；跨租户 404。
	handler := NewHandler(service)
	handler.SetAppEnv("dev")
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, "compliance-test-secret", "compliance-test-internal-token")

	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports/"+id+"?tenant_id=990201", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("debug report json = %d, want 200; body=%s", recorder.Code, recorder.Body.String())
	}
	var payload ComplianceReportDetail
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode debug report json: %v", err)
	}
	if len(payload.Sections) == 0 {
		t.Fatalf("debug report json sections empty: %+v", payload)
	}

	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/v1/compliance/debug/reports/"+id+"?tenant_id=990202", nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant debug report json = %d, want 404; body=%s", recorder.Code, recorder.Body.String())
	}
}

// docxDocumentXML 解包 docx 里的 word/document.xml。
func docxDocumentXML(t *testing.T, content []byte) string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatalf("open docx zip: %v", err)
	}
	for _, file := range zr.File {
		if file.Name != "word/document.xml" {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open document.xml: %v", err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read document.xml: %v", err)
		}
		return string(b)
	}
	t.Fatalf("document.xml not found in docx")
	return ""
}
