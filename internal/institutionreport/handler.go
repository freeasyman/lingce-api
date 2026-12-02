package institutionreport

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// Handler 报告 HTTP 入口。
type Handler struct {
	service *Service
}

// NewHandler 创建 Handler。
func NewHandler(service *Service) *Handler { return &Handler{service: service} }

// RegisterRoutes 注册接口。
func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	routes := []router.Route{
		{Method: "POST", Path: "/api/v1/institution-reports", Handler: h.Create, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports", Handler: h.List, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/counts", Handler: h.Counts, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/institution-reports/auto-scan", Handler: h.AutoScan, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}", Handler: h.Get, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/institution-reports/{id}/generate", Handler: h.Generate, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/institution-reports/{id}/regenerate", Handler: h.Regenerate, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/institution-reports/{id}/fork", Handler: h.Fork, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}/preview-pdf", Handler: h.PreviewPDF, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PUT", Path: "/api/v1/institution-reports/{id}/chapters/{chapter}", Handler: h.SaveChapter, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PUT", Path: "/api/v1/institution-reports/{id}/cover", Handler: h.SaveCover, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/institution-reports/{id}/approve", Handler: h.Approve, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v1/institution-reports/{id}/render", Handler: h.Render, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}/progress", Handler: h.Progress, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}/insights", Handler: h.Insights, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PUT", Path: "/api/v1/institution-reports/{id}/insights", Handler: h.SelectInsights, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}/candidates/{section}", Handler: h.ExperienceCandidates, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PUT", Path: "/api/v1/institution-reports/{id}/selection/{section}", Handler: h.SelectExperience, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/institution-reports/{id}/document", Handler: h.Document, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "DELETE", Path: "/api/v1/institution-reports/{id}", Handler: h.Delete, Auth: true, AllowedUserTypes: []string{"admin"}},
	}
	router.Register(mux, routes, router.RouteDeps{JWTSecret: jwtSecret})
}

func tenantOf(r *http.Request) int64 {
	if v := r.URL.Query().Get("tenant_id"); v != "" {
		id, _ := strconv.ParseInt(v, 10, 64)
		return id
	}
	if tid := middleware.GetTenantID(r.Context()); tid != nil {
		return *tid
	}
	return 0
}

// Create 创建报告。
func (h *Handler) Create(w http.ResponseWriter, r *http.Request) {
	var in CreateInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		httputil.WriteBadRequest(w, "请求格式错误")
		return
	}
	if in.TenantID == 0 {
		in.TenantID = tenantOf(r)
	}
	uid := middleware.GetUserID(r.Context())
	if uid > 0 {
		in.GeneratedBy = &uid
	}
	rep, err := h.service.Create(r.Context(), in)
	if err != nil {
		var exists *ErrExists
		if errors.As(err, &exists) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "exists", "message": err.Error(),
				"report_id": exists.ReportID, "status": exists.Status, "version": exists.Version,
			})
			return
		}
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, rep)
}

// List 列表（tenant_id 缺省 = 跨机构工作台）。
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	tenantID := tenantOf(r)
	status := r.URL.Query().Get("status")
	if tenantID == 0 {
		list, err := h.service.ListAll(r.Context(), status)
		if err != nil {
			httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
			return
		}
		httputil.WriteSuccess(w, list)
		return
	}
	list, err := h.service.List(r.Context(), tenantID, status)
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, list)
}

// Get 详情。
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rep, err := h.service.Get(r.Context(), tenantOf(r), id)
	if err != nil {
		httputil.WriteError(w, 404, "not_found", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, rep)
}

// Generate 触发生成。
func (h *Handler) Generate(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := h.service.Generate(r.Context(), tenantOf(r), id); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"status": "generating"})
}

// SaveChapter 保存章节。
func (h *Handler) SaveChapter(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	chapter := r.PathValue("chapter")
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		httputil.WriteBadRequest(w, "读取正文失败")
		return
	}
	var payload struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		httputil.WriteBadRequest(w, "请求格式错误")
		return
	}
	uid := middleware.GetUserID(r.Context())
	if err := h.service.SaveChapter(r.Context(), tenantOf(r), id, chapter, payload.Content, &uid); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"saved": true})
}

// Approve 定稿。
func (h *Handler) Approve(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	uid := middleware.GetUserID(r.Context())
	if err := h.service.Approve(r.Context(), tenantOf(r), id, uid); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"status": "approved"})
}

// Render 生成 PDF。
func (h *Handler) Render(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	uid := middleware.GetUserID(r.Context())
	docID, err := h.service.Render(r.Context(), tenantOf(r), id, &uid)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"document_id": docID})
}

// Document 取 PDF。
func (h *Handler) Document(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rep, err := h.service.Get(r.Context(), tenantOf(r), id)
	if err != nil || rep.DocumentID == nil {
		httputil.WriteError(w, 404, "no_document", "该报告还没有 PDF", nil)
		return
	}
	pdf, docNo, err := h.service.Document(r.Context(), tenantOf(r), *rep.DocumentID)
	if err != nil {
		httputil.WriteError(w, 404, "no_document", err.Error(), nil)
		return
	}
	name := reportFileName(rep, docNo)
	w.Header().Set("Content-Type", "application/pdf")
	// RFC 5987：中文文件名
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s",
		"report.pdf", url.PathEscape(name)))
	_, _ = w.Write(pdf)
}

// Progress 返回生成进度。
func (h *Handler) Progress(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if _, err := h.service.Get(r.Context(), tenantOf(r), id); err != nil {
		httputil.WriteError(w, 404, "not_found", err.Error(), nil)
		return
	}
	p, err := h.service.Store().Progress(r.Context(), id)
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, p)
}

// SaveCover 保存封面配置。
func (h *Handler) SaveCover(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var cover Cover
	if err := json.NewDecoder(r.Body).Decode(&cover); err != nil {
		httputil.WriteBadRequest(w, "请求格式错误")
		return
	}
	if err := h.service.SaveCover(r.Context(), tenantOf(r), id, cover); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"saved": true})
}

// reportFileName 报告下载名：报告名_机构_日期.pdf
func reportFileName(rep *Report, docNo string) string {
	var cover Cover
	_ = json.Unmarshal([]byte(rep.Cover), &cover)
	title := strings.TrimSpace(cover.Title)
	if title == "" {
		title = "经营体检报告"
	}
	org := strings.TrimSpace(cover.OrgName)
	// 文件名日期用报告周期结束日（没有则退回今天）
	date := time.Now().Format("20060102")
	if !rep.PeriodTo.IsZero() {
		date = rep.PeriodTo.Format("20060102")
	}
	parts := []string{title}
	if org != "" {
		parts = append(parts, org)
	}
	parts = append(parts, date)
	name := strings.Join(parts, "_")
	return sanitizeFileName(name) + ".pdf"
}

func sanitizeFileName(s string) string {
	repl := strings.NewReplacer("/", "-", "\\", "-", ":", "-", "*", "", "?", "", "\"", "", "<", "", ">", "", "|", "-", "\n", " ")
	return strings.TrimSpace(repl.Replace(s))
}

// Counts 状态计数。
func (h *Handler) Counts(w http.ResponseWriter, r *http.Request) {
	counts, err := h.service.Counts(r.Context())
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, counts)
}

// AutoScan 手动触发一次到期扫描。
func (h *Handler) AutoScan(w http.ResponseWriter, r *http.Request) {
	created, insufficient, err := h.service.AutoScan(r.Context(), time.Now())
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"created": created, "insufficient": insufficient})
}

// Delete 删除报告（管理员）。
func (h *Handler) Delete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := h.service.Delete(r.Context(), tenantOf(r), id); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"deleted": true})
}

// Regenerate 覆盖重建（清空正文后重新生成）。
func (h *Handler) Regenerate(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := h.service.Regenerate(r.Context(), tenantOf(r), id); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"status": "generating"})
}

// Insights 返回选材候选清单。
func (h *Handler) Insights(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	list, err := h.service.Insights(r.Context(), tenantOf(r), id)
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, list)
}

// SelectInsights 保存勾选。
func (h *Handler) SelectInsights(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var payload struct {
		InsightIDs []int64 `json:"insight_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		httputil.WriteBadRequest(w, "请求格式错误")
		return
	}
	if err := h.service.SelectInsights(r.Context(), tenantOf(r), id, payload.InsightIDs); err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"saved": true})
}

// ExperienceCandidates 返回体验段候选清单。
func (h *Handler) ExperienceCandidates(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	section := r.PathValue("section")
	list, err := h.service.ExperienceCandidates(r.Context(), tenantOf(r), id, section)
	if err != nil {
		httputil.WriteError(w, 500, "internal_error", err.Error(), nil)
		return
	}
	httputil.WriteSuccess(w, list)
}

// SelectExperience 保存体验段勾选。
func (h *Handler) SelectExperience(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	section := r.PathValue("section")
	var payload struct {
		IDs []json.RawMessage `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		httputil.WriteBadRequest(w, "请求格式错误")
		return
	}
	var numIDs []int64
	var strIDs []string
	for _, raw := range payload.IDs {
		var n int64
		if err := json.Unmarshal(raw, &n); err == nil {
			numIDs = append(numIDs, n)
			continue
		}
		var str string
		if err := json.Unmarshal(raw, &str); err == nil {
			strIDs = append(strIDs, str)
		}
	}
	var err error
	if section == "compliance" {
		rep, e := h.service.Store().Get(r.Context(), tenantOf(r), id)
		if e != nil {
			httputil.WriteError(w, 404, "not_found", e.Error(), nil)
			return
		}
		err = h.service.Store().SetSelectedComplianceStrings(r.Context(), rep.ID, strIDs)
	} else {
		err = h.service.SelectExperience(r.Context(), tenantOf(r), id, section, numIDs)
	}
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"saved": true})
}

// Fork 另存新版本。
func (h *Handler) Fork(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	newID, err := h.service.Fork(r.Context(), tenantOf(r), id)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"report_id": newID})
}

// PreviewPDF 试排预览：按当前内容直接出 PDF（不定稿、不留档）。
func (h *Handler) PreviewPDF(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	pdf, err := h.service.PreviewPDF(r.Context(), tenantOf(r), id)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/pdf")
	w.Header().Set("Content-Disposition", fmt.Sprintf("inline; filename=\"report-%d-preview.pdf\"", id))
	w.Write(pdf)
}
