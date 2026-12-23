package content

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

func tenantOf(r *http.Request) (int64, bool) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		return 0, false
	}
	id, err := tenancy.RequireTenantID(claims, "")
	if err != nil {
		return 0, false
	}
	return id, true
}

func (h *Handler) ListMediaAccountsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	accounts, err := h.service.store.listMediaAccounts(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, accounts)
}

func (h *Handler) CreateMediaAccountV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		Platform      string `json:"platform"`
		Name          string `json:"name"`
		Role          string `json:"role"`
		MonthlyTarget *int   `json:"monthly_target"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	if req.Platform == "" || req.Name == "" || req.Role == "" {
		httputil.WriteBadRequest(w, "platform/name/role are required")
		return
	}
	// 发布量默认：公众号 8 / 小红书 8 / 官网 2 / 其他 4
	if req.MonthlyTarget == nil || *req.MonthlyTarget <= 0 {
		d := 4
		switch req.Platform {
		case "wechat", "xiaohongshu":
			d = 8
		case "website":
			d = 2
		}
		req.MonthlyTarget = &d
	}
	id, err := h.service.store.insertMediaAccount(r.Context(), tenantID, req.Platform, req.Name, req.Role, req.MonthlyTarget)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]int64{"id": id})
}

func (h *Handler) ListInsightsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	q := r.URL.Query()
	// 列表契约统一：优先 page/page_size，兼容老的 limit/offset。
	// 上限 300：现有调用方（工作台）一次取 300 条，压更低会静默截断。
	limit := 50
	page := 1
	offset := 0
	if v := q.Get("page_size"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	} else if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 300 {
		limit = 300
	}
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
		offset = (page - 1) * limit
	} else if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
			page = offset/limit + 1
		}
	}
	employeeID, _ := strconv.ParseInt(q.Get("employee_id"), 10, 64)
	departmentCode := q.Get("department_code")
	status := q.Get("status")
	valueLevel := normalizeInsightValueLevel(q.Get("value_level"))

	items, total, employees, departments, err := h.service.store.listInsightsFiltered(r.Context(), tenantID, insightListFilter{
		Type:           q.Get("type"),
		EmployeeID:     employeeID,
		DepartmentCode: departmentCode,
		Status:         status,
		ValueLevel:     valueLevel,
		Limit:          limit,
		Offset:         offset,
	})
	if err != nil {
		writeContentError(w, err)
		return
	}
	unread := int64(0)
	if claims := middleware.GetUserClaims(r.Context()); claims != nil && claims.UserType == auth.UserTypeEmployee {
		if count, countErr := h.service.store.CountUnreadInsights(r.Context(), tenantID, claims.UserID); countErr == nil {
			unread = count
		}
	}
	httputil.WriteSuccess(w, map[string]any{
		"items":        items,
		"total":        total,
		"unread_total": unread,
		"page":         page,
		"page_size":    limit,
		"limit":        limit,
		"offset":       offset,
		"employees":    employees,
		"departments":  departments,
	})
}

// SetInsightStatusV2 设置灵感处理状态（new=待处理 / dismissed=已忽略）。
func (h *Handler) SetInsightStatusV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid insight id")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	if req.Status != "new" && req.Status != "dismissed" {
		httputil.WriteBadRequest(w, "status must be new or dismissed")
		return
	}
	if err := h.service.store.setInsightStatus(r.Context(), tenantID, id, req.Status); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "status": req.Status})
}

// ListFrequentQuestions 反复问聚合。
func (h *Handler) ListFrequentQuestions(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	minCount := 2
	if v := r.URL.Query().Get("min"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 2 {
			minCount = n
		}
	}
	frequentQuestions, err := h.service.store.listFrequentQuestions(r.Context(), tenantID, minCount)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, frequentQuestions)
}

// RebuildFrequentQuestions 重建反复问簇（LLM 归一化）。
func (h *Handler) RebuildFrequentQuestions(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	n, err := h.service.RebuildFrequentQuestions(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]int{"frequent_questions": n})
}

// RecommendTopics 推荐打分（反复问频次）。
func (h *Handler) RecommendTopics(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	limit := 3
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	items, err := h.service.RecommendTopics(r.Context(), tenantID, limit)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, items)
}

// ListTopicOptionsV2 按灵感 ID 批量返回选题（id/title/insight_ids/evidence_ref/status）。
//
// 供「灵感 → 已做成选题」映射使用：只查当页灵感涉及的选题，ID 数量由请求方决定，
// 上限 500 兜底。不提供「全量不分页」的用法——那会让响应没有天花板。
func (h *Handler) ListTopicOptionsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	raw := strings.TrimSpace(r.URL.Query().Get("insight_ids"))
	if raw == "" {
		httputil.WriteBadRequest(w, "insight_ids is required")
		return
	}
	parts := strings.Split(raw, ",")
	if len(parts) > 500 {
		parts = parts[:500]
	}
	ids := make([]int64, 0, len(parts))
	for _, part := range parts {
		if v, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && v > 0 {
			ids = append(ids, v)
		}
	}
	items, err := h.service.store.listTopicOptions(r.Context(), tenantID, ids)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": len(items)})
}

// CountTopicsV2 返回租户的选题总数（只做 COUNT，不回行）。
func (h *Handler) CountTopicsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	total, err := h.service.store.countTopicsV2(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"total": total})
}

func (h *Handler) ListTopicsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	q := r.URL.Query()
	// 列表契约统一：优先 page/page_size，兼容老的 limit/offset；上限 100。
	limit := 20
	page := 1
	offset := 0
	if v := q.Get("page_size"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	} else if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	// 保留原有 200 上限：选题下拉等场景会一次取 200 条，压到 100 会静默截断。
	if limit > 200 {
		limit = 200
	}
	if v := q.Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
		offset = (page - 1) * limit
	} else if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
			page = offset/limit + 1
		}
	}
	topics, total, err := h.service.store.listTopicsV2(r.Context(), tenantID, offset, limit)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": topics, "total": total, "page": page, "page_size": limit, "limit": limit, "offset": offset})
}

func (h *Handler) ListContentItemsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	deleted := r.URL.Query().Get("deleted") == "true"
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("keyword"))
	}
	// 列表契约统一：优先 page/page_size，兼容老的 limit/offset。
	limit := 20
	page := 1
	offset := 0
	if v := r.URL.Query().Get("page_size"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	} else if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 100 {
		limit = 100
	}
	if v := r.URL.Query().Get("page"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			page = n
		}
		offset = (page - 1) * limit
	} else if v := r.URL.Query().Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			offset = n
			page = offset/limit + 1
		}
	}
	items, err := h.service.store.listContentItemsV2(r.Context(), tenantID, limit, offset, deleted, q)
	if err != nil {
		writeContentError(w, err)
		return
	}
	total, err := h.service.store.countContentItemsV2(r.Context(), tenantID, deleted, q)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"items": items, "total": total, "page": page, "page_size": limit, "limit": limit, "offset": offset})
}

func (h *Handler) ListStyleTemplatesV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	tplType := r.URL.Query().Get("type")
	templates, err := h.service.store.listStyleTemplates(r.Context(), tenantID, tplType)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, templates)
}

func (h *Handler) GeneratePlanV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		Period    string `json:"period"`
		StartDate string `json:"start_date"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	plan, err := h.service.GeneratePlan(r.Context(), tenantID, req.Period, req.StartDate)
	if err != nil {
		// 业务前置条件（没账号/没选题）要原样告诉用户怎么处理，不能包成「服务不可用」
		var bizErr *BizError
		if errors.As(err, &bizErr) {
			httputil.WriteError(w, http.StatusBadRequest, bizErr.Code, bizErr.Message, nil)
			return
		}
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, plan)
}

func (h *Handler) ListPlanItemsV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	planPeriodID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid plan period id")
		return
	}
	items, err := h.service.store.listPlanItemsV2(r.Context(), tenantID, planPeriodID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, items)
}

func (h *Handler) ScheduleTopicV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	planPeriodID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid plan period id")
		return
	}
	var req struct {
		AccountID   int64   `json:"account_id"`
		TopicID     int64   `json:"topic_id"`
		PlannedDate *string `json:"planned_date"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	id, err := h.service.ScheduleTopic(r.Context(), tenantID, planPeriodID, req.AccountID, req.TopicID, req.PlannedDate)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]int64{"id": id})
}

// PublishContentV2 发布内容并回填计划。
func (h *Handler) PublishContentV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	contentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	if err := h.service.PublishContentV2(r.Context(), tenantID, contentID); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]bool{"published": true})
}

// ReviewContentV2 标记内容已审核（半自动：一键复制/导出→医生确认→点已审核）。
func (h *Handler) ReviewContentV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	contentID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	if err := h.service.store.updateContentItemV2Status(r.Context(), tenantID, contentID, "reviewed"); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]bool{"reviewed": true})
}

// GetReportData 周报/月报数据聚合。
func (h *Handler) GetReportData(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	since := time.Now().AddDate(0, 0, -days)
	data, err := h.service.store.GetReportData(r.Context(), tenantID, since)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, data)
}

// ExportReport 导出周报/月报 Word + PPT。
func (h *Handler) ExportReport(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	result, err := h.service.ExportReport(r.Context(), tenantID, days)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, result)
}

// GetCurrentPlan 取某个月现有计划（无则返回 null）。
func (h *Handler) GetCurrentPlan(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	period := r.URL.Query().Get("period")
	startDate := r.URL.Query().Get("start_date")
	plan, err := h.service.GetPlan(r.Context(), tenantID, period, startDate)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, plan)
}

// ListPlanPeriods 列出计划周期（含完成度）。
func (h *Handler) ListPlanPeriods(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	periods, err := h.service.store.listPlanPeriods(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, periods)
}

// GetContentItemV2 内容详情。
func (h *Handler) GetContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	item, err := h.service.store.getContentItemV2(r.Context(), tenantID, id)
	if err != nil {
		writeContentError(w, err)
		return
	}
	if item == nil {
		httputil.WriteNotFound(w, "content not found")
		return
	}
	httputil.WriteSuccess(w, item)
}

// DeleteContentItemV2 软删除（进回收站，数据保留）。
func (h *Handler) DeleteContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	if err := h.service.store.softDeleteContentItemV2(r.Context(), tenantID, id); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"deleted": true})
}

// RestoreContentItemV2 从回收站恢复。
func (h *Handler) RestoreContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	if err := h.service.store.restoreContentItemV2(r.Context(), tenantID, id); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"restored": true})
}

// HardDeleteContentItemV2 彻底删除（仅回收站里的可删）。
func (h *Handler) HardDeleteContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	if err := h.service.store.hardDeleteContentItemV2(r.Context(), tenantID, id); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"purged": true})
}

// GetOrCreateContentItemV2 按选题取或建内容（已有就返回原 id，绝不覆盖正文/图片）。
func (h *Handler) GetOrCreateContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var req struct {
		TopicID int64  `json:"topic_id"`
		Title   string `json:"title"`
		Form    string `json:"form"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	if req.TopicID <= 0 {
		httputil.WriteBadRequest(w, "topic_id is required")
		return
	}
	id, existed, err := h.service.store.getOrCreateContentItemByTopic(r.Context(), tenantID, req.TopicID, req.Title, req.Form)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]any{"id": id, "existed": existed})
}

// UpdateContentItemV2 编辑内容。
func (h *Handler) UpdateContentItemV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid content id")
		return
	}
	var req struct {
		Form           *string         `json:"form"`
		Title          *string         `json:"title"`
		Body           *string         `json:"body"`
		PublishPackage json.RawMessage `json:"publish_package"`
		Images         json.RawMessage `json:"images"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	existing, err := h.service.store.getContentItemV2(r.Context(), tenantID, id)
	if err != nil || existing == nil {
		httputil.WriteNotFound(w, "content not found")
		return
	}
	title, body := existing.Title, existing.Body
	if req.Title != nil {
		title = *req.Title
	}
	if req.Body != nil {
		body = *req.Body
	}
	pp := req.PublishPackage
	if len(pp) == 0 {
		pp = existing.PublishPackage
	}
	img := req.Images
	if len(img) == 0 {
		img = existing.Images
	}
	form := ""
	if req.Form != nil {
		form = normalizeFormCode(*req.Form)
	}
	if err := h.service.store.updateContentItemV2(r.Context(), tenantID, id, form, title, body, pp, img); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]bool{"updated": true})
}

func (h *Handler) registerV2Routes(mux *http.ServeMux, deps router.RouteDeps) {
	routes := []router.Route{
		{Method: "GET", Path: "/api/v1/content-media-accounts", Handler: h.ListMediaAccountsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-media-accounts", Handler: h.CreateMediaAccountV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-insights", Handler: h.ListInsightsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-insights/{id}", Handler: h.GetInsightV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-insights/frequent-questions", Handler: h.ListFrequentQuestions, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-insights/{id}/status", Handler: h.SetInsightStatusV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-insights/frequent-questions/actions/rebuild", Handler: h.RebuildFrequentQuestions, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-topics/options", Handler: h.ListTopicOptionsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-topics/count", Handler: h.CountTopicsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-topics", Handler: h.ListTopicsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-topics/recommendations", Handler: h.RecommendTopics, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-items", Handler: h.ListContentItemsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-items/{id}", Handler: h.GetContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-items/{id}/generation-status", Handler: h.GenerationStatusHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/{id}/actions/regenerate-segment", Handler: h.RegenerateScriptSegmentHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-items/{id}/generation-stream", Handler: h.GenerationStreamHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "PUT", Path: "/api/v1/content-items/{id}", Handler: h.UpdateContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "DELETE", Path: "/api/v1/content-items/{id}", Handler: h.DeleteContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/{id}/actions/restore", Handler: h.RestoreContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/actions/get-or-create", Handler: h.GetOrCreateContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/actions/generate-all", Handler: h.GenerateAllHandler, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "DELETE", Path: "/api/v1/content-items/{id}/permanent", Handler: h.HardDeleteContentItemV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-style-templates", Handler: h.ListStyleTemplatesV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-org-knowledge", Handler: h.GetOrgKnowledge, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-org-knowledge", Handler: h.UpsertOrgKnowledge, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-assets/actions/upload", Handler: h.UploadContentAsset, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-images/proxy", Handler: h.ProxyContentImage, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-plans", Handler: h.ListPlanPeriods, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-plans/current", Handler: h.GetCurrentPlan, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-plans/actions/generate", Handler: h.GeneratePlanV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-plans/{id}/items", Handler: h.ListPlanItemsV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-plans/{id}/items", Handler: h.ScheduleTopicV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/{id}/actions/publish", Handler: h.PublishContentV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "POST", Path: "/api/v1/content-items/{id}/actions/review", Handler: h.ReviewContentV2, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/content-reports", Handler: h.GetReportData, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/ops/content-items", Handler: h.ListOpsContentItems, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "POST", Path: "/api/v1/content-reports/actions/export", Handler: h.ExportReport, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
	}
	router.Register(mux, routes, deps)
}

// GetOrgKnowledge 取知识库/规则。
func (h *Handler) GetOrgKnowledge(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	k, err := h.service.store.getOrgKnowledge(r.Context(), tenantID)
	if err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, k)
}

// UpsertOrgKnowledge 保存知识库/规则。
func (h *Handler) UpsertOrgKnowledge(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	var k orgKnowledge
	if err := json.NewDecoder(r.Body).Decode(&k); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	if err := h.service.store.upsertOrgKnowledge(r.Context(), tenantID, &k); err != nil {
		writeContentError(w, err)
		return
	}
	httputil.WriteSuccess(w, map[string]bool{"saved": true})
}

// GetInsightV2 洞察详情。
func (h *Handler) GetInsightV2(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := tenantOf(r)
	if !ok {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		httputil.WriteBadRequest(w, "invalid insight id")
		return
	}
	ins, err := h.service.store.getInsightV2(r.Context(), tenantID, id)
	if err != nil {
		writeContentError(w, err)
		return
	}
	if ins == nil {
		httputil.WriteNotFound(w, "insight not found")
		return
	}
	httputil.WriteSuccess(w, ins)
}

// normalizeInsightValueLevel 统一价值等级入参：既接受前端用的 high/medium/low，
// 也接受库里存的中文 高/中/低；无法识别时按「全部」处理。
func normalizeInsightValueLevel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "high", "高", "高价值":
		return "高"
	case "medium", "mid", "中", "中价值":
		return "中"
	case "low", "低", "低价值":
		return "低"
	default:
		return ""
	}
}
