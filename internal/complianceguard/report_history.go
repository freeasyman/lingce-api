package complianceguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/compliancepermission"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// 历史报告：月度报告每次导出成功后保存 docx 快照，列表可查、可重新下载。
//
// 设计要点：
//   - 所有查询都必须带 tenant_id，跨租户按 not found 处理（下载返回 404）；
//   - 列表不返回 content，只返回 octet_length(content) 作为 size；
//   - 写库失败不影响导出响应，由 saveMonthlyReportHistory 记录日志后吞掉错误。
//
// 署名：DSH
// 时间：2026-12-11

const (
	reportModeReal              = "real"
	reportModeSample            = "sample"
	complianceReportPageSize    = 20
	complianceReportPageSizeMax = 100
)

var errComplianceReportNotFound = errors.New("compliance report not found")

// ComplianceReport 是历史报告列表项，不含 docx 二进制。
type ComplianceReport struct {
	ID        string    `json:"id"`
	Period    string    `json:"period"`
	Mode      string    `json:"mode"`
	Title     string    `json:"title"`
	DocNo     string    `json:"doc_no"`
	Filename  string    `json:"filename"`
	Size      int64     `json:"size"`
	CreatedAt time.Time `json:"created_at"`
}

// ComplianceReportList 是分页结果；items 为空时前端展示空态。
type ComplianceReportList struct {
	Items    []ComplianceReport `json:"items"`
	Total    int                `json:"total"`
	Page     int                `json:"page"`
	PageSize int                `json:"page_size"`
}

// normalizeReportMode 只允许 real/sample，其余值一律按 real 落库。
func normalizeReportMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), reportModeSample) {
		return reportModeSample
	}
	return reportModeReal
}

// reportModeFromInput 按导出请求判断历史报告模式：示例报告 → sample，其余 → real。
func reportModeFromInput(in ReportInput) string {
	if in.Masked {
		return reportModeSample
	}
	return reportModeReal
}

// truncateRunes 按字符（而非字节）截断，避免中文超出 varchar 长度报错。
func truncateRunes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max])
}

var reportPeriodDisplayPattern = regexp.MustCompile(`^\s*(\d{4})\s*年\s*(\d{1,2})\s*月\s*$`)

// normalizeReportPeriod 把“2026 年 10 月 / 2026年10月”统一为 YYYY-MM，
// 保证前端按 period=YYYY-MM 查历史报告能命中；其余值原样保留。
func normalizeReportPeriod(value string) string {
	if matches := reportPeriodDisplayPattern.FindStringSubmatch(value); matches != nil {
		return matches[1] + "-" + fmt.Sprintf("%02s", matches[2])
	}
	return value
}

// SaveComplianceReport 写入一份报告快照，返回新记录 ID。
// reportJSON 是生成内容的 JSON 快照（title/doc_no/period_line/sections），
// 与 content 同一次生成；为空时该列存 NULL（旧调用路径/旧数据）。
func (s *Service) SaveComplianceReport(ctx context.Context, tenantID, actorID int64, period, mode, title, docNo, filename string, content []byte, reportJSON []byte) (string, error) {
	if s.pool == nil {
		return "", fmt.Errorf("database pool is not configured")
	}
	if tenantID <= 0 {
		return "", fmt.Errorf("tenant_id is required")
	}
	if len(content) == 0 {
		return "", fmt.Errorf("report content is empty")
	}
	period = truncateRunes(dash(normalizeReportPeriod(period), "本期"), 32)
	title = truncateRunes(dash(strings.TrimSpace(title), "合规月度报告"), 128)
	docNo = truncateRunes(strings.TrimSpace(docNo), 64)
	filename = truncateRunes(dash(strings.TrimSpace(filename), "合规月度报告.docx"), 160)
	var reportJSONArg any
	if len(reportJSON) > 0 && json.Valid(reportJSON) {
		reportJSONArg = reportJSON
	}

	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO compliance_reports (
			tenant_id, period, mode, title, doc_no, filename, content, report_json, created_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)
		RETURNING id::text
	`, tenantID, period, normalizeReportMode(mode), title, docNo, filename, content, reportJSONArg, nullableActorID(actorID)).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("save compliance report: %w", err)
	}
	return id, nil
}

// ListComplianceReports 返回当前租户的历史报告，按生成时间倒序。
func (s *Service) ListComplianceReports(ctx context.Context, tenantID int64, period string, page, pageSize int) (*ComplianceReportList, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	if tenantID <= 0 {
		return nil, fmt.Errorf("tenant_id is required")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = complianceReportPageSize
	}
	if pageSize > complianceReportPageSizeMax {
		pageSize = complianceReportPageSizeMax
	}

	filters := []string{"tenant_id = $1"}
	args := []any{tenantID}
	if value := strings.TrimSpace(period); value != "" {
		filters = append(filters, "period = $2")
		args = append(args, value)
	}
	where := strings.Join(filters, " AND ")

	var total int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM compliance_reports WHERE `+where, args...).Scan(&total); err != nil {
		return nil, fmt.Errorf("count compliance reports: %w", err)
	}

	offset := (page - 1) * pageSize
	query := fmt.Sprintf(`
		SELECT id::text, period, mode, title, doc_no, filename, octet_length(content), created_at
		FROM compliance_reports
		WHERE %s
		ORDER BY created_at DESC, id DESC
		LIMIT $%d OFFSET $%d
	`, where, len(args)+1, len(args)+2)
	rows, err := s.pool.Query(ctx, query, append(args, pageSize, offset)...)
	if err != nil {
		return nil, fmt.Errorf("list compliance reports: %w", err)
	}
	defer rows.Close()

	items := make([]ComplianceReport, 0, pageSize)
	for rows.Next() {
		var item ComplianceReport
		if err := rows.Scan(&item.ID, &item.Period, &item.Mode, &item.Title, &item.DocNo, &item.Filename, &item.Size, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan compliance report: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate compliance reports: %w", err)
	}
	return &ComplianceReportList{Items: items, Total: total, Page: page, PageSize: pageSize}, nil
}

// GetComplianceReportFile 按租户 + ID 读取 docx 内容；跨租户与不存在统一 not found。
func (s *Service) GetComplianceReportFile(ctx context.Context, tenantID int64, id string) ([]byte, string, error) {
	if s.pool == nil {
		return nil, "", fmt.Errorf("database pool is not configured")
	}
	if tenantID <= 0 {
		return nil, "", fmt.Errorf("tenant_id is required")
	}
	var content []byte
	var filename string
	err := s.pool.QueryRow(ctx, `
		SELECT content, filename
		FROM compliance_reports
		WHERE tenant_id = $1 AND id::text = $2
	`, tenantID, strings.TrimSpace(id)).Scan(&content, &filename)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", errComplianceReportNotFound
		}
		return nil, "", fmt.Errorf("get compliance report: %w", err)
	}
	return content, filename, nil
}

// ComplianceReportDetail 是报告正文 JSON：预览页与导出的 Word 渲染同一份内容。
type ComplianceReportDetail struct {
	ID         string          `json:"id"`
	Period     string          `json:"period"`
	Mode       string          `json:"mode"`
	Title      string          `json:"title"`
	DocNo      string          `json:"doc_no"`
	PeriodLine string          `json:"period_line"`
	Sections   []ReportSection `json:"sections"`
	CreatedAt  time.Time       `json:"created_at"`
	Filename   string          `json:"filename"`
}

// GetComplianceReport 按租户 + ID 读取报告 JSON；跨租户与不存在统一 not found。
// 旧记录没有 report_json 时返回空 sections，由前端决定兜底展示。
func (s *Service) GetComplianceReport(ctx context.Context, tenantID int64, id string) (*ComplianceReportDetail, error) {
	if s.pool == nil {
		return nil, fmt.Errorf("database pool is not configured")
	}
	if tenantID <= 0 {
		return nil, fmt.Errorf("tenant_id is required")
	}
	item := &ComplianceReportDetail{Sections: []ReportSection{}}
	var raw json.RawMessage
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, period, mode, title, doc_no, COALESCE(report_json, '{}'::jsonb), created_at, filename
		FROM compliance_reports
		WHERE tenant_id = $1 AND id::text = $2
	`, tenantID, strings.TrimSpace(id)).Scan(
		&item.ID, &item.Period, &item.Mode, &item.Title, &item.DocNo, &raw, &item.CreatedAt, &item.Filename,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errComplianceReportNotFound
		}
		return nil, fmt.Errorf("get compliance report: %w", err)
	}
	var report llmReport
	if err := json.Unmarshal(raw, &report); err == nil {
		item.PeriodLine = report.PeriodLine
		if report.Sections != nil {
			item.Sections = report.Sections
		}
	}
	return item, nil
}

// saveMonthlyReportHistory 把导出成功的 docx 与报告 JSON 落库；失败只记录日志。
func (h *Handler) saveMonthlyReportHistory(ctx context.Context, tenantID, actorID int64, in ReportInput, doc *MonthlyReportDocument) {
	if h == nil || h.service == nil || doc == nil {
		return
	}
	if _, err := h.service.SaveComplianceReport(ctx, tenantID, actorID, in.Period, reportModeFromInput(in), doc.Title, doc.DocNo, monthlyReportFilename(in), doc.Content, doc.ReportJSON); err != nil {
		slog.Warn("compliance monthly report history not saved",
			"tenant_id", tenantID,
			"period", in.Period,
			"mode", reportModeFromInput(in),
			"error", err,
		)
	}
}

// parseReportPage 解析列表分页参数，非法值回退默认。
func parseReportPage(r *http.Request) (int, int) {
	page, pageSize := 1, complianceReportPageSize
	if value, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page"))); err == nil && value > 0 {
		page = value
	}
	if value, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("page_size"))); err == nil && value > 0 && value <= complianceReportPageSizeMax {
		pageSize = value
	}
	return page, pageSize
}

func (h *Handler) writeComplianceReportList(w http.ResponseWriter, r *http.Request, tenantID int64) {
	page, pageSize := parseReportPage(r)
	result, err := h.service.ListComplianceReports(r.Context(), tenantID, r.URL.Query().Get("period"), page, pageSize)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, result)
}

func (h *Handler) writeComplianceReportDownload(w http.ResponseWriter, r *http.Request, tenantID int64) {
	content, filename, err := h.service.GetComplianceReportFile(r.Context(), tenantID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, errComplianceReportNotFound) {
			httputil.WriteNotFound(w, "report not found")
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	writeDocx(w, "compliance-monthly-report.docx", filename, content)
}

// ListComplianceReports 处理 GET /api/v1/compliance/reports。
func (h *Handler) ListComplianceReports(w http.ResponseWriter, r *http.Request) {
	_, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingRead)
	if !ok {
		return
	}
	h.writeComplianceReportList(w, r, tenantID)
}

// DownloadComplianceReport 处理 GET /api/v1/compliance/reports/{id}/download。
func (h *Handler) DownloadComplianceReport(w http.ResponseWriter, r *http.Request) {
	_, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingRead)
	if !ok {
		return
	}
	h.writeComplianceReportDownload(w, r, tenantID)
}

func (h *Handler) writeComplianceReportDetail(w http.ResponseWriter, r *http.Request, tenantID int64) {
	item, err := h.service.GetComplianceReport(r.Context(), tenantID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, errComplianceReportNotFound) {
			httputil.WriteNotFound(w, "report not found")
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, item)
}

// GetComplianceReport 处理 GET /api/v1/compliance/reports/{id}：返回报告正文 JSON。
func (h *Handler) GetComplianceReport(w http.ResponseWriter, r *http.Request) {
	_, tenantID, ok := h.requireAbility(w, r, compliancepermission.AbilityFindingRead)
	if !ok {
		return
	}
	h.writeComplianceReportDetail(w, r, tenantID)
}

// ListComplianceReportsDebug 是开发环境免鉴权列表别名，租户从 ?tenant_id= 读取。
func (h *Handler) ListComplianceReportsDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugComplianceReportTenant(w, r)
	if !ok {
		return
	}
	h.writeComplianceReportList(w, r, tenantID)
}

// DownloadComplianceReportDebug 是开发环境免鉴权下载别名。
func (h *Handler) DownloadComplianceReportDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugComplianceReportTenant(w, r)
	if !ok {
		return
	}
	h.writeComplianceReportDownload(w, r, tenantID)
}

// GetComplianceReportDebug 是开发环境免鉴权正文 JSON 别名。
func (h *Handler) GetComplianceReportDebug(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.debugComplianceReportTenant(w, r)
	if !ok {
		return
	}
	h.writeComplianceReportDetail(w, r, tenantID)
}

// debugComplianceReportTenant 统一处理调试接口的环境校验与 tenant_id 解析。
func (h *Handler) debugComplianceReportTenant(w http.ResponseWriter, r *http.Request) (int64, bool) {
	if !h.debugRoutesEnabled() {
		httputil.WriteForbidden(w, "调试接口仅开发环境可用")
		return 0, false
	}
	tenantID, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("tenant_id")), 10, 64)
	if err != nil || tenantID <= 0 {
		httputil.WriteBadRequest(w, "tenant_id is required")
		return 0, false
	}
	return tenantID, true
}
