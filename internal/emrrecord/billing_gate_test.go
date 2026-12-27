package emrrecord

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
)

// 服务暂停/到期/未开通不是「计费故障」：预检必须阻断，不能 fail-open 让客户继续白嫖模型。
func TestDraftQuotaGateBlocksInactiveExpiredNotOpened(t *testing.T) {
	cases := []struct {
		name   string
		reason billing.GateRejectReason
		want   error
	}{
		{name: "inactive", reason: billing.GateReasonInactive, want: billing.ErrTenantInactive},
		{name: "expired", reason: billing.GateReasonExpired, want: billing.ErrSubscriptionExpired},
		{name: "not opened", reason: billing.GateReasonNotOpened, want: billing.ErrProductNotOpened},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}}
			handler := newDraftTestHandler(fake)
			err := handler.ensureDraftQuota(context.Background(), 7)
			if !errors.Is(err, tc.want) {
				t.Fatalf("ensureDraftQuota = %v, want %v", err, tc.want)
			}
		})
	}
}

// 停用/到期/未开通时 HTTP 响应必须是统一的客户口径；机构停用文案允许出现「灵策运营」。
func TestDraftQuotaRejectionUsesUnifiedCustomerMessage(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		code    string
		message string
	}{
		{name: "inactive", err: billing.ErrTenantInactive, status: http.StatusForbidden, code: billing.CodeTenantInactive, message: billing.MessageTenantInactive},
		{name: "expired", err: billing.ErrSubscriptionExpired, status: http.StatusConflict, code: billing.CodeSubscriptionExpired, message: billing.MessageSubscriptionExpired},
		{name: "not opened", err: billing.ErrProductNotOpened, status: http.StatusForbidden, code: billing.CodeProductNotOpened, message: billing.MessageProductNotOpened},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler := newDraftTestHandler(&fakeBilling{})
			recorder := httptest.NewRecorder()
			handler.writeQuotaExhausted(recorder, EmrWorkerRequest{TenantID: 7, RecordingID: 42}, tc.err)

			if recorder.Code != tc.status {
				t.Fatalf("status = %d, want %d (body=%s)", recorder.Code, tc.status, recorder.Body.String())
			}
			var payload struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if payload.Code != tc.code || payload.Message != tc.message {
				t.Fatalf("code/message = %q/%q, want %q/%q", payload.Code, payload.Message, tc.code, tc.message)
			}
			if tc.code != billing.CodeTenantInactive && strings.Contains(payload.Message, "运营") {
				t.Fatalf("客户口径出现内部称呼: %q", payload.Message)
			}
		})
	}
}

// 增量草稿与正式草稿共用同一个幂等键，避免同一份病历被扣两次。
func TestIncrementalDraftUsesSameDraftIdempotencyKey(t *testing.T) {
	record := &Record{
		ID:               "rec-1",
		SourceReferences: map[string]any{"recording_id": float64(42)},
	}
	if got := recordingIDFromRecord(record); got != 42 {
		t.Fatalf("recordingIDFromRecord = %d, want 42", got)
	}
	fake := &fakeBilling{}
	handler := newDraftTestHandler(fake)
	handler.chargeGeneratedDraft(context.Background(), EmrWorkerRequest{TenantID: 7, RecordingID: recordingIDFromRecord(record)}, record)

	if len(fake.deductions) != 1 {
		t.Fatalf("deductions = %d, want 1", len(fake.deductions))
	}
	got := fake.deductions[0]
	if got.IdempotencyKey != "emr:record:rec-1:draft" {
		t.Fatalf("idempotency key = %q, want the same key as full draft", got.IdempotencyKey)
	}
	items := itemsByUnit(got.Items)
	if len(items) != 1 || items["person"] != 1 {
		t.Fatalf("items = %#v, want person:1", got.Items)
	}

	if got := recordingIDFromRecord(&Record{SourceReferences: map[string]any{"recording_id": "42"}}); got != 42 {
		t.Fatalf("string recording id = %d, want 42", got)
	}
	if got := recordingIDFromRecord(&Record{}); got != 0 {
		t.Fatalf("missing recording id = %d, want 0", got)
	}
}

// 质控是白送动作：只查开通 + 有效期，拒绝时降级跳过质检（不阻断保存），
// 账上不产生任何扣量。
func TestQualityFreeGateDegradesInsteadOfBlocking(t *testing.T) {
	cases := []struct {
		name   string
		reason billing.GateRejectReason
		status string
	}{
		{name: "not opened", reason: billing.GateReasonNotOpened, status: QualityStatusSkippedNotOpened},
		{name: "inactive", reason: billing.GateReasonInactive, status: QualityStatusSkippedInactive},
		{name: "expired", reason: billing.GateReasonExpired, status: QualityStatusSkippedExpired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBilling{gateResp: billing.GateDecision{State: billing.GateRejected, Reason: tc.reason}}
			svc := &Service{billing: fake}
			degraded := svc.qualityRoundSkip(context.Background(), 7)
			if degraded == nil || degraded.Status != tc.status {
				t.Fatalf("qualityRoundSkip = %#v, want status %q", degraded, tc.status)
			}
			if degraded.Message == "" || degraded.At.IsZero() {
				t.Fatalf("degradation must carry message and time: %#v", degraded)
			}
			if fake.gateReq.ActionCode != "emr.quality" || len(fake.gateReq.Items) != 0 {
				t.Fatalf("quality gate must be free and use emr.quality: %+v", fake.gateReq)
			}
			if len(fake.deductions) != 0 {
				t.Fatalf("quality must never deduct")
			}
		})
	}

	// gate 入参错误是调用方 bug：不能让医生保存失败，照常质检。
	fake := &fakeBilling{gateErr: errors.New("未登记的动作")}
	svc := &Service{billing: fake}
	if degraded := svc.qualityRoundSkip(context.Background(), 7); degraded != nil {
		t.Fatalf("invalid gate request must run quality anyway, got %#v", degraded)
	}

	// 未接入计费（旧部署/单测）：不预检、不降级。
	if degraded := (&Service{}).qualityRoundSkip(context.Background(), 7); degraded != nil {
		t.Fatalf("billing not configured must not degrade, got %#v", degraded)
	}
}
