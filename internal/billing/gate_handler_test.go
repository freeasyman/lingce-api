package billing

// 内部 gate 接口（POST /api/v1/internal/billing/gate）的 HTTP 契约测试。
//
// 契约要点：入参错误 → 400 INVALID_REQUEST；业务结论（OPENED / REJECTED / UNKNOWN）一律 200，
// body 是完整 GateDecision（含 http_status / code / message 供产品端点转发）。

import (
	"encoding/json"
	"net/http"
	"testing"
)

// decodeGateDecision 解出 gate 响应里的 decision。
func decodeGateDecision(t *testing.T, body []byte) GateDecision {
	t.Helper()
	var payload struct {
		GateDecision
		Data GateDecision `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode gate response: %v (%s)", err, string(body))
	}
	if payload.Data.State != "" {
		return payload.Data
	}
	return payload.GateDecision
}

func TestInternalGateEndpoint(t *testing.T) {
	repo := newGateFakeRepo(GateModePerAction)
	mux := newInternalTestMux(repo)

	// 没有内部 token：401。
	if response := doInternalRequest(t, mux, "/api/v1/internal/billing/gate", "",
		`{"tenant_id":7,"action_code":"deal.analysis"}`); response.Code != http.StatusUnauthorized {
		t.Fatalf("缺少内部 token 应为 401，实际 %d", response.Code)
	}

	// 放行：200 + state=OPENED。
	response := doInternalRequest(t, mux, "/api/v1/internal/billing/gate", testInternalToken,
		`{"tenant_id":7,"action_code":"deal.analysis"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("放行应为 200，实际 %d body=%s", response.Code, response.Body.String())
	}
	decision := decodeGateDecision(t, response.Body.Bytes())
	if decision.State != GateOpened || !decision.Allow {
		t.Fatalf("应放行，实际 %+v", decision)
	}

	// 拒绝也是 200（决策不是 HTTP 错误），但带 402 + 错误码给产品端点转发。
	repo.entitlementItems = nil
	response = doInternalRequest(t, mux, "/api/v1/internal/billing/gate", testInternalToken,
		`{"tenant_id":7,"action_code":"deal.analysis"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("业务拒绝应仍返回 200，实际 %d body=%s", response.Code, response.Body.String())
	}
	decision = decodeGateDecision(t, response.Body.Bytes())
	if decision.State != GateRejected || decision.Reason != GateReasonInsufficient {
		t.Fatalf("额度为 0 应返回 REJECTED{insufficient}，实际 %+v", decision)
	}
	if decision.HTTPStatus != http.StatusPaymentRequired || decision.Code != CodeInsufficientEntitlement {
		t.Fatalf("拒绝应带 402 + 错误码供转发，实际 %+v", decision)
	}

	// 未登记动作：入参错误 400 INVALID_REQUEST。
	response = doInternalRequest(t, mux, "/api/v1/internal/billing/gate", testInternalToken,
		`{"tenant_id":7,"action_code":"content.unknown"}`)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("未登记动作应为 400，实际 %d body=%s", response.Code, response.Body.String())
	}
	code, _ := decodeErrorPayload(t, response)
	if code != "INVALID_REQUEST" {
		t.Fatalf("入参错误码应为 INVALID_REQUEST，实际 %s", code)
	}
}
