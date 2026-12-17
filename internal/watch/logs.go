// logs.go 设备日志：设备回传（pull_logs 指令）与后台查看。

package watch

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
)

// UploadLogs 设备回传日志（pull_logs 指令，Bearer 设备 token）。
func (h *Handler) UploadLogs(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_MISSING", "缺少设备 token", nil)
		return
	}
	deviceID, err := h.deviceIDByToken(r, token)
	if err != nil {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_INVALID", "设备 token 无效", nil)
		return
	}
	var req struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	if len(req.Content) > 64*1024 {
		req.Content = req.Content[:64*1024]
	}
	if _, err := h.pool.Exec(r.Context(), `INSERT INTO watch_device_logs (device_id, content) VALUES ($1, $2)`, deviceID, req.Content); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	httputil.WriteSuccess(w, map[string]any{"ok": true, "bytes": len(req.Content)})
}

// ListLogs 后台查看设备日志（latest 5）。
func (h *Handler) ListLogs(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can view device logs")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, content, created_at FROM watch_device_logs
		WHERE device_id = $1 ORDER BY id DESC LIMIT 5
	`, deviceID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, 5)
	for rows.Next() {
		var id int64
		var content string
		var created time.Time
		if err := rows.Scan(&id, &content, &created); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		items = append(items, map[string]any{"id": id, "content": content, "created_at": created})
	}
	httputil.WriteSuccess(w, items)
}
