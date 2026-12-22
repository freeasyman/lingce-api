package manual

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// Handler serves the private onboarding manual. The manual source, rendered
// HTML, and image files stay outside web public assets; every request still
// goes through portal employee authentication and runtime session validation.
type Handler struct {
	dir string
}

func NewHandler(dir string) *Handler {
	return &Handler{dir: dir}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	routes := []router.Route{
		{
			Method:           "GET",
			Path:             "/api/v1/manual",
			Handler:          h.GetManual,
			Auth:             true,
			AllowedUserTypes: []string{"employee"},
		},
		{
			Method:           "GET",
			Path:             "/api/v1/manual/assets/{name}",
			Handler:          h.GetAsset,
			Auth:             true,
			AllowedUserTypes: []string{"employee"},
		},
	}
	router.Register(mux, routes, router.RouteDeps{JWTSecret: jwtSecret})
}

func (h *Handler) GetManual(w http.ResponseWriter, r *http.Request) {
	data, err := os.ReadFile(filepath.Join(h.dir, "manual.json"))
	if err != nil {
		if os.IsNotExist(err) {
			httputil.WriteNotFound(w, "手册内容尚未发布")
			return
		}
		httputil.WriteInternalError(w, "read manual failed: "+err.Error())
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(data)
}

func (h *Handler) GetAsset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || name != filepath.Base(name) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		httputil.WriteNotFound(w, "图片不存在")
		return
	}
	contentType := map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
	}[strings.ToLower(filepath.Ext(name))]
	if contentType == "" {
		httputil.WriteNotFound(w, "图片不存在")
		return
	}
	data, err := os.ReadFile(filepath.Join(h.dir, "images", name))
	if err != nil {
		if os.IsNotExist(err) {
			httputil.WriteNotFound(w, "图片不存在")
			return
		}
		httputil.WriteInternalError(w, "read manual image failed: "+err.Error())
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", "inline")
	_, _ = w.Write(data)
}
