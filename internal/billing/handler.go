package billing

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/internal/tenancy"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// maxDeductBodyBytes 限制扣量请求体大小：一次交付最多几十个单位，1MB 足够。
const maxDeductBodyBytes = 1 << 20

// Handler 暴露计费查询接口与运营端订单接口（价目表新增版本、录单、回款、开通、退款是写入口）。
//
// institutions 是运营端计费第 1 阶段新增的机构/收款/字典能力；为 nil 时（既有单测直接
// NewHandler(service)）不注册这批路由，保持原有用例不受影响。
type Handler struct {
	service      *Service
	institutions *InstitutionService
	// documents 是开通通知函/服务开通确认函的生成、列表与下载；未装配时不注册对应路由。
	documents *DocumentService
}

// NewHandler 构造 HTTP handler。
func NewHandler(service *Service) *Handler { return &Handler{service: service} }

// RegisterRoutes 注册计费路由：运营端只给 admin，机构端给 admin + employee。
func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret, internalToken string) {
	routes := []router.Route{
		{Method: "GET", Path: "/api/v1/ops/billing/catalog", Handler: h.ListCatalog, Auth: true, AllowedUserTypes: []string{"admin"}},
		{Method: "GET", Path: "/api/v1/tenants/{id}/entitlements", Handler: h.ListEntitlements, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		{Method: "GET", Path: "/api/v1/tenants/{id}/entitlement-ledger", Handler: h.ListLedger, Auth: true, AllowedUserTypes: []string{"admin", "employee"}},
		// 流水导出是运营对账用途（可跨租户、一次最多 10 万行），只给 admin。
		{Method: "GET", Path: "/api/v1/ops/entitlement-ledger/export", Handler: h.ExportLedger, Auth: true, AllowedUserTypes: []string{"admin"}},
	}
	routes = append(routes, h.orderRoutes()...)
	// 赠量审批流：不是机构子资源（单据要跨机构查列表），单独挂在 /ops/billing/gift-requests。
	routes = append(routes, h.giftRequestRoutes()...)
	if h.institutions != nil {
		routes = append(routes, h.institutionRoutes()...)
	}
	routes = append(routes, h.internalRoutes()...)
	router.Register(mux, routes, router.RouteDeps{JWTSecret: jwtSecret, InternalToken: strings.TrimSpace(internalToken)})
}

// ListCatalog 查询价目表。
func (h *Handler) ListCatalog(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := CatalogFilter{
		ProductCode:  query.Get("product_code"),
		Edition:      query.Get("edition"),
		PriceVersion: query.Get("price_version"),
	}
	items, err := h.service.ListCatalog(r.Context(), filter)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, CatalogListResponse{Items: items})
}

// ListEntitlements 查询租户额度余额与服务期。
func (h *Handler) ListEntitlements(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := requireTenantAccess(w, r)
	if !ok {
		return
	}
	includeZero := false
	if raw := strings.TrimSpace(r.URL.Query().Get("include_zero")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			httputil.WriteBadRequest(w, "include_zero must be a boolean")
			return
		}
		includeZero = parsed
	}

	product := r.URL.Query().Get("product")
	items, err := h.service.ListEntitlements(r.Context(), tenantID, product, includeZero)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	period, err := h.service.GetServicePeriod(r.Context(), tenantID)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	// 与 Items 同接口返回每产品有效/曾开通状态，门户不再自行用「有没有额度行」判断开通。
	products, err := h.service.ListProductAccess(r.Context(), tenantID, product, h.service.now())
	if err != nil {
		writeBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, EntitlementListResponse{Items: items, ServicePeriod: period, Products: products})
}

// ListLedger 分页查询租户额度流水。
func (h *Handler) ListLedger(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := requireTenantAccess(w, r)
	if !ok {
		return
	}
	ledgerQuery, err := parseLedgerQuery(r, tenantID)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}

	page, err := h.service.ListLedger(r.Context(), ledgerQuery)
	if err != nil {
		writeBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, page)
}

// ExportLedger 导出额度流水 CSV（F2，运营端 admin）。
//
// 过滤参数与分页查询完全一致（tenant_id 从 query 取，因为导出是运营跨租户对账），
// 响应是 attachment + UTF-8 BOM 的 CSV；超过 MaxLedgerExportRows 行返回 400 提示收窄时间范围。
func (h *Handler) ExportLedger(w http.ResponseWriter, r *http.Request) {
	tenantID, err := parseTenantIDQuery(r.URL.Query().Get("tenant_id"))
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}
	ledgerQuery, err := parseLedgerQuery(r, tenantID)
	if err != nil {
		httputil.WriteBadRequest(w, err.Error())
		return
	}

	export, err := h.service.ExportLedger(r.Context(), ledgerQuery)
	if err != nil {
		writeBillingError(w, err)
		return
	}

	// 行数已在 service 校验过，这里只写数据；CSV 一旦开始写就没法再改成 JSON 错误，
	// 写失败（通常是客户端断开）只记日志，不额外污染响应。
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", export.Filename))
	if err := writeLedgerCSV(w, export.Rows); err != nil {
		slog.Error("write billing ledger csv", "error", err, "tenant_id", tenantID)
	}
}

// parseLedgerQuery 解析流水过滤参数，列表查询与 CSV 导出共用同一套语义：
// product/unit/from/to 直接透传，from/to 支持 RFC3339 或 YYYY-MM-DD。
func parseLedgerQuery(r *http.Request, tenantID int64) (LedgerQuery, error) {
	query := r.URL.Query()
	ledgerQuery := LedgerQuery{
		TenantID: tenantID,
		Product:  query.Get("product"),
		Unit:     query.Get("unit"),
		Page:     parseQueryInt(query.Get("page")),
		PageSize: parseQueryInt(query.Get("page_size")),
	}
	from, err := parseTimeQuery("from", query.Get("from"))
	if err != nil {
		return LedgerQuery{}, err
	}
	to, err := parseTimeQuery("to", query.Get("to"))
	if err != nil {
		return LedgerQuery{}, err
	}
	ledgerQuery.From, ledgerQuery.To = from, to
	return ledgerQuery, nil
}

// parseTenantIDQuery 解析导出接口的 tenant_id 查询参数（必填正整数）。
func parseTenantIDQuery(raw string) (int64, error) {
	tenantID, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || tenantID <= 0 {
		return 0, invalidf("tenant_id must be a positive integer")
	}
	return tenantID, nil
}

// requireTenantAccess 校验调用者有权访问路径里的租户。
//
// 沿用仓库既有做法（见 internal/tenant/handler.go）：admin 可跨租户查询任意 tenant，
// employee 只能访问 JWT 绑定的本租户，否则 403，避免越权读别家余额与流水。
func requireTenantAccess(w http.ResponseWriter, r *http.Request) (int64, bool) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return 0, false
	}
	tenantID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || tenantID <= 0 {
		httputil.WriteBadRequest(w, "Invalid tenant ID")
		return 0, false
	}
	if err := tenancy.RequireSameTenant(claims, tenantID); err != nil {
		httputil.WriteForbidden(w, "No tenant access")
		return 0, false
	}
	return tenantID, true
}

// parseQueryInt 解析可选的整数 query 参数；缺省或非法时返回 0，由 service 层按默认值收敛。
func parseQueryInt(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return value
}

// parseTimeQuery 解析 RFC3339 时间或 YYYY-MM-DD 日期（按 UTC 零点理解）。
func parseTimeQuery(field, raw string) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if parsed, err := time.Parse(time.RFC3339, raw); err == nil {
		return &parsed, nil
	}
	if parsed, err := time.Parse("2006-01-02", raw); err == nil {
		return &parsed, nil
	}
	return nil, fmt.Errorf("%s must be RFC3339 (e.g. 2026-11-01T00:00:00Z) or YYYY-MM-DD", field)
}

// writeBillingError 把 service/store 错误映射成仓库既有的错误响应格式。
func writeBillingError(w http.ResponseWriter, err error) {
	var (
		validation *ValidationError
		items      *OrderItemsError
	)
	switch {
	case errors.As(err, &validation):
		httputil.WriteBadRequest(w, validation.Message)
	case errors.As(err, &items):
		httputil.WriteError(w, http.StatusBadRequest, "ORDER_ITEMS_INVALID", items.Message, nil)
	case errors.Is(err, ErrOrderNotFound):
		httputil.WriteError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "订单不存在", nil)
	case errors.Is(err, ErrOrderAmountMismatch):
		httputil.WriteError(w, http.StatusBadRequest, "ORDER_AMOUNT_MISMATCH", "回款金额必须等于应付金额（MVP 只支持全款确认）", nil)
	case errors.Is(err, ErrOrderAlreadyActivated):
		httputil.WriteError(w, http.StatusConflict, "ORDER_ALREADY_ACTIVATED", "订单已开通，不能重复开通", nil)
	case errors.Is(err, ErrOrderStatusInvalid):
		httputil.WriteError(w, http.StatusConflict, "ORDER_STATUS_INVALID", "订单当前状态不允许该操作", nil)
	case errors.Is(err, ErrNoSubscription):
		httputil.WriteError(w, http.StatusConflict, "NO_SUBSCRIPTION", "租户尚未开通服务期，请先开通后再续费", nil)
	case errors.Is(err, ErrCatalogVersionExists):
		httputil.WriteError(w, http.StatusConflict, "CATALOG_VERSION_EXISTS", "该产品档位的价目版本已存在，请使用新的 price_version", nil)
	default:
		httputil.WriteInternalError(w, err.Error())
	}
}

// internalRoutes 是跨进程内部接口（D0）：worker 与 api 都能扣量/预检，
// 认证方式沿用仓库既有的 AuthMode=internal（X-Internal-Token），不校验 JWT。
func (h *Handler) internalRoutes() []router.Route {
	return []router.Route{
		{Method: "POST", Path: "/api/v1/internal/billing/deduct", Handler: h.InternalDeduct, AuthMode: "internal"},
		{Method: "POST", Path: "/api/v1/internal/billing/check-quota", Handler: h.InternalCheckQuota, AuthMode: "internal"},
		{Method: "POST", Path: "/api/v1/internal/billing/gate", Handler: h.InternalGate, AuthMode: "internal"},
	}
}

// InternalDeduct 执行一次幂等扣量：锁定额度行 → 写 usage 流水 → 更新余额 → 返回明细。
//
// 成功 200；幂等键已扣过 409 ALREADY_DEDUCTED（调用方视为成功，不再重试）；
// 额度不足 409 INSUFFICIENT_ENTITLEMENT（details 带 unit/current/required/shortfall）；
// 入参不合法 400 INVALID_REQUEST。
func (h *Handler) InternalDeduct(w http.ResponseWriter, r *http.Request) {
	var input DeductInput
	if err := json.NewDecoder(io.LimitReader(r.Body, maxDeductBodyBytes)).Decode(&input); err != nil {
		writeInternalBillingError(w, invalidf("invalid request body"))
		return
	}
	result, err := h.service.Deduct(r.Context(), input)
	if err != nil {
		writeInternalBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, result)
}

// InternalCheckQuota 是只读额度预检：够返回 200 {"ok":true}，不够返回
// 409 INSUFFICIENT_ENTITLEMENT（details 同扣量接口），不写任何流水与余额。
func (h *Handler) InternalCheckQuota(w http.ResponseWriter, r *http.Request) {
	var input DeductInput
	if err := json.NewDecoder(io.LimitReader(r.Body, maxDeductBodyBytes)).Decode(&input); err != nil {
		writeInternalBillingError(w, invalidf("invalid request body"))
		return
	}
	if err := h.service.CheckQuota(r.Context(), input.TenantID, input.ProductCode, input.Items); err != nil {
		writeInternalBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, CheckQuotaResponse{OK: true})
}

// InternalGate 是六产品统一的交付闸门（内部接口，供 API 同进程/worker 跨进程调用）。
//
// 契约（第 2 批与第 3 批的约定）：
//   - 入参错误 → 400 INVALID_REQUEST（调用方 bug，不是业务拒绝）；
//   - 业务结论（OPENED / REJECTED / UNKNOWN）一律 200，body 是完整 GateDecision，
//     因为 gate 的 REJECTED 不是 HTTP 错误而是「决策」，调用方按 decision.allow 行事；
//   - UNKNOWN 已按 fail-open 置 allow=true，并写了审计（response 里 audit_logged 标明是否落库）。
//
// 产品端点转发给客户时用 decision.http_status / decision.code / decision.message。
func (h *Handler) InternalGate(w http.ResponseWriter, r *http.Request) {
	var input GateRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxDeductBodyBytes)).Decode(&input); err != nil {
		writeInternalBillingError(w, invalidf("invalid request body"))
		return
	}
	decision, err := h.service.CheckGate(r.Context(), input)
	if err != nil {
		writeInternalBillingError(w, err)
		return
	}
	httputil.WriteSuccess(w, decision)
}

// writeInternalBillingError 是内部扣量接口的错误映射：
// 扣量/预检的约定与运营端不同（INVALID_REQUEST / ALREADY_DEDUCTED / INSUFFICIENT_ENTITLEMENT），
// 其余错误继续走 writeBillingError 的通用映射。
//
// 三种交付拒绝（到期/暂停/额度不足）统一走 GateRejection 的客户口径：
// 这条链路虽然叫 internal，但调用方是六产品交付端，错误文案会直接透传给客户。
func writeInternalBillingError(w http.ResponseWriter, err error) {
	var validation *ValidationError
	if errors.As(err, &validation) {
		httputil.WriteError(w, http.StatusBadRequest, "INVALID_REQUEST", validation.Message, nil)
		return
	}
	if gate, ok := GateRejection(err); ok {
		// 内部扣量接口保持既有契约：额度不足是 409（产品侧 HTTP 入口才是 402），
		// 但错误码与客户文案统一。
		if gate.Code == CodeInsufficientEntitlement {
			gate.Status = http.StatusConflict
		}
		var details map[string]any
		if gate.Insufficient != nil {
			details = map[string]any{
				"unit":      gate.Insufficient.Unit,
				"current":   gate.Insufficient.Current,
				"required":  gate.Insufficient.Required,
				"shortfall": gate.Insufficient.Shortfall,
			}
		}
		httputil.WriteError(w, gate.Status, gate.Code, gate.Message, details)
		return
	}
	if errors.Is(err, ErrAlreadyDeducted) {
		httputil.WriteError(w, http.StatusConflict, "ALREADY_DEDUCTED", "该幂等键已扣量，请勿重复提交", nil)
		return
	}
	writeBillingError(w, err)
}
