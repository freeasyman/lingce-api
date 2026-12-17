package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// deviceCodePattern 是我方手表设备码格式（MAC 派生：LCW-XXXXXX-XXXXXX）。
var deviceCodePattern = regexp.MustCompile(`^LCW-[0-9A-Fa-f]{6}-[0-9A-Fa-f]{6}$`)

type registerRequest struct {
	DeviceCode    string `json:"device_code"`
	Secret        string `json:"secret"`
	HardwareModel string `json:"hardware_model"`
}

// Register 新设备首次联网自动登记（相当于手表的“厂家网关”）：
//   - 设备码必须是我方格式（LCW-XXXXXX-XXXXXX）；
//   - 不在台账 → 建一条“待验收 / 仓库 / 待检测 / 未分配”的 watch 行；
//   - 已在台账 → 幂等：还没登记 secret 就把这次的 secret 记上；已登记则必须一致；
//   - 只登记，不绑定：验收/分配仍由运营在后台做。
func (h *Handler) Register(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httputil.WriteBadRequest(w, "invalid request body")
		return
	}
	code := strings.ToUpper(strings.TrimSpace(req.DeviceCode))
	secret := strings.TrimSpace(req.Secret)
	if !deviceCodePattern.MatchString(code) {
		httputil.WriteBadRequest(w, "device_code 格式不对")
		return
	}
	if len(secret) < minSecretLen {
		httputil.WriteBadRequest(w, "secret is required")
		return
	}
	ctx := r.Context()

	var deviceID int64
	var status, position, availability string
	var tenantID, employeeID *int64
	var tenantName, employeeName *string
	var deletedAt *time.Time
	err := h.pool.QueryRow(ctx, `
		SELECT id, status, position, availability, tenant_id, tenant_name, employee_id, employee_name, deleted_at
		FROM badge_devices
		WHERE device_no = $1 AND device_type = 'watch'
		ORDER BY (deleted_at IS NULL) DESC, id DESC
		LIMIT 1
	`, code).Scan(&deviceID, &status, &position, &availability, &tenantID, &tenantName, &employeeID, &employeeName, &deletedAt)
	if err == nil && deletedAt != nil {
		// 已删除的设备又联网登记：复活成待验收（和导入一致）
		if _, uerr := h.pool.Exec(ctx, `
			UPDATE badge_devices
			SET deleted_at = NULL, status = 'pending_acceptance', health_status = 'unknown',
			    position = 'warehouse', availability = 'pending_check',
			    tenant_id = NULL, tenant_name = NULL, employee_id = NULL, employee_name = NULL,
			    updated_at = NOW()
			WHERE id = $1
		`, deviceID); uerr != nil {
			httputil.WriteInternalError(w, uerr.Error())
			return
		}
		status, position, availability = "pending_acceptance", "warehouse", "pending_check"
		tenantID, tenantName, employeeID, employeeName = nil, nil, nil, nil
		// 复活出来的设备：旧 secret 作废，本次登记写入新 secret
		_, _ = h.pool.Exec(ctx, `DELETE FROM watch_device_secrets WHERE device_id = $1`, deviceID)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		// 首次登记：建行 + 记 secret。
		var manufacturerID int64
		var appID string
		err = h.pool.QueryRow(ctx, `
			SELECT id, COALESCE(NULLIF(TRIM(app_id), ''), '') FROM badge_manufacturers WHERE code = $1 LIMIT 1
		`, watchManufacturerCode).Scan(&manufacturerID, &appID)
		if err != nil {
			httputil.WriteError(w, http.StatusServiceUnavailable, "WATCH_MANUFACTURER_MISSING", "手表厂家未配置", nil)
			return
		}
		if appID == "" {
			appID = "lingce-watch"
		}
		uid := fmt.Sprintf("%s:%s:%s", watchManufacturerCode, appID, code)
		err = h.pool.QueryRow(ctx, `
			INSERT INTO badge_devices (
				manufacturer_id, app_id, device_no, device_uid,
				manufacturer_code, manufacturer_name, hardware_model,
				device_type, status, health_status, position, availability,
				metadata, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4,
				$5, '灵策', NULLIF($6, ''),
				'watch', 'pending_acceptance', 'unknown', 'warehouse', 'pending_check',
				'{"registered_by":"device"}'::jsonb, NOW(), NOW()
			) RETURNING id
		`, manufacturerID, appID, code, uid, watchManufacturerCode, strings.TrimSpace(req.HardwareModel)).Scan(&deviceID)
		if err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		if _, err := h.pool.Exec(ctx, `
			INSERT INTO watch_device_secrets (device_id, secret_hash) VALUES ($1, $2)
			ON CONFLICT (device_id) DO NOTHING
		`, deviceID, hashSecret(secret)); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
		_, _ = h.pool.Exec(ctx, `
			INSERT INTO badge_device_lifecycle_logs (device_id, operation_type, to_status, operator_id, action, detail_json, created_at)
			VALUES ($1, 'register', 'pending_acceptance', 0, 'register', jsonb_build_object('source', 'device'), NOW())
		`, deviceID)
		httputil.WriteSuccess(w, map[string]any{
			"registered": true, "created": true, "device": map[string]any{"code": code, "status": "pending_acceptance"},
			"binding": bindingJSON(nil, nil, nil, nil),
		})
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}

	// 已在台账：幂等登记 secret（首次）/ 校验一致（以后）。
	hash := hashSecret(secret)
	var stored string
	err = h.pool.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, deviceID).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		_, insErr := h.pool.Exec(ctx, `
			INSERT INTO watch_device_secrets (device_id, secret_hash) VALUES ($1, $2)
			ON CONFLICT (device_id) DO NOTHING
		`, deviceID, hash)
		if insErr != nil {
			httputil.WriteInternalError(w, insErr.Error())
			return
		}
		if err := h.pool.QueryRow(ctx, `SELECT secret_hash FROM watch_device_secrets WHERE device_id = $1`, deviceID).Scan(&stored); err != nil {
			httputil.WriteInternalError(w, err.Error())
			return
		}
	} else if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	if stored != hash {
		httputil.WriteError(w, http.StatusConflict, "WATCH_SECRET_MISMATCH", "该设备已被登记过，凭证不一致", nil)
		return
	}
	httputil.WriteSuccess(w, map[string]any{
		"registered": true, "created": false,
		"device":  map[string]any{"code": code, "status": status, "position": position, "availability": availability},
		"binding": bindingJSON(tenantID, employeeID, tenantName, employeeName),
	})
}
