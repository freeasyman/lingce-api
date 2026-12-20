package opsdashboard

import (
	"net/http"
	"time"

	"github.com/freeasyman/lingce-api/internal/router"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Handler struct {
	store *Store
}

func NewHandler(pool *pgxpool.Pool) *Handler {
	return &Handler{store: NewStore(pool)}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, jwtSecret string) {
	router.Register(mux, []router.Route{
		{
			Method: "GET", Path: "/api/v1/ops/workspace/overview",
			Handler: h.Overview, Auth: true, AllowedUserTypes: []string{"admin"},
		},
	}, router.RouteDeps{JWTSecret: jwtSecret})
}

func (h *Handler) Overview(w http.ResponseWriter, r *http.Request) {
	overview, err := h.store.Overview(r.Context(), r.URL.Query().Get("range"), time.Now())
	if err != nil {
		if err.Error() == "range must be today, 7d or 30d" {
			httputil.WriteBadRequest(w, err.Error())
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, overview)
}
