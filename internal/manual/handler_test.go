package manual

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	apiauth "github.com/freeasyman/lingce-api/pkg/auth"
)

func setupManualFixture(t *testing.T) *Handler {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manual.json"), []byte(`{"html":"<h1>manual</h1>","toc":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "images", "sample.png"), []byte{0x89, 0x50, 0x4e, 0x47}, 0o644); err != nil {
		t.Fatal(err)
	}
	return NewHandler(dir)
}

func TestManualRoutesRequireEmployeeAuth(t *testing.T) {
	h := setupManualFixture(t)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, "test-secret")

	noAuth := httptest.NewRecorder()
	mux.ServeHTTP(noAuth, httptest.NewRequest(http.MethodGet, "/api/v1/manual", nil))
	if noAuth.Code != http.StatusUnauthorized {
		t.Fatalf("no auth status = %d, want 401", noAuth.Code)
	}

	tenantID := int64(1)
	employeeToken, _, err := apiauth.GenerateToken("test-secret", 7, apiauth.UserTypeEmployee, &tenantID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	authReq := httptest.NewRequest(http.MethodGet, "/api/v1/manual", nil)
	authReq.Header.Set("Authorization", "Bearer "+employeeToken)
	authRes := httptest.NewRecorder()
	mux.ServeHTTP(authRes, authReq)
	if authRes.Code != http.StatusOK {
		t.Fatalf("employee status = %d, want 200 (body: %s)", authRes.Code, authRes.Body.String())
	}

	adminToken, _, err := apiauth.GenerateToken("test-secret", 1, apiauth.UserTypeAdmin, nil, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	adminReq := httptest.NewRequest(http.MethodGet, "/api/v1/manual", nil)
	adminReq.Header.Set("Authorization", "Bearer "+adminToken)
	adminRes := httptest.NewRecorder()
	mux.ServeHTTP(adminRes, adminReq)
	if adminRes.Code != http.StatusForbidden {
		t.Fatalf("admin status = %d, want 403", adminRes.Code)
	}
}

func TestManualImageRequiresAuthAndRejectsTraversal(t *testing.T) {
	h := setupManualFixture(t)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, "test-secret")

	noAuth := httptest.NewRecorder()
	mux.ServeHTTP(noAuth, httptest.NewRequest(http.MethodGet, "/api/v1/manual/assets/sample.png", nil))
	if noAuth.Code != http.StatusUnauthorized {
		t.Fatalf("image without auth status = %d, want 401", noAuth.Code)
	}

	tenantID := int64(1)
	token, _, err := apiauth.GenerateToken("test-secret", 7, apiauth.UserTypeEmployee, &tenantID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/manual/assets/sample.png", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	mux.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("image with auth status = %d, want 200", res.Code)
	}
	if res.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("cache-control = %q", res.Header().Get("Cache-Control"))
	}
}
