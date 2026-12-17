package recording

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

type hideRecordingFromInstitutionRequest struct {
	Reason string `json:"reason"`
}

// HideRecordingFromInstitution 对客户端和机构端屏蔽录音，平台运营后台仍可查看。
func (h *Handler) HideRecordingFromInstitution(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	if !isPlatformAdminClaims(claims) {
		httputil.WriteForbidden(w, "Platform admin access required")
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "Invalid recording ID")
		return
	}

	var req hideRecordingFromInstitutionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "Invalid request body")
		return
	}
	reason := strings.TrimSpace(req.Reason)
	if reason == "" {
		httputil.WriteBadRequest(w, "屏蔽原因必填")
		return
	}

	if err := h.service.HideRecordingFromInstitution(r.Context(), id, claims.UserID, reason); err != nil {
		if strings.Contains(err.Error(), "not found") {
			httputil.WriteNotFound(w, err.Error())
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"recording_id":            id,
		"hidden_from_institution": true,
	})
}

// UnhideRecordingFromInstitution 解除对客户端和机构端的屏蔽。
func (h *Handler) UnhideRecordingFromInstitution(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil {
		httputil.WriteUnauthorized(w, "Invalid token")
		return
	}
	if !isPlatformAdminClaims(claims) {
		httputil.WriteForbidden(w, "Platform admin access required")
		return
	}

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httputil.WriteBadRequest(w, "Invalid recording ID")
		return
	}

	if err := h.service.UnhideRecordingFromInstitution(r.Context(), id); err != nil {
		if strings.Contains(err.Error(), "not hidden") {
			httputil.WriteBadRequest(w, err.Error())
			return
		}
		if strings.Contains(err.Error(), "not found") {
			httputil.WriteNotFound(w, err.Error())
			return
		}
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"recording_id":            id,
		"hidden_from_institution": false,
	})
}
