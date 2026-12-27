package billing

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 服务闸门：停用优先于到期；两种状态都必须拒绝，不能当成计费故障放行。
func TestSubscriptionGuardMapsInactiveAndExpired(t *testing.T) {
	cases := []struct {
		name  string
		state string
		want  error
	}{
		{name: "inactive", state: InstitutionStatusInactive, want: ErrTenantInactive},
		{name: "expired", state: InstitutionStatusExpired, want: ErrSubscriptionExpired},
		{name: "inactive wins over expired", state: InstitutionStatusInactive, want: ErrTenantInactive},
		{name: "active", state: "", want: nil},
		{name: "trial is readable", state: "", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := subscriptionGuard(tc.state)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("subscriptionGuard(%q) = %v, want nil", tc.state, err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("subscriptionGuard(%q) = %v, want %v", tc.state, err, tc.want)
			}
		})
	}
}

// 四种客户侧拒绝的 (status, code, message) 必须完全固定。
func TestGateRejectionCustomerMessages(t *testing.T) {
	insufficient := &InsufficientEntitlementError{Unit: "hour", Current: 1, Required: 2, Shortfall: 1}
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{
			name: "not_opened", err: fmt.Errorf("gate: %w", ErrProductNotOpened),
			status: http.StatusForbidden, code: CodeProductNotOpened, message: MessageProductNotOpened,
		},
		{
			name: "expired", err: fmt.Errorf("check quota: %w", ErrSubscriptionExpired),
			status: http.StatusConflict, code: CodeSubscriptionExpired, message: MessageSubscriptionExpired,
		},
		{
			name: "inactive", err: fmt.Errorf("deduct: %w", ErrTenantInactive),
			status: http.StatusForbidden, code: CodeTenantInactive, message: MessageTenantInactive,
		},
		{
			name: "insufficient", err: fmt.Errorf("check quota: %w", insufficient),
			status: http.StatusPaymentRequired, code: CodeInsufficientEntitlement, message: MessageInsufficientEntitlement,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate, ok := GateRejection(tc.err)
			if !ok {
				t.Fatalf("GateRejection(%v) not recognized", tc.err)
			}
			if gate.Status != tc.status || gate.Code != tc.code || gate.Message != tc.message {
				t.Fatalf("gate = %+v, want %d/%s/%q", gate, tc.status, tc.code, tc.message)
			}
		})
	}

	if _, ok := GateRejection(errors.New("billing database down")); ok {
		t.Fatal("计费自身故障不能被当成客户侧交付拒绝")
	}
	if _, ok := GateRejection(nil); ok {
		t.Fatal("nil 不是交付拒绝")
	}

	gate, _ := GateRejection(insufficient)
	if gate.Insufficient == nil || gate.Insufficient.Unit != "hour" || gate.Insufficient.Shortfall != 1 {
		t.Fatalf("insufficient details lost: %+v", gate.Insufficient)
	}
}

// 客户口径文案必须带对客可执行的指引；机构停用按创始人口径统一为
// 「机构已停用，请联系灵策运营或您的专属顾问」（允许出现「灵策运营」）。
func TestCustomerGateMessagesAreCustomerFacing(t *testing.T) {
	messages := map[string]string{
		"not_opened":   MessageProductNotOpened,
		"expired":      MessageSubscriptionExpired,
		"inactive":     MessageTenantInactive,
		"insufficient": MessageInsufficientEntitlement,
	}
	for name, message := range messages {
		if name != "inactive" && strings.Contains(message, "运营") {
			t.Fatalf("%s 文案含内部称呼: %q", name, message)
		}
		if name == "inactive" && !strings.Contains(message, "机构已停用") {
			t.Fatalf("停用文案应写明机构已停用: %q", message)
		}
		if name == "not_opened" {
			if !strings.Contains(message, "顾问") {
				t.Fatalf("未开通报文应引导联系顾问: %q", message)
			}
			continue
		}
		if name == "insufficient" {
			if !strings.Contains(message, "客服") {
				t.Fatalf("额度不足文案应引导联系客服: %q", message)
			}
			continue
		}
		if !strings.Contains(message, "专属顾问") {
			t.Fatalf("%s 文案应引导联系专属顾问: %q", name, message)
		}
	}
}

// 内部扣量/预检接口虽然叫 internal，但错误会透传给客户：拒绝必须统一成客户口径。
func TestInternalBillingErrorUsesCustomerGate(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{name: "not_opened", err: ErrProductNotOpened, status: http.StatusForbidden, code: CodeProductNotOpened, message: MessageProductNotOpened},
		{name: "expired", err: ErrSubscriptionExpired, status: http.StatusConflict, code: CodeSubscriptionExpired, message: MessageSubscriptionExpired},
		{name: "inactive", err: ErrTenantInactive, status: http.StatusForbidden, code: CodeTenantInactive, message: MessageTenantInactive},
		{
			name:    "insufficient",
			err:     &InsufficientEntitlementError{Unit: "record", Current: 0, Required: 1, Shortfall: 1},
			status:  http.StatusConflict,
			code:    CodeInsufficientEntitlement,
			message: MessageInsufficientEntitlement,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writeInternalBillingError(recorder, tc.err)
			if recorder.Code != tc.status {
				t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, tc.status, recorder.Body.String())
			}
			var body struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if body.Code != tc.code || body.Message != tc.message {
				t.Fatalf("code/message = %q/%q, want %q/%q", body.Code, body.Message, tc.code, tc.message)
			}
			if tc.code != CodeTenantInactive && strings.Contains(body.Message, "运营") {
				t.Fatalf("客户口径出现内部称呼: %q", body.Message)
			}
		})
	}
}
