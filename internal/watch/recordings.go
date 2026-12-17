// recordings.go 后台查看某台手表的录音记录（按 device_id 归属）。

package watch

import (
	"net/http"
	"strconv"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// ListRecordings 后台查看某台手表的录音记录（按 device_id 归属）。
func (h *Handler) ListRecordings(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can view watch recordings")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, COALESCE(file_name, ''), COALESCE(duration, 0), COALESCE(source, ''),
		       COALESCE(employee_id, 0), COALESCE(analysis_status, ''), created_at
		FROM recordings WHERE device_id = $1 AND deleted_at IS NULL
		ORDER BY id DESC LIMIT 20
	`, deviceID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, 16)
	for rows.Next() {
		var id, duration, employeeID int64
		var fileName, source, analysisStatus string
		var created time.Time
		if err := rows.Scan(&id, &fileName, &duration, &source, &employeeID, &analysisStatus, &created); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		items = append(items, map[string]any{
			"id": id, "file_name": fileName, "duration": duration, "source": source,
			"employee_id": employeeID, "analysis_status": analysisStatus, "created_at": created,
		})
	}
	httputil.WriteSuccess(w, items)
}
