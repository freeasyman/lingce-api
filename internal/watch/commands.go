package watch

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// 允许下发的指令类型（与固件 handle_commands 对应）。
var commandTypes = map[string]bool{
	"reboot":      true,
	"record_test": true,
	"ota_install": true,
	"pull_logs":   true,
	"set_config":  true,
	"unbind":      true,
}

type commandCreateRequest struct {
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload"`
	TTLSeconds int             `json:"ttl_seconds"`
}

// CreateCommand 后台对单台手表下发一条指令（进队列，等设备心跳取走）。
func (h *Handler) CreateCommand(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can send device commands")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	var req commandCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	typ := strings.TrimSpace(req.Type)
	if !commandTypes[typ] {
		httputil.WriteBadRequest(w, "unsupported command type")
		return
	}
	payload := req.Payload
	if len(payload) == 0 {
		payload = json.RawMessage(`{}`)
	}
	ttl := req.TTLSeconds
	if ttl <= 0 {
		ttl = 3600
	}
	ctx := r.Context()
	var okDevice int64
	if err := h.pool.QueryRow(ctx, `SELECT id FROM badge_devices WHERE id = $1 AND device_type = 'watch' AND deleted_at IS NULL`, deviceID).Scan(&okDevice); errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteNotFound(w, "watch device not found")
		return
	} else if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	var newID int64
	err = h.pool.QueryRow(ctx, `
		INSERT INTO watch_commands (device_id, type, payload, status, created_by, expires_at)
		VALUES ($1, $2, $3::jsonb, 'queued', $4, $5)
		RETURNING id
	`, deviceID, typ, string(payload), claims.UserID, time.Now().Add(time.Duration(ttl)*time.Second)).Scan(&newID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	// 解绑指令要真的把台账解绑：否则设备清了 token，下次心跳又被分配回来。
	if typ == "unbind" {
		if tag, uerr := h.pool.Exec(ctx, `
			UPDATE badge_devices
			SET status = 'returned', position = 'warehouse', availability = 'pending_check',
			    tenant_id = NULL, tenant_name = NULL, employee_id = NULL, employee_name = NULL,
			    employee_phone = NULL, assigned_at = NULL, updated_at = NOW()
			WHERE id = $1 AND status = 'assigned'
		`, deviceID); uerr == nil && tag.RowsAffected() > 0 {
			_, _ = h.pool.Exec(ctx, `
				INSERT INTO badge_device_lifecycle_logs
					(device_id, operation_type, from_status, to_status, operator_id, action, detail_json, created_at)
				VALUES ($1, 'unbind', 'assigned', 'returned', $2, 'unbind', '{}'::jsonb, NOW())
			`, deviceID, claims.UserID)
		}
	}
	slog.Info("watch command queued", "device_id", deviceID, "type", typ, "command_id", newID)
	httputil.WriteSuccess(w, map[string]any{"id": newID, "type": typ, "status": "queued"})
}

// ListCommands 设备指令列表（后台查看执行状态）。
func (h *Handler) ListCommands(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can view device commands")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	rows, err := h.pool.Query(r.Context(), `
		SELECT id, type, status, payload, result, created_at, delivered_at, acked_at, expires_at
		FROM watch_commands WHERE device_id = $1 ORDER BY id DESC LIMIT 50
	`, deviceID)
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0, 16)
	for rows.Next() {
		var id int64
		var typ, status string
		var payload, result []byte
		var created, delivered, acked, expires *time.Time
		if err := rows.Scan(&id, &typ, &status, &payload, &result, &created, &delivered, &acked, &expires); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		items = append(items, map[string]any{
			"id": id, "type": typ, "status": status,
			"payload": json.RawMessage(payload), "result": rawOrNull(result),
			"created_at": created, "delivered_at": delivered, "acked_at": acked, "expires_at": expires,
		})
	}
	httputil.WriteSuccess(w, items)
}

// AckCommand 设备回执：成功/失败 + 结果。
func (h *Handler) AckCommand(w http.ResponseWriter, r *http.Request) {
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
	commandID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || commandID <= 0 {
		httputil.WriteBadRequest(w, "invalid command id")
		return
	}
	var req struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	status := "acked"
	if strings.EqualFold(strings.TrimSpace(req.Status), "failed") {
		status = "failed"
	}
	result := req.Result
	if len(result) == 0 {
		result = json.RawMessage(`{}`)
	}
	var cmdType string
	_ = h.pool.QueryRow(r.Context(), `SELECT type FROM watch_commands WHERE id = $1 AND device_id = $2`, commandID, deviceID).Scan(&cmdType)
	tag, err := h.pool.Exec(r.Context(), `
		UPDATE watch_commands
		SET status = $3, acked_at = NOW(), result = $4::jsonb
		WHERE id = $1 AND device_id = $2 AND status IN ('queued', 'delivered')
	`, commandID, deviceID, status, string(result))
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if tag.RowsAffected() == 0 {
		httputil.WriteNotFound(w, "command not found or already handled")
		return
	}
	// 录音测试回执到了：自动完成检测评估（在线/电量/固件/录音测试）并写回台账。
	if cmdType == "record_test" {
		var position string
		if err := h.pool.QueryRow(r.Context(), `SELECT position FROM badge_devices WHERE id = $1`, deviceID).Scan(&position); err == nil {
			_, _, _, _ = h.evaluateWatch(r.Context(), deviceID, position)
		}
	}
	httputil.WriteSuccess(w, map[string]any{"id": commandID, "status": status})
}

// rawOrNull 空 jsonb 输出 null，避免前端显示空字符串。
func rawOrNull(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return json.RawMessage(b)
}

// deviceIDByToken 用设备 token 找设备 id（未过期、未撤销、watch、未删）。
func (h *Handler) deviceIDByToken(r *http.Request, token string) (int64, error) {
	var id int64
	err := h.pool.QueryRow(r.Context(), `
		SELECT d.id FROM watch_device_tokens t
		JOIN badge_devices d ON d.id = t.device_id
		WHERE t.token_hash = $1 AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > NOW())
		  AND d.device_type = 'watch' AND d.deleted_at IS NULL
		LIMIT 1
	`, hashSecret(token)).Scan(&id)
	return id, err
}
