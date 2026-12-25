package patientops

import (
	"context"
	"errors"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// 未购买客户总监（kehu 当前不在有效合同/额度行内）时，录音分析必须在调模型前被拦下：
// 模型回调 0 次、不产生扣量。
func TestRecordingAnalysisGateBlocksUnpurchasedProduct(t *testing.T) {
	fake := &fakeBilling{}
	svc := &Service{
		billing: fake,
		productActive: func(_ context.Context, tenantID int64, productCode string) (bool, error) {
			if tenantID != 7 || productCode != billingProductCode {
				t.Fatalf("unexpected product check: tenant=%d product=%q", tenantID, productCode)
			}
			return false, nil
		},
	}

	modelCalled := false
	_, err := svc.callRecordingAnalysisModel(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
		modelCalled = true
		return &llmgateway.TextInferenceResponse{Content: `{}`}, nil
	})
	if !errors.Is(err, billing.ErrProductNotOpened) {
		t.Fatalf("error = %v, want ErrProductNotOpened", err)
	}
	if modelCalled {
		t.Fatal("model must not be called when kehu is not purchased")
	}
	if got := fake.deductionCount(); got != 0 {
		t.Fatalf("deductions = %d, want 0", got)
	}
}

// 已购买客户总监时照常调用模型；查询计费数据库失败按既有口径 fail-open。
func TestRecordingAnalysisGateAllowsPurchasedAndFailsOpen(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check func(context.Context, int64, string) (bool, error)
	}{
		{name: "purchased", check: func(context.Context, int64, string) (bool, error) { return true, nil }},
		{name: "check error fails open", check: func(context.Context, int64, string) (bool, error) {
			return false, errors.New("billing db unavailable")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{productActive: tc.check}
			modelCalled := false
			resp, err := svc.callRecordingAnalysisModel(context.Background(), 7, 42, func() (*llmgateway.TextInferenceResponse, error) {
				modelCalled = true
				return &llmgateway.TextInferenceResponse{RequestID: "req-1"}, nil
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !modelCalled || resp == nil || resp.RequestID != "req-1" {
				t.Fatalf("model should be called once, called=%v resp=%+v", modelCalled, resp)
			}
		})
	}
}
