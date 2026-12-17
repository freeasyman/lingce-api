// heartbeat.go 设备心跳：记录遥测（在线/电量/固件版本+类型）、返回绑定关系 / 指令 / OTA 清单，
// 并在心跳里触发检测超时结算。

package watch

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// heartbeatRequest 是设备心跳上报的遥测。
type heartbeatRequest struct {
	Battery         *int   `json:"battery"`
	Charging        *bool  `json:"charging"`
	WifiRSSI        *int   `json:"wifi_rssi"`
	PendingUploads  *int   `json:"pending_uploads"`
	State           string `json:"state"`
	FirmwareVersion string `json:"firmware_version"`
	Variant         string `json:"variant"`
	StorageFreeMB   *int   `json:"storage_free_mb"`
}

// Heartbeat 设备心跳：记录在线/电量/固件（版本 + 类型 test/release），返回绑定关系、
// 待执行指令、OTA 清单与服务器时间。
func (h *Handler) Heartbeat(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_MISSING", "缺少设备 token", nil)
		return
	}
	ctx := r.Context()
	var deviceID int64
	var code, status, position, availability string
	var tenantID, employeeID *int64
	var tenantName, employeeName *string
	var fwVersion string
	err := h.pool.QueryRow(ctx, `
		SELECT d.id, d.device_no, d.status, d.position, d.availability,
		       d.tenant_id, d.tenant_name, d.employee_id, d.employee_name, COALESCE(d.firmware_version, '')
		FROM watch_device_tokens t
		JOIN badge_devices d ON d.id = t.device_id
		WHERE t.token_hash = $1
		  AND t.revoked_at IS NULL
		  AND (t.expires_at IS NULL OR t.expires_at > NOW())
		  AND d.device_type = 'watch'
		  AND d.deleted_at IS NULL
		LIMIT 1
	`, hashSecret(token)).Scan(&deviceID, &code, &status, &position, &availability,
		&tenantID, &tenantName, &employeeID, &employeeName, &fwVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteError(w, http.StatusUnauthorized, "WATCH_TOKEN_INVALID", "设备 token 无效", nil)
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}

	var req heartbeatRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	// 设备读不到电量时会上报 -1：把它当“未知”，不要覆盖已有电量。
	if req.Battery != nil && (*req.Battery < 0 || *req.Battery > 100) {
		req.Battery = nil
	}
	reportedVersion := strings.TrimSpace(req.FirmwareVersion)
	variant := strings.ToLower(strings.TrimSpace(req.Variant))
	if variant != "test" && variant != "release" {
		variant = ""
	}
	if _, err := h.pool.Exec(ctx, `
		UPDATE badge_devices
		SET last_online_at = NOW(),
		    battery_level = COALESCE($2, battery_level),
		    firmware_version = COALESCE(NULLIF($3, ''), firmware_version),
		    firmware_variant = COALESCE(NULLIF($4, ''), firmware_variant),
		    health_status = CASE WHEN health_status = 'unknown' THEN 'healthy' ELSE health_status END,
		    updated_at = NOW()
		WHERE id = $1
	`, deviceID, req.Battery, reportedVersion, variant); err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	_, _ = h.pool.Exec(ctx, `UPDATE watch_device_tokens SET last_used_at = NOW() WHERE token_hash = $1`, hashSecret(token))

	// 检测超时：指令已下发 90 秒还没上传 / 指令没被取走 15 分钟 → 结算为失败。
	h.settleStaleCheck(ctx, deviceID)

	/* 指令队列：过期的标 expired，新的一批标 delivered 并下发 */
	_, _ = h.pool.Exec(ctx, `UPDATE watch_commands SET status = 'expired' WHERE device_id = $1 AND status = 'queued' AND expires_at IS NOT NULL AND expires_at <= NOW()`, deviceID)
	cmds := make([]map[string]any, 0, 8)
	delivered := make([]int64, 0, 8)
	if rows, err := h.pool.Query(ctx, `
		SELECT id, type, payload FROM watch_commands
		WHERE device_id = $1 AND status = 'queued' AND (expires_at IS NULL OR expires_at > NOW())
		ORDER BY id LIMIT 10
	`, deviceID); err == nil {
		for rows.Next() {
			var cid int64
			var typ string
			var payload []byte
			if err := rows.Scan(&cid, &typ, &payload); err != nil {
				continue
			}
			cmds = append(cmds, map[string]any{"id": cid, "type": typ, "payload": json.RawMessage(payload)})
			delivered = append(delivered, cid)
		}
		rows.Close()
	}
	for _, cid := range delivered {
		_, _ = h.pool.Exec(ctx, `UPDATE watch_commands SET status = 'delivered', delivered_at = NOW() WHERE id = $1 AND status = 'queued'`, cid)
	}

	manifestVersion := reportedVersion
	if manifestVersion == "" {
		manifestVersion = fwVersion
	}
	httputil.WriteSuccess(w, map[string]any{
		"server_time": time.Now().Unix(),
		"binding":     bindingJSON(tenantID, employeeID, tenantName, employeeName),
		"device": map[string]any{
			"code": code, "status": status, "position": position, "availability": availability,
		},
		"bound":    tenantID != nil && employeeID != nil,
		"commands": cmds,
		"firmware": h.firmwareManifest(r, manifestVersion),
	})
}
