package billing

// 统一交付闸门（Gate）：六产品在动作前调用一次，拿三态结论。
//
// 三态（第 2 批 G01-G12 的对外契约，产品端只认这三个值）：
//
//	OPENED    放行
//	REJECTED  拒绝，reason ∈ not_opened / expired / paused / insufficient
//	UNKNOWN   计费系统异常 → fail-open 放行 + 写审计（含错误详情）
//
// 判定顺序（必须先开通、再有效期、最后额度；顺序错了会把「未开通」显示成「已到期」）：
//
//	1. 产品是否开通过（曾发过额度）          → REJECTED{not_opened}
//	2. 服务期：暂停                          → REJECTED{paused}
//	3. 服务期：到期                          → REJECTED{expired}
//	4. 产品被人工暂停（非额度耗尽触发）        → REJECTED{paused}
//	5. 额度（六产品都查；白送动作跳过）        → REJECTED{insufficient}
//	6. 全部通过                              → OPENED
//
// 硬约束：本文件只读。不开始写事务、不加锁、不调用 Deduct；并发安全由「什么都不改」保证。
// 唯一的写操作是 UNKNOWN 时 best-effort 写一条 system_action_logs 审计（见 gate_store.go）。

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
)

// GateState 是 gate 的三态。
type GateState string

const (
	// GateOpened 放行。
	GateOpened GateState = "OPENED"
	// GateRejected 拒绝，具体原因看 reason。
	GateRejected GateState = "REJECTED"
	// GateUnknown 计费系统异常；调用方应按 fail-open 放行，并保留审计线索。
	GateUnknown GateState = "UNKNOWN"
)

// GateRejectReason 是 REJECTED 的四种原因（对客文案与 HTTP 码由本包统一给出）。
type GateRejectReason string

const (
	// GateReasonNotOpened 产品未开通。
	GateReasonNotOpened GateRejectReason = "not_opened"
	// GateReasonExpired 服务期已到期。
	GateReasonExpired GateRejectReason = "expired"
	// GateReasonPaused 服务被暂停（机构级或产品级）。
	GateReasonPaused GateRejectReason = "paused"
	// GateReasonInsufficient 额度不足。
	GateReasonInsufficient GateRejectReason = "insufficient"
)

// GateRequest 是一次闸门检查的入参。
//
// 产品端只需要传 tenant + action；items 用于交付型按产出数量扣量（张/篇/条），
// 人次型不传 items 时默认 1 人次；白送动作必须 items=[]。
type GateRequest struct {
	TenantID    int64        `json:"tenant_id"`
	ActionCode  string       `json:"action_code"`
	ProductCode string       `json:"product_code,omitempty"`
	Form        string       `json:"form,omitempty"`
	Items       []DeductItem `json:"items,omitempty"`
	// 以下只进审计，不参与判定。
	EmployeeID int64  `json:"employee_id,omitempty"`
	Operator   string `json:"operator,omitempty"`
	TraceID    string `json:"trace_id,omitempty"`
}

// GateDemand 是解析后的计费需求（动作映射表算出来的，不是调用方原样透传）。
type GateDemand struct {
	Unit   string  `json:"unit"`
	Amount float64 `json:"amount"`
}

// GateInsufficient 是额度不足的缺口明细（只是 InsufficientEntitlementError 的 JSON 形态）。
type GateInsufficient struct {
	Unit      string  `json:"unit"`
	Current   float64 `json:"current"`
	Required  float64 `json:"required"`
	Shortfall float64 `json:"shortfall"`
}

// GateDecision 是 gate 的返回。Allow 是产品端唯一需要看的开关：
// OPENED / UNKNOWN → true（UNKNOWN 按口径 fail-open），REJECTED → false。
type GateDecision struct {
	State   GateState        `json:"state"`
	Reason  GateRejectReason `json:"reason,omitempty"`
	Allow   bool             `json:"allow"`
	Code    string           `json:"code,omitempty"`
	Message string           `json:"message,omitempty"`
	// HTTPStatus 是产品端点转发给客户时应使用的状态码（403/409/402）。
	HTTPStatus  int    `json:"http_status,omitempty"`
	ProductCode string `json:"product_code,omitempty"`
	ProductName string `json:"product_name,omitempty"`
	ActionCode  string `json:"action_code,omitempty"`
	ActionName  string `json:"action_name,omitempty"`
	// GateMode 是价目表里的计量口径（per_action / per_output），只用于观测与前端联动。
	GateMode string `json:"gate_mode,omitempty"`
	// ModeMismatch 表示价目表 gate_mode 与动作映射不一致（计量仍按动作映射执行，需修数据）。
	ModeMismatch bool `json:"mode_mismatch,omitempty"`
	// ModeMismatchDetail 是上面这个不一致的可读说明（告警/排障用）。
	ModeMismatchDetail string       `json:"mode_mismatch_detail,omitempty"`
	Metering           GateMetering `json:"metering,omitempty"`
	Items              []GateDemand `json:"items"`
	// Insufficient 只在 reason=insufficient 时非空。
	Insufficient *GateInsufficient `json:"insufficient,omitempty"`
	// Error 只在 UNKNOWN 时非空，是内部错误详情（不要直接透传给客户）。
	Error string `json:"error,omitempty"`
	// AuditLogged 表示 UNKNOWN 的审计是否落库成功（审计失败不影响放行）。
	AuditLogged bool `json:"audit_logged,omitempty"`
}

// Err 把 gate 决策翻译成可复用的错误：REJECTED 返回对应 sentinel，
// OPENED / UNKNOWN 返回 nil（UNKNOWN 按 fail-open 放行）。
//
// 产品端推荐写法：
//
//	if err := decision.Err(); err != nil {
//	    gate, _ := billing.GateRejection(err) // 统一 (状态码, 错误码, 客户文案)
//	    ...
//	}
func (d GateDecision) Err() error {
	if d.Allow {
		return nil
	}
	switch d.Reason {
	case GateReasonNotOpened:
		return ErrProductNotOpened
	case GateReasonExpired:
		return ErrSubscriptionExpired
	case GateReasonPaused:
		return ErrSubscriptionPaused
	case GateReasonInsufficient:
		if d.Insufficient != nil {
			return &InsufficientEntitlementError{
				Unit:      d.Insufficient.Unit,
				Current:   d.Insufficient.Current,
				Required:  d.Insufficient.Required,
				Shortfall: d.Insufficient.Shortfall,
			}
		}
		return ErrInsufficientEntitlement
	default:
		return nil
	}
}

// CheckGate 是统一闸门入口（内部 Go API，供六产品在动作前调用）。
//
// 返回 error 只表示「调用方入参/动作未登记」这类 programmer error；
// 计费侧的异常一律折成 State=UNKNOWN（fail-open）而不是 error。
func (s *Service) CheckGate(ctx context.Context, req GateRequest) (GateDecision, error) {
	if s == nil || s.repo == nil {
		return GateDecision{}, invalidf("billing repository is not configured")
	}
	decision, err := s.evaluateGate(ctx, req)
	if err != nil {
		return GateDecision{}, err
	}
	if decision.State == GateUnknown {
		decision.Allow = true
		decision.AuditLogged = s.auditUnknownGate(ctx, req, decision)
	}
	return decision, nil
}

// evaluateGate 走完判定表；返回 error 只用于入参错误。
func (s *Service) evaluateGate(ctx context.Context, req GateRequest) (GateDecision, error) {
	if req.TenantID <= 0 {
		return GateDecision{}, invalidf("tenant_id is required")
	}
	action, ok := GateActionOf(req.ActionCode)
	if !ok {
		return GateDecision{}, invalidf("未登记的动作 %q：请先在 billing/gate_action.go 的映射表里登记动作及其计费单位", req.ActionCode)
	}
	unit, err := resolveGateUnit(action, req.Form)
	if err != nil {
		return GateDecision{}, err
	}
	if code := normalizeEnum(req.ProductCode); code != "" && code != action.ProductCode {
		return GateDecision{}, invalidf("动作 %s 属于产品 %s，与请求的 product_code %q 不一致", action.Code, action.ProductCode, req.ProductCode)
	}
	demand, err := resolveGateDemand(req.TenantID, action, unit, req.Items)
	if err != nil {
		return GateDecision{}, err
	}

	decision := GateDecision{
		State:       GateOpened,
		Allow:       true,
		ProductCode: action.ProductCode,
		ActionCode:  action.Code,
		ActionName:  action.Name,
		Metering:    action.Metering,
		Items:       gateDemandOf(demand),
	}

	// 价目表只作为「产品名 + gate_mode」的观测来源；读不到不算故障（迁移前/停售）。
	productName, gateMode, err := s.gateProductProfile(ctx, action.ProductCode)
	if err != nil {
		return unknownGateDecision(decision, fmt.Sprintf("读取价目表失败：%v", err)), nil
	}
	decision.ProductName = productName
	decision.GateMode = gateMode
	if gateMode != "" && action.Metering != GateMeteringFree && gateMode != string(action.Metering) {
		// 价目表口径与动作映射不一致：计量方式以动作映射表为准（它带单位与数量，有单测钉死），
		// 但必须在返回里标出来并告警——gate_mode 会透给前端，标错了运营端与客户端的展示就会错。
		// 这里不返回 UNKNOWN：计量口径本身不依赖这个字段，不能因为一个展示标签把交付拦掉。
		decision.ModeMismatch = true
		decision.ModeMismatchDetail = fmt.Sprintf(
			"价目表 gate_mode=%s 与动作 %s 的计量方式 %s 不一致（产品 %s）",
			gateMode, action.Code, action.Metering, action.ProductCode)
		slog.Warn("billing gate: 价目表 gate_mode 与动作映射不一致，按动作映射继续",
			"tenant_id", req.TenantID, "product", action.ProductCode,
			"action", action.Code, "gate_mode", gateMode, "metering", action.Metering)
	}

	// 步骤 1：产品是否开通过（额度行三值任一 > 0，或以发放流水兜底，见 GetGateProductState）。
	// 未开通就到此为止，绝不报「额度不足」；已开通但余额不足在第 5 步报 insufficient。
	state, err := s.repo.GetGateProductState(ctx, req.TenantID, action.ProductCode)
	if err != nil {
		return unknownGateDecision(decision, fmt.Sprintf("读取产品开通状态失败：%v", err)), nil
	}
	if !state.OpenedEver {
		return rejectGateDecision(decision, GateReasonNotOpened, CodeProductNotOpened, MessageProductNotOpened, 403), nil
	}

	// 步骤 2/3：租户级暂停优先于到期（与 deduct_store.subscriptionGuard 同一口径）。
	subState, err := s.repo.GetSubscriptionState(ctx, req.TenantID)
	if err != nil {
		return unknownGateDecision(decision, fmt.Sprintf("读取服务期状态失败：%v", err)), nil
	}
	switch subState {
	case InstitutionStatusPaused:
		return rejectGateDecision(decision, GateReasonPaused, CodeSubscriptionPaused, MessageSubscriptionPaused, 409), nil
	case InstitutionStatusExpired:
		return rejectGateDecision(decision, GateReasonExpired, CodeSubscriptionExpired, MessageSubscriptionExpired, 409), nil
	}

	// 步骤 4：产品级人工暂停。
	if state.Paused {
		return rejectGateDecision(decision, GateReasonPaused, CodeSubscriptionPaused, MessageSubscriptionPaused, 409), nil
	}

	// 步骤 5：额度。六产品都查；白送动作（demand 为空）跳过。
	if len(demand) > 0 {
		// 只取今天可用的额度行：未到行级生效日、或已过行级到期日的行都不参与判断。
		rows, err := s.repo.ListEffectiveEntitlements(ctx, req.TenantID, action.ProductCode)
		if err != nil {
			return unknownGateDecision(decision, fmt.Sprintf("读取额度失败：%v", err)), nil
		}
		available, err := availableQuotaCents(rows)
		if err != nil {
			return unknownGateDecision(decision, fmt.Sprintf("解析额度失败：%v", err)), nil
		}
		for _, item := range demand {
			if available[item.unit] < item.cents {
				insufficient := newInsufficientError(item.unit, available[item.unit], item.cents)
				decision.State = GateRejected
				decision.Allow = false
				decision.Reason = GateReasonInsufficient
				decision.Code = CodeInsufficientEntitlement
				decision.Message = MessageInsufficientEntitlement
				decision.HTTPStatus = 402
				decision.Insufficient = &GateInsufficient{
					Unit:      insufficient.Unit,
					Current:   insufficient.Current,
					Required:  insufficient.Required,
					Shortfall: insufficient.Shortfall,
				}
				return decision, nil
			}
		}
	}
	return decision, nil
}

// gateProductProfile 取产品的展示名与 gate_mode（最新生效的标准档价目）。
func (s *Service) gateProductProfile(ctx context.Context, productCode string) (string, string, error) {
	items, err := s.repo.ListCatalog(ctx, CatalogFilter{ProductCode: productCode})
	if err != nil {
		return "", "", fmt.Errorf("list catalog: %w", err)
	}
	for _, item := range effectiveCatalogVersions(items, dateOnly(s.now())) {
		if normalizeEnum(item.Edition) != EditionStandard {
			continue
		}
		return item.ProductName, gateModeOrDefault(item.GateMode), nil
	}
	return "", "", nil
}

// resolveGateDemand 把入参 items 归一成动作允许的计费需求。
//
//   - 白送动作：items 必须为空（显式传 items 说明调用方用错了动作码，直接报错）；
//   - 人次型：默认 1 人次；传了 items 就必须是 person，数量来自 items（批量补录场景）；
//   - 交付型：items 必填，单位必须属于该动作的计费单位。
//
// 所有分支都统一校验「单位属于该动作」与「整数单位只能是整数」（缺口 #11）。
func resolveGateDemand(tenantID int64, action GateAction, unit string, items []DeductItem) ([]deductItemCents, error) {
	if action.Metering == GateMeteringFree {
		if len(items) > 0 {
			return nil, invalidf("动作 %s 是白送动作，不应传 items（只查开通 + 有效期）", action.Code)
		}
		return nil, nil
	}

	var demand []deductItemCents
	switch {
	case action.Metering == GateMeteringPerAction && len(items) == 0:
		amount := action.DefaultAmount
		if strings.TrimSpace(string(amount)) == "" {
			amount = "1"
		}
		_, normalized, err := normalizeDemand(tenantID, action.ProductCode, []DeductItem{{Unit: unit, Amount: decimalToFloat(amount)}})
		if err != nil {
			return nil, err
		}
		demand = normalized
	case len(items) == 0:
		return nil, invalidf("交付型动作 %s 必须传 items（本次实际产出的数量）", action.Code)
	default:
		_, normalized, err := normalizeDemand(tenantID, action.ProductCode, items)
		if err != nil {
			return nil, err
		}
		demand = normalized
	}

	// form 分流过的动作按 form 解析出的那一个单位判；否则按动作登记的单位集合判。
	allowed := gateActionUnits(action)
	if unit != "" {
		allowed = map[string]struct{}{unit: {}}
	}
	for _, item := range demand {
		if _, ok := allowed[item.unit]; !ok {
			return nil, invalidf("动作 %s 只按 %s 计量，收到单位 %s", action.Code, strings.Join(gateActionUnitList(action), "/"), item.unit)
		}
		if UnitIsIntegerOnly(item.unit) && item.cents%100 != 0 {
			return nil, invalidf("单位 %s 只允许整数（收到 %s %s）", UnitLabel(item.unit), centsToDecimal(item.cents), UnitLabel(item.unit))
		}
	}
	return demand, nil
}

// gateActionUnits 返回动作允许的计费单位集合。
func gateActionUnits(action GateAction) map[string]struct{} {
	units := make(map[string]struct{}, 4)
	if action.Unit != "" {
		units[normalizeEnum(action.Unit)] = struct{}{}
	}
	for _, unit := range action.FormUnits {
		units[normalizeEnum(unit)] = struct{}{}
	}
	return units
}

// gateActionUnitList 返回动作允许的计费单位（稳定顺序，错误提示用）。
func gateActionUnitList(action GateAction) []string {
	units := make([]string, 0, len(gateActionUnits(action)))
	for unit := range gateActionUnits(action) {
		units = append(units, unit)
	}
	sortStringsByUnitOrder(units)
	return units
}

// availableQuotaCents 按单位汇总可用额度（与 CheckQuota/Deduct 同一套 plannedRow 口径）。
func availableQuotaCents(rows []Entitlement) (map[string]int64, error) {
	grouped := make(map[string][]*plannedRow, 4)
	for index := range rows {
		row, err := newPlannedRow(rows[index])
		if err != nil {
			return nil, err
		}
		unit := normalizeEnum(rows[index].Unit)
		grouped[unit] = append(grouped[unit], row)
	}
	available := make(map[string]int64, len(grouped))
	for unit, group := range grouped {
		available[unit] = unitAvailable(group)
	}
	return available, nil
}

// gateDemandOf 把内部需求转成对外 JSON 形态。
func gateDemandOf(items []deductItemCents) []GateDemand {
	demand := make([]GateDemand, 0, len(items))
	for _, item := range items {
		demand = append(demand, GateDemand{Unit: item.unit, Amount: centsToFloat(item.cents)})
	}
	return demand
}

// rejectGateDecision 填一个 REJECTED 结论。
func rejectGateDecision(decision GateDecision, reason GateRejectReason, code, message string, status int) GateDecision {
	decision.State = GateRejected
	decision.Allow = false
	decision.Reason = reason
	decision.Code = code
	decision.Message = message
	decision.HTTPStatus = status
	return decision
}

// unknownGateDecision 填一个 UNKNOWN 结论（Allow 由 CheckGate 统一置 true）。
func unknownGateDecision(decision GateDecision, detail string) GateDecision {
	decision.State = GateUnknown
	decision.Allow = true
	decision.Reason = ""
	decision.Code = ""
	decision.Message = ""
	decision.HTTPStatus = 0
	decision.Error = detail
	return decision
}

// auditUnknownGate 写 UNKNOWN 的审计（best-effort：写失败只记日志，不影响放行）。
func (s *Service) auditUnknownGate(ctx context.Context, req GateRequest, decision GateDecision) bool {
	input := GateAuditInput{
		TenantID:    req.TenantID,
		ProductCode: decision.ProductCode,
		ActionCode:  decision.ActionCode,
		EmployeeID:  req.EmployeeID,
		Operator:    req.Operator,
		TraceID:     req.TraceID,
		Metering:    string(decision.Metering),
		GateMode:    decision.GateMode,
		Error:       decision.Error,
		Items:       decision.Items,
	}
	if err := s.repo.InsertGateAudit(ctx, input); err != nil {
		slog.Warn("billing gate: fail-open 审计写入失败",
			"tenant_id", req.TenantID, "action", decision.ActionCode, "error", err, "gate_error", decision.Error)
		return false
	}
	return true
}

// decimalToFloat 把 Decimal 转成 float64（只用于 1 这一类小整数默认值）。
func decimalToFloat(value Decimal) float64 {
	parsed, err := parseDecimalFloat(value)
	if err != nil {
		return 1
	}
	return parsed
}
