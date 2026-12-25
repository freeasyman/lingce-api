package content

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/freeasyman/lingce-api/internal/billing"
	"github.com/freeasyman/lingce-api/pkg/llmgateway"
)

// 未购买获客（huoke 不再是当前有效产品）时，content_insight 必须在调模型前被拦下。
// 用真实 HTTP 计数服务器充当 LLM 网关，断言模型请求 0 次。
func TestExtractInsightsBlocksUnpurchasedProductBeforeLLM(t *testing.T) {
	var llmCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer server.Close()

	fake := newFakeContentBilling()
	svc := &Service{
		billing:   fake,
		llmClient: llmgateway.NewClient(server.URL, "test-key"),
		productActive: func(_ context.Context, tenantID int64, productCode string) (bool, error) {
			if tenantID != 7 || productCode != contentBillingProductCode {
				t.Fatalf("unexpected product check: tenant=%d product=%q", tenantID, productCode)
			}
			return false, nil
		},
	}

	_, err := svc.ExtractInsights(context.Background(), 7, 42)
	if !errors.Is(err, billing.ErrProductNotOpened) {
		t.Fatalf("ExtractInsights error = %v, want ErrProductNotOpened", err)
	}
	if got := llmCalls.Load(); got != 0 {
		t.Fatalf("LLM calls = %d, want 0", got)
	}
	if got := fake.deductCount(); got != 0 {
		t.Fatalf("deductions = %d, want 0", got)
	}
}

// ensureFreeContentAction 对洞察与 AI 回答诊断都要求 huoke 当前仍在已购范围内；
// 产品检查自身报错时 fail-open。
func TestEnsureFreeContentActionRequiresActiveProduct(t *testing.T) {
	for _, action := range []string{contentGateActionInsight, contentGateActionAIVisibility} {
		fake := newFakeContentBilling()
		svc := &Service{
			billing: fake,
			productActive: func(context.Context, int64, string) (bool, error) {
				return false, nil
			},
		}
		if err := svc.ensureFreeContentAction(context.Background(), 7, action); !errors.Is(err, billing.ErrProductNotOpened) {
			t.Fatalf("%s: error = %v, want ErrProductNotOpened", action, err)
		}
	}

	svc := &Service{
		billing: newFakeContentBilling(),
		productActive: func(context.Context, int64, string) (bool, error) {
			return false, errors.New("billing db unavailable")
		},
	}
	if err := svc.ensureFreeContentAction(context.Background(), 7, contentGateActionInsight); err != nil {
		t.Fatalf("product check error should fail open, got %v", err)
	}
}
