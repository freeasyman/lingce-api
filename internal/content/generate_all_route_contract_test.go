package content

// 契约测试：POST /api/v1/content-items/actions/generate-all 必须已注册且可访问。
// 不带鉴权信息时应返回 401（路由命中、鉴权拦截），而非 404（路由不存在）。
// 同时用一个不存在的路径做对照组，证明该 mux 测试确实能区分 404。

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGenerateAllRouteRegistered(t *testing.T) {
	handler := NewHandler(&Service{})
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, "content-test-secret")

	// 合约主体：路由存在，POST 不带 token 必须是鉴权错误（401），绝不能是 404。
	request := httptest.NewRequest(http.MethodPost, "/api/v1/content-items/actions/generate-all", nil)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)

	if recorder.Code == http.StatusNotFound {
		t.Fatalf("generate-all route is NOT registered: got 404; contract requires a registered, reachable route (401 auth error is acceptable)")
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("generate-all without token: status = %d, want 401 (auth-required route); body=%s",
			recorder.Code, recorder.Body.String())
	}

	// 对照组：未注册路径必须仍是 404，证明断言不是恒真。
	control := httptest.NewRequest(http.MethodPost, "/api/v1/content-items/actions/definitely-not-a-route", nil)
	controlRec := httptest.NewRecorder()
	mux.ServeHTTP(controlRec, control)
	if controlRec.Code != http.StatusNotFound {
		t.Fatalf("control path: status = %d, want 404; mux test harness is broken", controlRec.Code)
	}
}
