package watch

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/freeasyman/lingce-api/internal/middleware"
	"github.com/freeasyman/lingce-api/pkg/auth"
	"github.com/freeasyman/lingce-api/pkg/httputil"
	"github.com/jackc/pgx/v5"
)

// CheckDevice 是"检测/验收"的手表版：在线 + 电量 + 固件 + 最近 7 天有一次成功的录音测试。
// 通过 → 仓库设备标 available；不通过 → pending_check。结果写 health_check_result 供后台看。
func (h *Handler) CheckDevice(w http.ResponseWriter, r *http.Request) {
	claims := middleware.GetUserClaims(r.Context())
	if claims == nil || claims.UserType != auth.UserTypeAdmin {
		httputil.WriteForbidden(w, "only admin can check watch device")
		return
	}
	deviceID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || deviceID <= 0 {
		httputil.WriteBadRequest(w, "invalid device id")
		return
	}
	ctx := r.Context()
	var position, availability string
	var lastOnline *struct{}
	_ = lastOnline
	var online bool
	var battery *int
	var firmware string
	err = h.pool.QueryRow(ctx, `
		SELECT position, availability,
		       COALESCE(last_online_at > NOW() - INTERVAL '15 minutes', false),
		       battery_level, COALESCE(firmware_version, '')
		FROM badge_devices
		WHERE id = $1 AND device_type = 'watch' AND deleted_at IS NULL
	`, deviceID).Scan(&position, &availability, &online, &battery, &firmware)
	if errors.Is(err, pgx.ErrNoRows) {
		httputil.WriteNotFound(w, "watch device not found")
		return
	}
	if err != nil {
		httputil.WriteInternalError(w, err.Error())
		return
	}
	var testOK bool
	_ = h.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM watch_commands
			WHERE device_id = $1 AND type = 'record_test' AND status = 'acked'
			  AND created_at > NOW() - INTERVAL '7 days'
		)
	`, deviceID).Scan(&testOK)

	batteryOK := battery != nil && *battery >= 20
	firmwareOK := firmware != ""
	pass := online && batteryOK && firmwareOK && testOK

	checks := map[string]any{
		"online": online, "battery_ok": batteryOK, "battery": battery,
		"firmware_ok": firmwareOK, "firmware_version": firmware,
		"recording_test_ok": testOK, "checked_at": nowString(),
	}
	result, _ := json.Marshal(map[string]any{"pass": pass, "checks": checks})
	healthStatus := "warning"
	if pass {
		healthStatus = "healthy"
	}
	newAvailability := availability
	if position == "warehouse" {
		if pass {
			newAvailability = "available"
		} else {
			newAvailability = "pending_check"
		}
	}
	_, _ = h.pool.Exec(ctx, `
		UPDATE badge_devices
		SET health_status = $2,
		    health_check_result = $3::jsonb,
		    last_check_at = NOW(),
		    availability = $4,
		    updated_at = NOW()
		WHERE id = $1
	`, deviceID, healthStatus, string(result), newAvailability)
	httputil.WriteSuccess(w, map[string]any{
		"pass": pass, "checks": checks, "health_status": healthStatus, "availability": newAvailability,
	})
}

// nowString 当前时间（ISO8601），写入检测结果。
func nowString() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}
