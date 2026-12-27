package billing

// Gate 的数据访问层：只读查询（不加锁、不开写事务）+ UNKNOWN 的审计落库。
//
// 硬约束（第 2 批工单）：gate 只读，不加锁写，不调用 Deduct。
// 这里只有 SELECT，加一条 best-effort 的审计 INSERT（system_action_logs），
// 审计写失败不影响放行（fail-open 的语义是「不放行客户」，不是「不记录」）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// GateProductState 是 gate 需要知道的产品开通状态。
type GateProductState struct {
	// OpenedEver 表示该租户曾正式给这个产品发过额度，或当前有 active 的试用行。
	//
	// 判据：
	//   · 存在 official 额度行（曾正式开通；后续到期/清零仍保留行）；或
	//   · 存在 status=active 的额度行（当前试用中的产品也能按产品开通放行，交给额度判断）；
	//   · 或 entitlement_ledger 里存在非 trial 的发放流水（兜底负向调额度把行清零的边角 D-3，
	//     以及历史迁移只留流水的情况）。
	//
	// 试用移除只 cleared 行、保留 trial grant 流水，因此不会再被当成「已开通」；门户/ gate
	// 对「移除试用产品后=未开通」的口径一致。false → REJECTED{not_opened}。
	OpenedEver bool
}

const gateProductStateSQL = `
SELECT
    (EXISTS (
        SELECT 1 FROM product_entitlements
        WHERE tenant_id = $1 AND product_code = $2
          AND (quota_type = 'official' OR status = 'active')
    ) OR EXISTS (
        -- 发放流水兜底：负向调额度（source=correction 的 usage）会把 granted/balance
        -- 减到 0，额度行三值全 0；但曾正式发过额度（非 trial 的 type='grant'）就是已开通（D-3）。
        SELECT 1 FROM entitlement_ledger
        WHERE tenant_id = $1 AND product_code = $2
          AND type = 'grant' AND source <> 'trial'
    )) AS opened_ever
FROM tenants
WHERE id = $1 AND deleted_at IS NULL`

// GetGateProductState 读产品开通状态（单次往返，不加锁）。
//
// 产品行已取消 paused 语义：这里不再查询/返回产品级暂停；额度耗尽由 gate 第 4 步报
// insufficient。机构级停用由 GetSubscriptionState 用 tenants.is_active 判断。
func (s *Store) GetGateProductState(ctx context.Context, tenantID int64, productCode string) (GateProductState, error) {
	var state GateProductState
	err := s.pool.QueryRow(ctx, gateProductStateSQL, tenantID, normalizeEnum(productCode)).
		Scan(&state.OpenedEver)
	if errors.Is(err, pgx.ErrNoRows) {
		// 租户不存在（或已删除）：按「未开通」处理，gate 拒绝而不是放行。
		return GateProductState{}, nil
	}
	if err != nil {
		return GateProductState{}, fmt.Errorf("query gate product state: %w", err)
	}
	return state, nil
}

// GateAuditInput 是 gate UNKNOWN 的一次审计入参（写 system_action_logs，不新建表）。
type GateAuditInput struct {
	TenantID    int64
	ProductCode string
	ActionCode  string
	EmployeeID  int64
	Operator    string
	TraceID     string
	Metering    string
	GateMode    string
	Error       string
	Items       []GateDemand
}

// InsertGateAudit 把「计费系统异常导致 fail-open」写进审计日志。
//
// 用仓库既有的 system_action_logs（log_type=gate，result=fail-open），
// 运营端「变更记录」与排障都能直接查到错误详情；不另建表，避免为审计再加一次迁移。
func (s *Store) InsertGateAudit(ctx context.Context, input GateAuditInput) error {
	requestSummary, err := json.Marshal(map[string]any{
		"action_code": input.ActionCode,
		"metering":    input.Metering,
		"gate_mode":   input.GateMode,
		"items":       gateDemandJSON(input.Items),
		"trace_id":    strings.TrimSpace(input.TraceID),
		"employee_id": input.EmployeeID,
	})
	if err != nil {
		return fmt.Errorf("encode gate audit request: %w", err)
	}
	afterSummary, err := json.Marshal(map[string]any{
		"state":     string(GateUnknown),
		"allow":     true,
		"fail_open": true,
	})
	if err != nil {
		return fmt.Errorf("encode gate audit result: %w", err)
	}
	objectID := ""
	if input.TenantID > 0 {
		objectID = fmt.Sprintf("%d", input.TenantID)
	}
	var actorID any
	if input.EmployeeID > 0 {
		actorID = input.EmployeeID
	}
	_, err = s.pool.Exec(ctx, `
INSERT INTO system_action_logs (
    tenant_id, actor_id, actor_name,
    log_type, action_code, action_name,
    route_path, result, error_message,
    object_type, object_id,
    request_summary, before_summary, after_summary, created_at
)
VALUES (
    $1, $2, $3,
    'gate', 'gate.unknown', '计费闸门异常（fail-open 放行）',
    '', 'fail-open', $4,
    'tenant', $5,
    $6::jsonb, '{}'::jsonb, $7::jsonb, NOW()
)`,
		gateNullableID(input.TenantID), actorID, gateNullableString(input.Operator),
		strings.TrimSpace(input.Error), gateNullableString(objectID),
		string(requestSummary), string(afterSummary))
	if err != nil {
		return fmt.Errorf("insert gate audit: %w", err)
	}
	return nil
}

// gateNullableID 把 0 转成 SQL NULL（tenant_id 允许为空）。
func gateNullableID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// gateNullableString 把空串转成 SQL NULL。
func gateNullableString(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

// gateDemandJSON 把需求列表转成便于审计阅读的结构（不是对外契约）。
func gateDemandJSON(items []GateDemand) []map[string]any {
	if len(items) == 0 {
		return []map[string]any{}
	}
	rows := make([]map[string]any, 0, len(items))
	for _, item := range items {
		rows = append(rows, map[string]any{"unit": item.Unit, "amount": item.Amount})
	}
	return rows
}
